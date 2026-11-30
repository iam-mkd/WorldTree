package world

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/iam-mkd/WorldTree/internal/registry"
)

var errCrash = errors.New("simulated crash")

// TestUpConvergesAfterCrashAtEveryStep kills `up` (the crash hook stops it as if the process
// died) right after each step, then runs a fresh `up`: it must reach ready with the ports the
// crashed run leased, one world, one lease per port, and the world's files in place.
func TestUpConvergesAfterCrashAtEveryStep(t *testing.T) {
	for _, step := range []string{stepRegistered, stepFiles, stepStarted} {
		t.Run(step, func(t *testing.T) {
			u, fd := newTestUpper(t, colliding)
			dir := projectDir(t, "docker-compose.yml")
			u.crashAfter = func(s string) error {
				if s == step {
					return errCrash
				}
				return nil
			}
			if _, err := u.Up(context.Background(), dir); !errors.Is(err, errCrash) {
				t.Fatalf("crashed up: err = %v", err)
			}
			st := load(t, u.Reg)
			id := ID(dir)
			if w := st.Worlds[id]; w == nil || w.Phase != registry.Creating {
				t.Fatalf("after crash at %s: world = %+v, want creating", step, w)
			}
			leased := st.LeasesOf(id)

			u.crashAfter = nil // the next run is a fresh process
			fd.calls = nil
			res, err := u.Up(context.Background(), dir)
			if err != nil {
				t.Fatalf("re-run after crash at %s: %v", step, err)
			}
			st = load(t, u.Reg)
			if len(st.Worlds) != 1 || st.Worlds[id].Phase != registry.Ready {
				t.Errorf("worlds = %+v, want one ready world", st.Worlds)
			}
			if len(st.Leases) != len(leased) {
				t.Errorf("leases = %v, want %d", st.Leases, len(leased))
			}
			for k, p := range leased {
				if res.Leases[k] != p {
					t.Errorf("lease %s moved %d -> %d", k, p, res.Leases[k])
				}
			}
			for _, f := range []string{OverridePath, EnvPath, ".worldtree/.gitignore"} {
				if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
					t.Errorf("%s missing after re-run: %v", f, err)
				}
			}
			if len(fd.calls) != 1 || !strings.Contains(strings.Join(fd.calls[0], " "), "up -d --wait") {
				t.Errorf("re-run docker calls = %v, want one compose up", fd.calls)
			}
		})
	}
}

// TestUpReleasesLeaseTakenByAnotherProcess closes the known gap: a leased port grabbed by a
// non-worldtree process made every re-run fail on it. Now `up` re-leases it.
func TestUpReleasesLeaseTakenByAnotherProcess(t *testing.T) {
	u, _ := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	first, err := u.Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var key string
	var stolen int
	for k, p := range first.Leases {
		key, stolen = k, p
	}

	var log bytes.Buffer
	u.Log = &log
	u.Alloc.Probe = func(p int) bool { return p != stolen } // someone else listens on it; our containers do not
	second, err := u.Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := second.Leases[key]; p == stolen || p < 41000 || p > 41999 {
		t.Errorf("lease %s = %d, want a new port in range (old %d)", key, p, stolen)
	}
	if n := len(load(t, u.Reg).Leases); n != 1 {
		t.Errorf("registry has %d leases, want 1", n)
	}
	if !strings.Contains(log.String(), "port "+strconv.Itoa(stolen)) {
		t.Errorf("no notice about the re-leased port in log: %q", log.String())
	}
	ov, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(OverridePath)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ov), strconv.Itoa(second.Leases[key])) || strings.Contains(string(ov), strconv.Itoa(stolen)) {
		t.Errorf("override not rewritten with the new port:\n%s", ov)
	}
}

func TestParsePublishedPorts(t *testing.T) {
	// Real `docker ps --format {{.Ports}}` shapes: single IPv4/IPv6 mappings, a loopback bind,
	// an unpublished port, and a range Docker CLI >= 29 groups (one container, two lines).
	out := "0.0.0.0:21000->8080/tcp, [::]:21000->8080/tcp\n" +
		"127.0.0.1:21005->5432/tcp, 6379/tcp\n" +
		"0.0.0.0:21001-21003->7100-7102/tcp, [::]:21001-21003->7100-7102/tcp\n"
	got := parsePublishedPorts(out)
	want := map[int]bool{21000: true, 21001: true, 21002: true, 21003: true, 21005: true}
	if len(got) != len(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	for p := range want {
		if !got[p] {
			t.Errorf("port %d not recognised as published (got %v)", p, got)
		}
	}
}

// TestUpKeepsLeasePublishedByOwnContainers: a re-run of a running world sees its own ports as
// busy; they must be kept, not re-leased.
func TestUpKeepsLeasePublishedByOwnContainers(t *testing.T) {
	u, _ := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	first, err := u.Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var port int
	for _, p := range first.Leases {
		port = p
	}
	u.Alloc.Probe = func(int) bool { return false }
	u.Query = func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "ps" && strings.Contains(strings.Join(args, " "), "{{.Ports}}") {
			return []byte("0.0.0.0:" + strconv.Itoa(port) + "->5432/tcp, [::]:" + strconv.Itoa(port) + "->5432/tcp\n"), nil
		}
		return nil, nil
	}
	second, err := u.Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for k, p := range first.Leases {
		if second.Leases[k] != p {
			t.Errorf("own port re-leased: %s %d -> %d", k, p, second.Leases[k])
		}
	}
}
