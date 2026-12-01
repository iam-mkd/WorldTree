package world

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/registry"
)

// Downer removes worlds. Run and Query are its only ways to reach Docker.
type Downer struct {
	Reg *registry.Registry
	// Run runs `docker <args>` in dir, streaming output to log.
	Run func(ctx context.Context, dir string, log io.Writer, args ...string) error
	// Query runs `docker <args>` and returns stdout.
	Query       func(ctx context.Context, args ...string) ([]byte, error)
	Log         io.Writer
	Now         func() time.Time
	LockTimeout time.Duration
	// RemoveAll deletes a directory tree; nil means os.RemoveAll. Injected for tests.
	RemoveAll func(path string) error
}

// CleanupImage runs the fallback delete of container-owned files in a world's .worldtree dir.
const CleanupImage = "alpine:3"

// NewDowner returns a Downer wired to the real registry and docker CLI.
func NewDowner(reg *registry.Registry, log io.Writer) *Downer {
	return &Downer{Reg: reg, Run: runDocker, Query: queryDocker, Log: log, Now: time.Now, LockTimeout: 15 * time.Minute}
}

// DownResult says what `down` found.
type DownResult struct {
	ID         string
	Project    string
	Registered bool // the world had a registry record
	Swept      int  // labelled resources compose down left behind, removed by the sweep
}

// Down removes the world of absDir: containers, networks, named volumes (including its
// database), port leases, the registry record and <dir>/.worldtree. absDir need not exist
// any more (a deleted worktree); the world is found by its id, which is derived from the path.
//
// Every step is idempotent, so `down` of an unknown, half-created or half-removed world
// succeeds and finishes the job:
//
//  1. mark the world `removing` (if registered), before touching Docker
//  2. docker compose -p <project> down -v --remove-orphans, run where no compose file is
//     found, so compose works from its labels alone and never reads the user's files
//  3. remove anything still labelled dev.worldtree.world=<id> (containers, volumes, networks)
//  4. delete <dir>/.worldtree
//  5. remove the registry record, releasing its leases
func (d *Downer) Down(ctx context.Context, absDir string) (*DownResult, error) {
	id := ID(absDir)
	unlock, err := d.Reg.LockWorld(id, d.LockTimeout)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return d.remove(ctx, id, absDir, ProjectName(filepath.Base(absDir), id), nil)
}

