package world

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/envfile"
	"github.com/iam-mkd/WorldTree/internal/registry"
)

// Checks of `doctor`.
const (
	CheckCompose  = "compose"  // the world's compose project could not be analysed
	CheckPorts    = "ports"    // per world: leased ports published only by its own containers, reachable
	CheckVolumes  = "volumes"  // per pair: no volume or bind source mounted by both, unless reported shared
	CheckPostgres = "postgres" // per pair: a sentinel written in one is absent in the other
	CheckRedis    = "redis"    // same, for Redis
)

// sentinelTimeout bounds each sentinel operation (connect, write, read, remove).
const sentinelTimeout = 15 * time.Second

// Sentinel is a world's database or cache, as `doctor --prove` uses it: write a random token,
// look for a token, remove it.
type Sentinel interface {
	Put(ctx context.Context, token string) error
	Has(ctx context.Context, token string) (bool, error)
	Drop(ctx context.Context, token string) error
	Close() error
}

// Doctor checks that the live worlds of a registry are isolated from each other. Query, Load,
// Dial and Open are its only ways out, so tests can replace them.
type Doctor struct {
	Reg   *registry.Registry
	Load  Loader
	Query func(ctx context.Context, args ...string) ([]byte, error)
	// Dial checks that a leased TCP port is reachable.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Open connects to a world's Postgres (CheckPostgres) or Redis (CheckRedis) at url.
	Open func(ctx context.Context, kind, url string) (Sentinel, error)
}

// NewDoctor returns a Doctor wired to the real registry, docker CLI, Postgres and Redis.
func NewDoctor(reg *registry.Registry) *Doctor {
	var d net.Dialer
	return &Doctor{Reg: reg, Load: compose.LoadConfig, Query: queryDocker, Dial: d.DialContext, Open: openSentinel}
}

// DoctorWorld is a registered world and whether `doctor` checked it.
type DoctorWorld struct {
	ID      string `json:"id"`
	Dir     string `json:"dir"`
	Project string `json:"project"`
	Skipped string `json:"skipped,omitempty"` // why it was not checked; "" if it was
}

