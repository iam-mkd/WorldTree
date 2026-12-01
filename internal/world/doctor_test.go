package world

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/registry"
)

// doctorCfg: a Postgres with its own volume and an external one (reported as shared), and a Redis.
const doctorCfg = `{"name":"app","services":{
"db":{"image":"postgres:17","ports":[{"target":5432,"published":"5432","protocol":"tcp"}],
 "volumes":[{"type":"volume","source":"data","target":"/var/lib/postgresql/data"},
            {"type":"volume","source":"shared","target":"/shared"}]},
"cache":{"image":"redis:7","ports":[{"target":6379,"published":"6379","protocol":"tcp"}]}},
"volumes":{"data":{"name":"app_data"},"shared":{"name":"shared","external":true}}}`

type fakeMount struct {
	typ, name, dest string
	ro              bool
}

// fakePort is a publication: host port -> "<container port>/<proto>" on 0.0.0.0.
type fakePort struct {
	host int
	spec string
}

type fakeContainer struct {
	name, world, home, service string
	running                    bool
	ports                      []fakePort
	mounts                     []fakeMount
}

func (c fakeContainer) inspect() map[string]any {
	labels := map[string]string{}
	if c.world != "" {
		labels[compose.LabelWorld] = c.world
		labels[compose.LabelHome] = c.home
		labels["com.docker.compose.service"] = c.service
	}
	ports := map[string]any{}
	for _, p := range c.ports {
		ports[p.spec] = []map[string]string{{"HostIp": "0.0.0.0", "HostPort": fmt.Sprint(p.host)}}
	}
	var mounts []map[string]any
	for _, m := range c.mounts {
		mm := map[string]any{"Type": m.typ, "Destination": m.dest, "RW": !m.ro}
		if m.typ == "volume" {
			mm["Name"] = m.name
		} else {
			mm["Source"] = m.name
		}
		mounts = append(mounts, mm)
	}
	return map[string]any{"Name": "/" + c.name, "State": map[string]bool{"Running": c.running},
		"Config": map[string]any{"Labels": labels}, "Mounts": mounts, "NetworkSettings": map[string]any{"Ports": ports}}
}

type fakeStore struct{ tokens map[string]bool }

type fakeSentinel struct{ st *fakeStore }

func (f fakeSentinel) Put(_ context.Context, t string) error { f.st.tokens[t] = true; return nil }
func (f fakeSentinel) Has(_ context.Context, t string) (bool, error) {
	return f.st.tokens[t], nil
}
func (f fakeSentinel) Drop(_ context.Context, t string) error { delete(f.st.tokens, t); return nil }
func (f fakeSentinel) Close() error                           { return nil }

type doctorFixture struct {
	d          *Doctor
	reg        *registry.Registry
	a, b       *UpResult
	containers []fakeContainer
	stores     map[string]*fakeStore // by url
	dialErr    error
}