// remove is Down without the world lock, which the caller holds. project is used if the
// world has no registry record ("": skip compose down, the label sweep alone removes it);
// dir is the world dir ("" if unknown: its .worldtree is kept); owned, if set, limits the label
// sweep to resources whose dev.worldtree.home label it accepts.
func (d *Downer) remove(ctx context.Context, id, dir, project string, owned func(home string) bool) (*DownResult, error) {
	res := &DownResult{ID: id, Project: project}
	err := d.Reg.Update(func(s *registry.State) error {
		w, ok := s.Worlds[id]
		if !ok {
			return nil
		}
		res.Registered = true
		if w.Project != "" {
			res.Project = w.Project
		}
		cp := *w
		cp.Phase = registry.Removing
		s.Put(cp, d.Now())
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The registry dir holds no compose file, so compose cannot pick up the user's.
	neutral := filepath.Dir(d.Reg.Path())
	if res.Project != "" { // unknown for an unregistered world found by `gc`: the sweep does it
		if err := d.Run(ctx, neutral, d.Log, "compose", "-p", res.Project, "down", "-v", "--remove-orphans"); err != nil {
			return nil, fmt.Errorf("docker compose down for %s failed; world %s left in phase %q (re-run `worldtree down`): %w",
				res.Project, id, registry.Removing, err)
		}
	}
	n, err := d.sweep(ctx, id, owned)
	res.Swept = n
	if err != nil {
		return nil, err
	}

	if dir != "" {
		gen := filepath.Join(dir, filepath.Dir(filepath.FromSlash(OverridePath)))
		if err := d.removeGenerated(ctx, id, gen, neutral); err != nil {
			return nil, fmt.Errorf("removing %s failed; world %s left in phase %q with its leases (re-run `worldtree down`): %w",
				gen, id, registry.Removing, err)
		}
	}
	if err := d.Reg.Update(func(s *registry.State) error { s.Remove(id); return nil }); err != nil {
		return nil, err
	}
	return res, nil
}

// removeGenerated deletes the world's .worldtree dir. Remapped binds live under it, and a
// container may have made their contents unremovable for this user (on Linux, postgres
// chowns its data dir to its own uid with mode 0700). On a permission error only, the
// contents are deleted as root from a throwaway container that mounts just this dir.
func (d *Downer) removeGenerated(ctx context.Context, id, gen, neutral string) error {
	removeAll := d.RemoveAll
	if removeAll == nil {
		removeAll = os.RemoveAll
	}
	err := removeAll(gen)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	fmt.Fprintf(d.Log, "%s holds files owned by a container user; deleting them from a %s container\n", gen, CleanupImage)
	if rerr := d.Run(ctx, neutral, d.Log, "run", "--rm", "--name", CleanupContainer(id),
		"--label", compose.LabelWorld+"="+id, "--label", compose.LabelHome+"="+d.Reg.Owner(), "--label", LabelCleanup+"=true",
		"-v", gen+":/w", CleanupImage, "find", "/w", "-mindepth", "1", "-delete"); rerr != nil {
		// The docker client may have been killed (cancelled ctx) while the container keeps
		// running: make sure it is gone before the world lock is released, even if ctx is cancelled.
		if cerr := ensureNoCleanup(context.WithoutCancel(ctx), d.Query, id); cerr != nil {
			return fmt.Errorf("%w (container cleanup failed: %v; and %v)", err, rerr, cerr)
		}
		return fmt.Errorf("%w (container cleanup also failed: %v)", err, rerr)
	}
	return removeAll(gen)
}

// LabelCleanup marks the fallback cleanup container (together with LabelWorld=<id>).
const LabelCleanup = "dev.worldtree.cleanup"

// CleanupContainer is the name of the world's fallback cleanup container.
func CleanupContainer(id string) string { return "worldtree-cleanup-" + id }

// ensureNoCleanup returns nil only once no cleanup container of world id exists. A `down` that
// died mid-cleanup can leave one running after the world lock is gone, registered world or not;
// it could then delete files a later `up` writes. Leftovers are force-removed and the check is
// repeated; if one survives, the caller must not proceed. Called with the world lock held.
func ensureNoCleanup(ctx context.Context, query func(ctx context.Context, args ...string) ([]byte, error), id string) error {
	list := []string{"ps", "-aq", "--filter", "label=" + compose.LabelWorld + "=" + id, "--filter", "label=" + LabelCleanup + "=true"}
	out, err := query(ctx, list...)
	if err != nil {
		return fmt.Errorf("checking for a leftover cleanup container of world %s: %w", id, err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil
	}
	if _, err := query(ctx, append([]string{"rm", "-f"}, ids...)...); err != nil {
		return fmt.Errorf("removing leftover cleanup container %v of world %s: %w", ids, id, err)
	}
	out, err = query(ctx, list...)
	if err != nil {
		return fmt.Errorf("checking for a leftover cleanup container of world %s: %w", id, err)
	}
	if left := strings.Fields(string(out)); len(left) > 0 {
		return fmt.Errorf("cleanup container %v of world %s is still present after docker rm -f; not proceeding", left, id)
	}
	return nil
}

// sweep removes resources labelled with the world id that compose down did not, such as
// containers started outside compose with the label, or resources of a renamed project.
// A non-nil owned limits it to resources whose home label it accepts (`gc`: never another
// registry's); the label is read in the same listing that the removal acts on.
func (d *Downer) sweep(ctx context.Context, id string, owned func(home string) bool) (int, error) {
	filter := "label=" + compose.LabelWorld + "=" + id
	format := "\t{{.Label \"" + compose.LabelHome + "\"}}"
	kinds := []struct {
		list []string
		rm   []string
	}{
		{[]string{"ps", "-a", "--filter", filter, "--format", "{{.ID}}" + format}, []string{"rm", "-f"}},
		{[]string{"volume", "ls", "--filter", filter, "--format", "{{.Name}}" + format}, []string{"volume", "rm", "-f"}},
		{[]string{"network", "ls", "--filter", filter, "--format", "{{.ID}}" + format}, []string{"network", "rm"}},
	}
	total := 0
	for _, k := range kinds { // containers first: volumes and networks in use cannot be removed
		out, err := d.Query(ctx, k.list...)
		if err != nil {
			return total, err
		}
		var ids []string
		for _, line := range strings.Split(string(out), "\n") {
			name, home, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
			if name = strings.TrimSpace(name); name != "" && (owned == nil || owned(strings.TrimSpace(home))) {
				ids = append(ids, name)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if _, err := d.Query(ctx, append(k.rm, ids...)...); err != nil {
			return total, err
		}
		total += len(ids)
	}
	return total, nil
}

func queryDocker(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}
