package world

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/registry"
)

// Why `gc` considers something an orphan.
const (
	ReasonDirGone      = "its directory is gone"
	ReasonDownCut      = "a `down` did not finish"
	ReasonUpNeverReady = "its first `up` never finished"
	ReasonUnregistered = "Docker resources with no registry record"
	ReasonHomeGone     = "Docker resources of a deleted registry"
	ReasonLeasesOnly   = "port leases with no world"
)

// Errors of Collect for an orphan that must be left alone after all.
var (
	ErrBusy      = errors.New("an `up` or `down` of this world is running")
	ErrNotOrphan = errors.New("no longer an orphan")
	ErrShared    = errors.New("another registry also has resources with this world id")
)

// Orphan is a world, or what is left of one, that `gc` removes.
type Orphan struct {
	ID      string
	Reason  string
	Dir     string         // registered dir; "" if unregistered
	Project string         // registered compose project; "" if unregistered
	Phase   registry.Phase // "" if unregistered
	Home    string         // registry dir from the resources' label (ReasonHomeGone)
}

// Scan is what `gc` found.
type Scan struct {
	Orphans []Orphan
	// OtherHomes are registry dirs that still exist and own labelled resources: their worlds
	// are left alone (run gc with WORLDTREE_HOME set to them).
	OtherHomes []string
	// Unlabelled are world ids whose resources carry no home label (made before it existed)
	// and that this registry does not know; left alone, since their owner is unknown.
	Unlabelled []string
	// Shared are world ids with resources of more than one registry (the same dir used with two
	// WORLDTREE_HOMEs): left alone, since removing one registry's would hit the other's.
	Shared []string
}

// owns reports whether every labelled resource of a world (hs: their home labels) belongs to
// the registry owner. Resources of a registered world without a home label predate the label
// and count as its own.
func owns(hs map[string]bool, owner string, registered bool) bool {
	for h := range hs {
		if h != owner && (!registered || h != "") {
			return false
		}
	}
	return true
}

// orphanReason says why a registered world is an orphan, or "" if it is not. Only called
// for a world whose lock is free: a running `up` or `down` is never interrupted.
func orphanReason(w *registry.World) string {
	switch {
	case !exists(w.Dir):
		return ReasonDirGone
	case w.Phase == registry.Removing:
		return ReasonDownCut
	case w.Phase == registry.Creating && w.ReadyAt.IsZero():
		return ReasonUpNeverReady
	}
	// A world that was ready once is kept even if a later `up` failed (phase creating):
	// its dir exists and it may hold data; `up` or `down` it explicitly.
	return ""
}

// Orphans joins the registry, the Docker resources labelled dev.worldtree.world and the
// filesystem. It changes nothing.
func (d *Downer) Orphans(ctx context.Context) (*Scan, error) {
	st, err := d.Reg.Load()
	if err != nil {
		return nil, err
	}
	homes, err := d.labelled(ctx)
	if err != nil {
		return nil, err
	}
	scan := &Scan{}
	found := map[string]bool{}
	add := func(o Orphan) {
		if !found[o.ID] && d.lockFree(o.ID) {
			found[o.ID] = true
			scan.Orphans = append(scan.Orphans, o)
		}
	}
	mine := d.Reg.Dir()
	for id, w := range st.Worlds {
		if r := orphanReason(w); r != "" {
			if !owns(homes[id], mine, true) {
				scan.Shared = append(scan.Shared, id)
				continue
			}
			add(Orphan{ID: id, Reason: r, Dir: w.Dir, Project: w.Project, Phase: w.Phase})
		}
	}
	others := map[string]bool{}
	for id, hs := range homes {
		if st.Worlds[id] != nil {
			continue // registered here: judged above
		}
		var only string
		for h := range hs {
			only = h
		}
		switch {
		case owns(hs, mine, false):
			add(Orphan{ID: id, Reason: ReasonUnregistered})
		case len(hs) == 1 && only == "":
			scan.Unlabelled = append(scan.Unlabelled, id)
		case len(hs) == 1 && !exists(only):
			add(Orphan{ID: id, Reason: ReasonHomeGone, Home: only})
		default:
			for h := range hs {
				if h != "" && h != mine && exists(h) {
					others[h] = true
				}
			}
			if len(hs) > 1 {
				scan.Shared = append(scan.Shared, id)
			}
		}
	}
	for _, l := range st.Leases {
		if st.Worlds[l.World] == nil && homes[l.World] == nil {
			add(Orphan{ID: l.World, Reason: ReasonLeasesOnly})
		}
	}
	for h := range others {
		scan.OtherHomes = append(scan.OtherHomes, h)
	}
	sort.Slice(scan.Orphans, func(i, j int) bool { return scan.Orphans[i].ID < scan.Orphans[j].ID })
	sort.Strings(scan.OtherHomes)
	sort.Strings(scan.Unlabelled)
	sort.Strings(scan.Shared)
	return scan, nil
}