// Check is one result. Other is the second world of a pairwise check.
type Check struct {
	Check  string `json:"check"`
	World  string `json:"world"`
	Other  string `json:"other,omitempty"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// DoctorReport is what `doctor` found. OK is false if any check failed.
type DoctorReport struct {
	OK             bool `json:"ok"`
	ProveRequested bool `json:"prove_requested"` // --prove was given
	// Proved: at least one pair of worlds was compared by a Postgres or Redis sentinel.
	Proved bool          `json:"proved"`
	Worlds []DoctorWorld `json:"worlds"`
	Checks []Check       `json:"checks"`
}

// Failed returns the failed checks.
func (r *DoctorReport) Failed() []Check {
	var out []Check
	for _, c := range r.Checks {
		if !c.OK {
			out = append(out, c)
		}
	}
	return out
}

// container is the part of `docker inspect` that doctor reads.
type container struct {
	Name  string `json:"Name"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	Mounts []mount `json:"Mounts"`
	// NetworkSettings.Ports: "<container port>/<proto>" -> host bindings.
	NetworkSettings struct {
		Ports map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"Ports"`
	} `json:"NetworkSettings"`
}

type mount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

func (c *container) world() string { return c.Config.Labels[compose.LabelWorld] }

// of reports whether c belongs to world id of registry owner. Containers without a home
// label predate it and count as the registry's own (as in gc).
func (c *container) of(id, owner string) bool {
	h := c.Config.Labels[compose.LabelHome]
	return c.world() == id && (h == owner || h == "")
}

func (c *container) describe(owner string) string {
	name := strings.TrimPrefix(c.Name, "/")
	switch h := c.Config.Labels[compose.LabelHome]; {
	case c.world() == "":
		return "container " + name + " (not a world)"
	case h != owner && h != "":
		return fmt.Sprintf("container %s (world %s of registry %s)", name, c.world(), registry.OwnerDir(h))
	default:
		return fmt.Sprintf("container %s (world %s)", name, c.world())
	}
}

type liveWorld struct {
	*registry.World
	a      *Analysis
	leases map[string]int
	env    map[string]string
	portOK bool // its ports check passed: its published ports really lead to its own containers
	// verified are the host:port addresses the ports check dialled successfully; --prove
	// connects only to these.
	verified map[string]bool
}

// reports says whether the world's compose analysis reported the live mount m of service
// svc as shared by every world (compose.Plan.Shared). The live mount must still be what the
// analysis saw: same kind, same external volume, and read-only if a read-only bind was
// reported. Bind sources are not compared: Docker Desktop rewrites them.
func (lw *liveWorld) reports(svc string, m mount) bool {
	for _, s := range lw.a.Plan.Shared {
		if s.Service != svc || s.Target != m.Destination || s.Type != m.Type {
			continue
		}
		if (s.Volume != "" && s.Volume != m.Name) || (s.ReadOnly && m.RW) {
			continue
		}
		return true
	}
	return false
}

// Run checks every registered world that is ready, has running containers and is not busy:
//
//   - ports: each leased port is published by running containers of this world for that
//     lease (protocol, container port, host address), by no other container, is leased to
//     no other world, and accepts TCP connections
//   - volumes: no named volume or bind source is mounted by containers of two worlds, except
//     mounts that both worlds' compose analysis reported as shared (external volumes,
//     system paths, read-only and file binds)
//
// With prove it also writes a random token into each world's Postgres (a table) and Redis
// (a key, expiring after 10 minutes), asserts that no other world can see it, and removes it.
// Only worlds whose ports check passed are written to: their ports lead to their own
// containers, not to whatever else may listen there.
//
// The world locks of the checked worlds are held until the end, so no `up` or `down` changes
// a world while it is checked; a world whose lock is taken is skipped.
func (d *Doctor) Run(ctx context.Context, prove bool) (*DoctorReport, error) {
	st, err := d.Reg.Load()
	if err != nil {
		return nil, err
	}
	locked := map[string]bool{}
	for id, w := range st.Worlds {
		if w.Phase != registry.Ready {
			continue
		}
		if unlock, err := d.Reg.LockWorld(id, 0); err == nil {
			locked[id] = true
			defer unlock()
		}
	}
	// Read again under the locks: an `up` or `down` that finished before them changed both.
	if st, err = d.Reg.Load(); err != nil {
		return nil, err
	}
	cs, err := d.containers(ctx)
	if err != nil {
		return nil, err
	}
	owner := d.Reg.Owner()
	rep := &DoctorReport{ProveRequested: prove}
	ws := make([]*registry.World, 0, len(st.Worlds))
	for _, w := range st.Worlds {
		ws = append(ws, w)
	}
	sort.Slice(ws, func(i, j int) bool { return ws[i].Dir < ws[j].Dir })
	var live []*liveWorld
	for _, w := range ws {
		dw := DoctorWorld{ID: w.ID, Dir: w.Dir, Project: w.Project}
		running := 0
		for _, c := range cs {
			if c.of(w.ID, owner) && c.State.Running {
				running++
			}
		}
		switch {
		case w.Phase != registry.Ready:
			dw.Skipped = "phase " + string(w.Phase)
		case !locked[w.ID]:
			dw.Skipped = "an `up` or `down` of it is running"
		case !exists(w.Dir):
			dw.Skipped = "its directory is gone"
		case running == 0:
			dw.Skipped = "no running containers"
		}
		if dw.Skipped == "" {
			a, err := Analyse(ctx, w.Dir, owner, d.Load)
			if err != nil {
				rep.Checks = append(rep.Checks, Check{Check: CheckCompose, World: w.ID, Detail: err.Error()})
				dw.Skipped = "its compose project could not be analysed"
			} else {
				leases := st.LeasesOf(w.ID)
				env := map[string]string{}
				for _, v := range envfile.Build(envfile.World{ID: w.ID, Project: w.Project, Config: a.Config, Ports: a.Plan.Ports, Leases: leases}) {
					env[v.Key] = v.Value
				}
				live = append(live, &liveWorld{World: w, a: a, leases: leases, env: env})
			}
		}
		rep.Worlds = append(rep.Worlds, dw)
	}

	rep.Checks = append(rep.Checks, d.checkPorts(ctx, live, cs, st, owner)...)
	rep.Checks = append(rep.Checks, checkVolumes(live, cs, owner)...)
	if prove {
		for _, k := range [][2]string{{CheckPostgres, "DATABASE_URL"}, {CheckRedis, "REDIS_URL"}} {
			checks, pairs := d.prove(ctx, k[0], k[1], live)
			rep.Checks = append(rep.Checks, checks...)
			rep.Proved = rep.Proved || pairs > 0
		}
	}
	rep.OK = len(rep.Failed()) == 0
	return rep, nil
}

// containers inspects every container on the daemon, running or not: a port or volume of a
// world may also be held by a container that is no world's. A container removed between
// listing and inspecting fails the inspect, so both are retried a few times.
func (d *Doctor) containers(ctx context.Context) ([]container, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		out, err := d.Query(ctx, "ps", "-aq", "--no-trunc")
		if err != nil {
			return nil, fmt.Errorf("listing containers: %w", err)
		}
		ids := strings.Fields(string(out))
		if len(ids) == 0 {
			return nil, nil
		}
		out, err = d.Query(ctx, append([]string{"inspect", "--type", "container"}, ids...)...)
		if err != nil {
			last = fmt.Errorf("inspecting containers: %w", err)
			continue
		}
		var cs []container
		if err := json.Unmarshal(out, &cs); err != nil {
			return nil, fmt.Errorf("parsing docker inspect: %w", err)
		}
		return cs, nil
	}
	return nil, last
}

// lease is a lease key (compose.PortRequest.Key: service/host_ip/target/proto[#n]) taken apart.
type lease struct {
	service string
	hostIP  string // "" for every address
	target  string // container port
	proto   string
}

func parseLease(key string) (lease, bool) {
	f := strings.Split(key, "/")
	if len(f) != 4 {
		return lease{}, false
	}
	proto, _, _ := strings.Cut(f[3], "#")
	return lease{service: f[0], hostIP: f[1], target: f[2], proto: proto}, true
}

// dialAddr is the address a client on this machine connects to for the lease's host port;
// the same one envfile puts into DATABASE_URL and REDIS_URL.
func (l lease) dialAddr(port int) string {
	host := l.hostIP
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// matches reports whether a publication (compose service, host address, "<container
// port>/<proto>") is this lease's.
func (l lease) matches(service, hostIP, portProto string) bool {
	target, proto, _ := strings.Cut(portProto, "/")
	return service == l.service && target == l.target && proto == l.proto && (l.hostIP == "" || l.hostIP == hostIP)
}

type publication struct {
	c         *container
	hostIP    string
	portProto string // "5432/tcp"
}

func (d *Doctor) checkPorts(ctx context.Context, live []*liveWorld, cs []container, st *registry.State, owner string) []Check {
	published := map[int][]publication{}
	for i := range cs {
		c := &cs[i]
		if !c.State.Running {
			continue
		}
		for pp, bs := range c.NetworkSettings.Ports {
			for _, b := range bs {
				if p, err := strconv.Atoi(b.HostPort); err == nil {
					published[p] = append(published[p], publication{c, b.HostIP, pp})
				}
			}
		}
	}
	leasedTo := map[int][]string{}
	for _, l := range st.Leases {
		leasedTo[l.Port] = append(leasedTo[l.Port], l.World)
	}
	var checks []Check
	for _, lw := range live {
		keys := make([]string, 0, len(lw.leases))
		for k := range lw.leases {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var probs []string
		for _, key := range keys {
			port := lw.leases[key]
			for _, other := range leasedTo[port] {
				if other != lw.ID {
					probs = append(probs, fmt.Sprintf("port %d (%s) is also leased to world %s", port, key, other))
				}
			}
			l, ok := parseLease(key)
			if !ok {
				probs = append(probs, fmt.Sprintf("port %d: unrecognised lease key %q", port, key))
				continue
			}
			own, foreign := false, map[*container]bool{}
			for _, p := range published[port] {
				switch {
				case !p.c.of(lw.ID, owner):
					if !foreign[p.c] {
						foreign[p.c] = true
						probs = append(probs, fmt.Sprintf("port %d (%s) is also published by %s", port, key, p.c.describe(owner)))
					}
				case l.matches(p.c.Config.Labels["com.docker.compose.service"], p.hostIP, p.portProto):
					own = true
				}
			}
			if !own {
				probs = append(probs, fmt.Sprintf("port %d (%s) is not published by service %s of this world for %s/%s",
					port, key, l.service, l.target, l.proto))
				continue
			}
			if len(foreign) == 0 && l.proto == "tcp" {
				addr := l.dialAddr(port)
				dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				conn, err := d.Dial(dctx, "tcp", addr)
				cancel()
				if err != nil {
					probs = append(probs, fmt.Sprintf("port %d (%s) is not reachable on %s: %v", port, key, addr, err))
				} else {
					conn.Close()
					if lw.verified == nil {
						lw.verified = map[string]bool{}
					}
					lw.verified[addr] = true
				}
			}
		}
		lw.portOK = len(probs) == 0
		c := Check{Check: CheckPorts, World: lw.ID, OK: lw.portOK, Detail: strings.Join(probs, "; ")}
		if c.OK {
			c.Detail = fmt.Sprintf("%d leased port(s), each published only by this world and reachable", len(keys))
		}
		checks = append(checks, c)
	}
	return checks
}

type mountUse struct {
	world    string
	where    string // container and path, for messages
	reported bool   // the world's compose analysis reported this mount as shared
}

func checkVolumes(live []*liveWorld, cs []container, owner string) []Check {
	byID := map[string]*liveWorld{}
	for _, lw := range live {
		byID[lw.ID] = lw
	}
	uses := map[string][]mountUse{} // "volume <name>" or "bind <source>" -> its mounts
	for i := range cs {
		c := &cs[i]
		lw := byID[c.world()]
		if lw == nil || !c.of(lw.ID, owner) {
			continue
		}
		svc := c.Config.Labels["com.docker.compose.service"]
		for _, m := range c.Mounts {
			var key string
			switch m.Type {
			case "volume":
				key = "volume " + m.Name
			case "bind":
				key = "bind " + m.Source
			default:
				continue
			}
			uses[key] = append(uses[key], mountUse{
				world:    lw.ID,
				where:    strings.TrimPrefix(c.Name, "/") + ":" + m.Destination,
				reported: lw.reports(svc, m),
			})
		}
	}
	keys := make([]string, 0, len(uses))
	for k := range uses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var checks []Check
	for i, a := range live {
		for _, b := range live[i+1:] {
			var bad, shared []string
			for _, key := range keys {
				var inA, inB []string
				reported := true
				for _, u := range uses[key] {
					switch u.world {
					case a.ID:
						inA = append(inA, u.where)
					case b.ID:
						inB = append(inB, u.where)
					default:
						continue
					}
					reported = reported && u.reported
				}
				switch {
				case len(inA) == 0 || len(inB) == 0:
				case reported:
					shared = append(shared, key)
				default:
					bad = append(bad, fmt.Sprintf("%s is mounted by both (%s; %s)", key,
						strings.Join(inA, ", "), strings.Join(inB, ", ")))
				}
			}
			c := Check{Check: CheckVolumes, World: a.ID, Other: b.ID, OK: len(bad) == 0, Detail: strings.Join(bad, "; ")}
			switch {
			case c.OK && len(shared) == 0:
				c.Detail = "no named volume or bind source in common"
			case c.OK:
				c.Detail = "in common only what was reported as shared: " + strings.Join(shared, ", ")
			}
			checks = append(checks, c)
		}
	}
	return checks
}

// prove runs the sentinel check of kind on every live world whose environment has urlVar:
// a token written in each must be readable there and in no other. It returns the checks
// and the number of pairs compared.
func (d *Doctor) prove(ctx context.Context, kind, urlVar string, live []*liveWorld) ([]Check, int) {
	type target struct {
		w     *liveWorld
		s     Sentinel
		token string
		url   string // verified endpoint, for a fresh connection at cleanup
	}
	var ts []target
	var checks []Check
	fail := func(w, detail string) { checks = append(checks, Check{Check: kind, World: w, Detail: detail}) }
	op := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, sentinelTimeout) }
	has := func(t target, token string) (bool, error) {
		octx, cancel := op()
		defer cancel()
		return t.s.Has(octx, token)
	}
	for _, lw := range live {
		u := lw.env[urlVar]
		if u == "" {
			continue
		}
		if !lw.portOK {
			// Its port may lead to someone else's listener: never send it credentials or data.
			fail(lw.ID, "not run: the ports check of this world failed")
			continue
		}
		if pu, err := url.Parse(u); err != nil || !lw.verified[pu.Host] {
			fail(lw.ID, "not run: its "+urlVar+" endpoint was not verified by the ports check")
			continue
		}
		octx, cancel := op()
		s, err := d.Open(octx, kind, u)
		cancel()
		if err != nil {
			fail(lw.ID, "connect: "+err.Error())
			continue
		}
		token := newToken()
		octx, cancel = op()
		err = s.Put(octx, token)
		cancel()
		if err != nil {
			s.Close()
			fail(lw.ID, "writing sentinel: "+err.Error())
			continue
		}
		t := target{lw, s, token, u}
		ts = append(ts, t)
		if ok, err := has(t, token); err != nil {
			fail(lw.ID, "reading back sentinel: "+err.Error())
		} else if !ok {
			fail(lw.ID, "sentinel written but not read back")
		}
	}
	pairs := 0
	for i, a := range ts {
		for _, b := range ts[i+1:] {
			var probs []string
			for _, p := range [][2]target{{a, b}, {b, a}} {
				found, err := has(p[1], p[0].token)
				switch {
				case err != nil:
					probs = append(probs, fmt.Sprintf("reading %s: %v", p[1].w.ID, err))
				case found:
					probs = append(probs, fmt.Sprintf("sentinel written in %s is visible in %s", p[0].w.ID, p[1].w.ID))
				}
			}
			// A miss only proves isolation while the token is still there in its own world
			// (the Redis key expires).
			for _, t := range []target{a, b} {
				if ok, err := has(t, t.token); err != nil {
					probs = append(probs, fmt.Sprintf("not verified: re-reading the sentinel of %s: %v", t.w.ID, err))
				} else if !ok {
					probs = append(probs, fmt.Sprintf("not verified: the sentinel of %s is gone from it", t.w.ID))
				}
			}
			c := Check{Check: kind, World: a.w.ID, Other: b.w.ID, OK: len(probs) == 0, Detail: strings.Join(probs, "; ")}
			if c.OK {
				c.Detail = "a token written in each is absent in the other"
			}
			pairs++
			checks = append(checks, c)
		}
	}
	// Clean up even if ctx was cancelled, each with its own budget; the Redis key expires anyway.
	// A connection broken by an interrupted exchange cannot be reused, so a failed removal is
	// retried once on a fresh connection to the same (verified) endpoint.
	for _, t := range ts {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sentinelTimeout)
		err := t.s.Drop(cctx, t.token)
		t.s.Close()
		if err != nil {
			if s, oerr := d.Open(cctx, kind, t.url); oerr != nil {
				err = errors.Join(err, oerr)
			} else {
				err = s.Drop(cctx, t.token)
				s.Close()
			}
		}
		if err != nil {
			fail(t.w.ID, fmt.Sprintf("could not remove sentinel %s: %v", t.token, err))
		}
		cancel()
	}
	return checks, pairs
}

func newToken() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails (crypto/rand panics instead)
	return hex.EncodeToString(b)
}
