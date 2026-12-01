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

// TestUpOwnPortsFollowContainerState: a re-run sees its own ports as busy. Ports a live
// container is configured to publish (running, or created: still being started by the daemon
// after a killed `up`) are kept; a port held while the world's container is exited belongs
// to someone else and is re-leased.
func TestUpOwnPortsFollowContainerState(t *testing.T) {
	for state, keep := range map[string]bool{"running": true, "created": true, "restarting": true, "exited": false} {
		t.Run(state, func(t *testing.T) {
			u, _ := newTestUpper(t, colliding)
			dir := projectDir(t, "docker-compose.yml")
			first, err := u.Up(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			var key string
			var port int
			for k, p := range first.Leases {
				key, port = k, p
			}
			u.Alloc.Probe = func(p int) bool { return p != port } // the leased port is bound
			u.Query = func(_ context.Context, args ...string) ([]byte, error) {
				call := strings.Join(args, " ")
				switch {
				case strings.Contains(call, LabelCleanup):
					return nil, nil // no cleanup container
				case args[0] == "ps" && args[1] == "-aq":
					return []byte("c1\n"), nil
				case args[0] == "inspect":
					return []byte(state + " " + strconv.Itoa(port) + "\n"), nil
				}
				return nil, nil
			}
			second, err := u.Up(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if kept := second.Leases[key] == port; kept != keep {
				t.Errorf("container %s: lease %d -> %d, want kept=%v", state, port, second.Leases[key], keep)
			}
		})
	}
}