// newDoctorFixture brings up two worlds of doctorCfg (fake Docker) and describes their
// containers as a real `up` would leave them.
func newDoctorFixture(t *testing.T) *doctorFixture {
	t.Helper()
	u, _ := newTestUpper(t, doctorCfg)
	f := &doctorFixture{reg: u.Reg, stores: map[string]*fakeStore{}}
	var err error
	if f.a, err = u.Up(context.Background(), projectDir(t, "docker-compose.yml")); err != nil {
		t.Fatal(err)
	}
	if f.b, err = u.Up(context.Background(), projectDir(t, "docker-compose.yml")); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*UpResult{f.a, f.b} {
		f.containers = append(f.containers,
			fakeContainer{name: r.Project + "-db-1", world: r.ID, home: u.Reg.Owner(), service: "db", running: true,
				ports: []fakePort{{f.port(r, "db"), "5432/tcp"}}, mounts: []fakeMount{
					{typ: "volume", name: r.Project + "_data", dest: "/var/lib/postgresql/data"},
					{typ: "volume", name: "shared", dest: "/shared"}}},
			fakeContainer{name: r.Project + "-cache-1", world: r.ID, home: u.Reg.Owner(), service: "cache", running: true,
				ports: []fakePort{{f.port(r, "cache"), "6379/tcp"}}})
	}
	f.d = &Doctor{
		Reg:  u.Reg,
		Load: u.Load,
		Query: func(_ context.Context, args ...string) ([]byte, error) {
			switch args[0] {
			case "ps":
				var ids []string
				for i := range f.containers {
					ids = append(ids, fmt.Sprint(i))
				}
				return []byte(strings.Join(ids, "\n")), nil
			case "inspect":
				var out []map[string]any
				for _, c := range f.containers {
					out = append(out, c.inspect())
				}
				return json.Marshal(out)
			}
			return nil, fmt.Errorf("unexpected docker %v", args)
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			if f.dialErr != nil {
				return nil, f.dialErr
			}
			c, s := net.Pipe()
			s.Close()
			return c, nil
		},
		Open: func(_ context.Context, _ string, url string) (Sentinel, error) {
			if f.stores[url] == nil {
				f.stores[url] = &fakeStore{tokens: map[string]bool{}}
			}
			return fakeSentinel{f.stores[url]}, nil
		},
	}
	return f
}

func (f *doctorFixture) port(r *UpResult, svc string) int {
	for _, p := range r.Plan.Ports {
		if p.Service == svc {
			return r.Leases[p.Key]
		}
	}
	panic("no port for " + svc)
}

