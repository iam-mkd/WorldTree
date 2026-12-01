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

type fakeMount struct{ typ, name, dest string }

type fakeContainer struct {
	name, world, home, service string
	running                    bool
	ports                      []int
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
		ports[fmt.Sprintf("%d/tcp", p)] = []map[string]string{{"HostIp": "0.0.0.0", "HostPort": fmt.Sprint(p)}}
	}
	var mounts []map[string]string
	for _, m := range c.mounts {
		mm := map[string]string{"Type": m.typ, "Destination": m.dest}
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
				ports: []int{f.port(r, "db")}, mounts: []fakeMount{
					{"volume", r.Project + "_data", "/var/lib/postgresql/data"}, {"volume", "shared", "/shared"}}},
			fakeContainer{name: r.Project + "-cache-1", world: r.ID, home: u.Reg.Owner(), service: "cache", running: true,
				ports: []int{f.port(r, "cache")}})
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
	if got := f.checks(rep); got != want || !rep.OK || !rep.Proved {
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
		mounts: []fakeMount{{"volume", f.a.Project + "_data", "/steal"}}})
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
		f.containers[i].mounts = append(f.containers[i].mounts, fakeMount{"bind", "/srv/uploads", "/uploads"})
	}
	if f.run(t).OK {
		t.Fatal("doctor passed with a writable bind mounted by both worlds")
	}
}

func TestDoctorFailsOnPortOfAnotherContainer(t *testing.T) {
	f := newDoctorFixture(t)
	pa := f.port(f.a, "db")
	f.containers = append(f.containers, fakeContainer{name: "squatter", running: true, ports: []int{pa}})
	rep := f.run(t)
	failed := rep.Failed()
	if len(failed) != 1 || failed[0].Check != CheckPorts || failed[0].World != f.a.ID ||
		!strings.Contains(failed[0].Detail, "squatter (not a world)") {
		t.Fatalf("want world A's ports check to name the squatter, got %+v", failed)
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
	if len(details) != 2 || !strings.Contains(all, "not published by any running container") ||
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

func TestLeaseAddr(t *testing.T) {
	for key, want := range map[string]string{
		"db//5432/tcp":          "tcp 127.0.0.1:21000",
		"db/0.0.0.0/5432/tcp#2": "tcp 127.0.0.1:21000",
		"db/127.0.0.2/5432/tcp": "tcp 127.0.0.2:21000",
		"dns/::1/53/udp":        "udp [::1]:21000",
		"not-a-key":             " ",
	} {
		proto, addr := leaseAddr(key, 21000)
		if got := proto + " " + addr; got != want {
			t.Errorf("leaseAddr(%q) = %q, want %q", key, got, want)
		}
	}
}