// Collect removes one orphan from Orphans. It takes the world lock without waiting and checks
// again under it, so a world that an `up` or `down` started on meanwhile is left alone
// (ErrBusy, ErrNotOrphan), and so is one whose id now has resources of another registry
// (ErrShared).
func (d *Downer) Collect(ctx context.Context, o Orphan) (*DownResult, error) {
	unlock, err := d.Reg.LockWorld(o.ID, 0)
	if err != nil {
		return nil, ErrBusy
	}
	defer unlock()
	st, err := d.Reg.Load()
	if err != nil {
		return nil, err
	}
	homes, err := d.labelled(ctx)
	if err != nil {
		return nil, err
	}
	hs, mine := homes[o.ID], d.Reg.Dir()
	if w := st.Worlds[o.ID]; w != nil {
		if orphanReason(w) == "" {
			return nil, ErrNotOrphan
		}
		if !owns(hs, mine, true) {
			return nil, ErrShared
		}
		// compose down goes by project name; the sweep by label is limited to this registry.
		return d.remove(ctx, o.ID, w.Dir, w.Project, func(h string) bool { return h == mine || h == "" })
	}
	if o.Reason == ReasonLeasesOnly { // nothing in Docker: only release the leases
		if len(hs) > 0 {
			return nil, ErrNotOrphan
		}
		if err := d.Reg.Update(func(s *registry.State) error { s.Remove(o.ID); return nil }); err != nil {
			return nil, err
		}
		return &DownResult{ID: o.ID}, nil
	}
	// Unregistered. `up` registers a world before it creates anything in Docker, and `down`
	// unregisters it last, both under the lock we hold: so whatever is labelled with this id
	// and this registry now is left over. Its dir and project are unknown; the sweep goes by
	// the world and home labels, so it cannot reach another registry's resources.
	owner := mine
	if o.Reason == ReasonHomeGone {
		if owner = o.Home; exists(owner) {
			return nil, ErrNotOrphan // that registry is back
		}
	}
	if !owns(hs, owner, false) {
		return nil, ErrShared
	}
	return d.remove(ctx, o.ID, "", "", func(h string) bool { return h == owner })
}

func (d *Downer) lockFree(id string) bool {
	unlock, err := d.Reg.LockWorld(id, 0)
	if err != nil {
		return false
	}
	unlock()
	return true
}

// labelled returns, per world id, the home labels of its containers, volumes and networks.
func (d *Downer) labelled(ctx context.Context) (map[string]map[string]bool, error) {
	format := `{{.Label "` + compose.LabelWorld + `"}}` + "\t" + `{{.Label "` + compose.LabelHome + `"}}`
	filter := "label=" + compose.LabelWorld
	out := map[string]map[string]bool{}
	for _, list := range [][]string{
		{"ps", "-a", "--filter", filter, "--format", format},
		{"volume", "ls", "--filter", filter, "--format", format},
		{"network", "ls", "--filter", filter, "--format", format},
	} {
		b, err := d.Query(ctx, list...)
		if err != nil {
			return nil, fmt.Errorf("listing labelled resources: %w", err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			id, home, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
			if id = strings.TrimSpace(id); id == "" {
				continue
			}
			if out[id] == nil {
				out[id] = map[string]bool{}
			}
			out[id][strings.TrimSpace(home)] = true
		}
	}
	return out, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return !errors.Is(err, os.ErrNotExist)
}