func (f *doctorFixture) run(t *testing.T) *DoctorReport {
	t.Helper()
	rep, err := f.d.Run(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// checks renders the report as "check world other ok" lines (worlds as a/b).
func (f *doctorFixture) checks(rep *DoctorReport) string {
	name := map[string]string{f.a.ID: "a", f.b.ID: "b", "": "-"}
	var lines []string
	for _, c := range rep.Checks {
		lines = append(lines, fmt.Sprintf("%s %s %s %v", c.Check, name[c.World], name[c.Other], c.OK))
	}
	return strings.Join(lines, "\n")
}

func (f *doctorFixture) detail(rep *DoctorReport, check string) string {
	for _, c := range rep.Checks {
		if c.Check == check {
			return c.Detail
		}
	}
	return ""
}

// The two worlds are given in dir order; the fixture's a/b follow creation order.
func sortedAB(f *doctorFixture) (string, string) {
	if f.a.Dir < f.b.Dir {
		return "a", "b"
	}
	return "b", "a"
}

func TestDoctorPassesOnIsolatedWorlds(t *testing.T) {
	f := newDoctorFixture(t)
	rep := f.run(t)
	x, y := sortedAB(f)
	want := strings.Join([]string{
		"ports " + x + " - true", "ports " + y + " - true",
		"volumes " + x + " " + y + " true",
		"postgres " + x + " " + y + " true",
		"redis " + x + " " + y + " true",
	}, "\n")
	if got := f.checks(rep); got != want || !rep.OK || !rep.Proved || !rep.ProveRequested {
		t.Fatalf("checks:\n%s\nwant:\n%s\n(ok=%v)", got, want, rep.OK)
	}
	if d := f.detail(rep, CheckVolumes); !strings.Contains(d, "reported as shared: volume shared") {
		t.Errorf("external volume should be accepted as reported shared: %q", d)
	}
	if len(f.stores) != 4 {
		t.Errorf("want a Postgres and a Redis per world, opened %d stores", len(f.stores))
	}
	for u, s := range f.stores {
		if len(s.tokens) != 0 {
			t.Errorf("sentinel left in %s: %v", u, s.tokens)
		}
	}
}

func TestDoctorFailsOnDeliberatelySharedVolume(t *testing.T) {
	f := newDoctorFixture(t)
	f.containers = append(f.containers, fakeContainer{name: "intruder", world: f.b.ID, home: f.reg.Owner(), running: true,
		mounts: []fakeMount{{typ: "volume", name: f.a.Project + "_data", dest: "/steal"}}})
	rep := f.run(t)
	if rep.OK {
		t.Fatal("doctor passed with world A's database volume mounted by world B")
	}
	failed := rep.Failed()
	if len(failed) != 1 || failed[0].Check != CheckVolumes {
		t.Fatalf("want only the volumes check to fail, got %+v", failed)
	}
	if d := failed[0].Detail; !strings.Contains(d, "volume "+f.a.Project+"_data") || !strings.Contains(d, "intruder:/steal") {
		t.Errorf("detail should name the volume and the container: %q", d)
	}
}

func TestDoctorFailsOnSharedBindNotReported(t *testing.T) {
	f := newDoctorFixture(t)
	for i := range f.containers {
		f.containers[i].mounts = append(f.containers[i].mounts, fakeMount{typ: "bind", name: "/srv/uploads", dest: "/uploads"})
	}
	if f.run(t).OK {
		t.Fatal("doctor passed with a writable bind mounted by both worlds")
	}
}

func TestDoctorFailsOnPortOfAnotherContainer(t *testing.T) {
	f := newDoctorFixture(t)
	pa := f.port(f.a, "db")
	f.containers = append(f.containers, fakeContainer{name: "squatter", running: true, ports: []fakePort{{pa, "80/tcp"}}})
	rep := f.run(t)
	var got []string
	for _, c := range rep.Failed() {
		if c.World != f.a.ID {
			t.Errorf("unexpected failure of another world: %+v", c)
		}
		got = append(got, c.Check+": "+c.Detail)
	}
	all := strings.Join(got, "\n")
	if len(got) != 3 || !strings.Contains(all, "ports: port "+fmt.Sprint(pa)) || !strings.Contains(all, "squatter (not a world)") ||
		!strings.Contains(all, "postgres: not run") || !strings.Contains(all, "redis: not run") {
		t.Fatalf("want A's ports check to name the squatter and A's proofs not run, got:\n%s", all)
	}
	for u := range f.stores {
		if strings.Contains(u, fmt.Sprint(pa)) {
			t.Errorf("doctor connected to the squatter's port: %s", u)
		}
	}
	if rep.Proved {
		t.Error("proved must be false when no pair was compared")
	}
}

func TestDoctorRequiresPublicationOfTheLeasedProtocol(t *testing.T) {
	f := newDoctorFixture(t)
	f.containers[1].ports[0].spec = "6379/udp" // world A's cache publishes its port, but for UDP
	failed := f.run(t).Failed()
	if len(failed) == 0 || failed[0].Check != CheckPorts || !strings.Contains(failed[0].Detail, "for 6379/tcp") {
		t.Fatalf("want A's ports check to fail on the protocol, got %+v", failed)
	}
}

func TestDoctorSharedExceptionMustMatchTheLiveMount(t *testing.T) {
	f := newDoctorFixture(t)
	for i := range f.containers {
		for j, m := range f.containers[i].mounts {
			if m.dest == "/shared" { // reported as an external volume, but running as a writable bind
				f.containers[i].mounts[j] = fakeMount{typ: "bind", name: "/srv/shared", dest: "/shared"}
			}
		}
	}
	failed := f.run(t).Failed()
	if len(failed) != 1 || failed[0].Check != CheckVolumes || !strings.Contains(failed[0].Detail, "bind /srv/shared") {
		t.Fatalf("want the volumes check to fail on the bind, got %+v", failed)
	}
}

func TestDoctorSkipsBusyWorld(t *testing.T) {
	f := newDoctorFixture(t)
	unlock, err := f.reg.LockWorld(f.a.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	rep := f.run(t)
	if !rep.OK || rep.Proved || !rep.ProveRequested {
		t.Errorf("ok=%v proved=%v requested=%v; want ok, not proved (one world left), requested", rep.OK, rep.Proved, rep.ProveRequested)
	}
	for _, w := range rep.Worlds {
		if w.ID == f.a.ID && !strings.Contains(w.Skipped, "running") {
			t.Errorf("busy world skipped = %q", w.Skipped)
		}
	}
}

// expiring forgets its tokens after the first read, like a Redis key whose TTL ran out.
type expiring struct {
	fakeSentinel
	reads *int
}

func (e expiring) Has(ctx context.Context, t string) (bool, error) {
	if *e.reads++; *e.reads > 1 {
		clear(e.st.tokens)
	}
	return e.fakeSentinel.Has(ctx, t)
}

func TestDoctorDoesNotCountAMissAfterTheSentinelExpired(t *testing.T) {
	f := newDoctorFixture(t)
	open := f.d.Open
	f.d.Open = func(ctx context.Context, kind, url string) (Sentinel, error) {
		s, err := open(ctx, kind, url)
		if kind == CheckRedis && err == nil {
			return expiring{s.(fakeSentinel), new(int)}, nil
		}
		return s, err
	}
	failed := f.run(t).Failed()
	if len(failed) != 1 || failed[0].Check != CheckRedis || !strings.Contains(failed[0].Detail, "not verified") {
		t.Fatalf("want the Redis pair not verified, got %+v", failed)
	}
}

func TestDoctorFailsOnUnpublishedOrUnreachablePort(t *testing.T) {
	f := newDoctorFixture(t)
	f.containers[1].running = false // world A's cache stopped: its port is published by no one
	f.dialErr = errors.New("connection refused")
	rep := f.run(t)
	var details []string
	for _, c := range rep.Failed() {
		if c.Check == CheckPorts {
			details = append(details, c.Detail)
		}
	}
	all := strings.Join(details, "\n")
	if len(details) != 2 || !strings.Contains(all, "not published by service cache of this world") ||
		!strings.Contains(all, "not reachable") {
		t.Fatalf("port failures:\n%s", all)
	}
}

func TestDoctorFailsWhenSentinelLeaks(t *testing.T) {
	f := newDoctorFixture(t)
	shared := &fakeStore{tokens: map[string]bool{}}
	open := f.d.Open
	f.d.Open = func(ctx context.Context, kind, url string) (Sentinel, error) {
		if kind == CheckRedis {
			return fakeSentinel{shared}, nil // both worlds reach one Redis
		}
		return open(ctx, kind, url)
	}
	rep := f.run(t)
	failed := rep.Failed()
	if len(failed) != 1 || failed[0].Check != CheckRedis || !strings.Contains(failed[0].Detail, "is visible in") {
		t.Fatalf("want the Redis check to fail, got %+v", failed)
	}
	if len(shared.tokens) != 0 {
		t.Errorf("sentinels left behind: %v", shared.tokens)
	}
}

func TestDoctorSkipsWorldsThatAreNotRunning(t *testing.T) {
	f := newDoctorFixture(t)
	for i := range f.containers {
		if f.containers[i].world == f.b.ID {
			f.containers[i].running = false
		}
	}
	if err := f.reg.Update(func(s *registry.State) error {
		w := *s.Worlds[f.a.ID]
		w.Phase = registry.Creating
		s.Put(w, w.UpdatedAt)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rep := f.run(t)
	if !rep.OK || len(rep.Checks) != 0 {
		t.Fatalf("want no checks for two skipped worlds, got %+v", rep.Checks)
	}
	got := map[string]string{}
	for _, w := range rep.Worlds {
		got[w.ID] = w.Skipped
	}
	if got[f.a.ID] != "phase creating" || got[f.b.ID] != "no running containers" {
		t.Errorf("skipped = %v", got)
	}
}

func TestLeaseParsing(t *testing.T) {
	for key, want := range map[string]string{
		"db//5432/tcp":          "tcp 127.0.0.1:21000",
		"db/0.0.0.0/5432/tcp#2": "tcp 127.0.0.1:21000",
		"db/::/5432/tcp":        "tcp [::1]:21000",
		"db/127.0.0.2/5432/tcp": "tcp 127.0.0.2:21000",
		"dns/::1/53/udp":        "udp [::1]:21000",
	} {
		l, ok := parseLease(key)
		if got := l.proto + " " + l.dialAddr(21000); !ok || got != want {
			t.Errorf("parseLease(%q) = %q, %v; want %q", key, got, ok, want)
		}
	}
	if _, ok := parseLease("not-a-key"); ok {
		t.Error("parseLease accepted a malformed key")
	}
	l, _ := parseLease("db/127.0.0.1/5432/tcp")
	for _, c := range []struct {
		svc, ip, spec string
		want          bool
	}{
		{"db", "127.0.0.1", "5432/tcp", true}, {"db", "0.0.0.0", "5432/tcp", false},
		{"db", "127.0.0.1", "5432/udp", false}, {"db", "127.0.0.1", "80/tcp", false},
		{"cache", "127.0.0.1", "5432/tcp", false},
	} {
		if got := l.matches(c.svc, c.ip, c.spec); got != c.want {
			t.Errorf("matches(%s, %s, %s) = %v", c.svc, c.ip, c.spec, got)
		}
	}
}

func TestDoctorRequiresPublicationByTheLeasedService(t *testing.T) {
	f := newDoctorFixture(t)
	f.containers[0].service, f.containers[1].service = "cache", "db" // A's ports published by the wrong services
	rep := f.run(t)
	var ports, proofs int
	for _, c := range rep.Failed() {
		switch {
		case c.Check == CheckPorts && c.World == f.a.ID && strings.Contains(c.Detail, "not published by service"):
			ports++
		case strings.Contains(c.Detail, "not run"):
			proofs++
		}
	}
	if ports != 1 || proofs != 2 {
		t.Fatalf("want A's ports check failed and both proofs not run, got %+v", rep.Failed())
	}
}

func TestDoctorProvesOnlyAtTheVerifiedEndpoint(t *testing.T) {
	opened := 0
	d := &Doctor{Open: func(context.Context, string, string) (Sentinel, error) {
		opened++
		return fakeSentinel{&fakeStore{tokens: map[string]bool{}}}, nil
	}}
	lw := &liveWorld{World: &registry.World{ID: "w1"}, portOK: true,
		env:      map[string]string{"REDIS_URL": "redis://127.0.0.1:21001"},
		verified: map[string]bool{"[::1]:21001": true}} // its ports check dialled another address
	checks, pairs := d.prove(context.Background(), CheckRedis, "REDIS_URL", []*liveWorld{lw})
	if opened != 0 || pairs != 0 || len(checks) != 1 || !strings.Contains(checks[0].Detail, "not verified by the ports check") {
		t.Fatalf("opened %d, checks %+v; want no connection to an unverified endpoint", opened, checks)
	}
}

// brokenDrop is a connection that an interrupted exchange left unusable: its Drop fails.
type brokenDrop struct{ fakeSentinel }

func (brokenDrop) Drop(context.Context, string) error { return errors.New("connection unusable") }

func TestDoctorRemovesSentinelOnAFreshConnectionAfterAFailedDrop(t *testing.T) {
	f := newDoctorFixture(t)
	open := f.d.Open
	opens := map[string]int{}
	f.d.Open = func(ctx context.Context, kind, url string) (Sentinel, error) {
		s, err := open(ctx, kind, url)
		if opens[url]++; opens[url] == 1 && kind == CheckRedis {
			return brokenDrop{s.(fakeSentinel)}, err
		}
		return s, err
	}
	rep := f.run(t)
	if !rep.OK {
		t.Fatalf("cleanup on a fresh connection should succeed: %+v", rep.Failed())
	}
	for u, s := range f.stores {
		if len(s.tokens) != 0 {
			t.Errorf("sentinel left in %s: %v", u, s.tokens)
		}
		if want := map[bool]int{true: 2, false: 1}[strings.HasPrefix(u, "redis:")]; opens[u] != want {
			t.Errorf("%s opened %d times, want %d", u, opens[u], want)
		}
	}
}
