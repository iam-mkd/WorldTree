//go:build integration

// Integration tests against a real Docker daemon: no fakes. Run with
//
//	go test -tags integration -timeout 30m ./internal/world/
//
// They use a temporary registry (never the user's), real images and real ports, and remove
// every world they create, also when they fail.
package world

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/registry"
)

// syncBuffer collects compose output from up and down; printed only if the test fails.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t   *testing.T
	reg *registry.Registry
	log *syncBuffer
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if _, err := compose.CheckVersion(context.Background()); err != nil {
		t.Fatalf("integration tests need docker compose >= 2.24: %v", err)
	}
	if _, err := queryDocker(context.Background(), "info", "--format", "{{.ServerVersion}}"); err != nil {
		t.Fatalf("integration tests need a running Docker daemon: %v", err)
	}
	reg, err := registry.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, reg: reg, log: &syncBuffer{}}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("docker output:\n%s", h.log.String())
		}
	})
	return h
}

// up brings a world up and registers a cleanup that removes it even if the test fails.
func (h *harness) up(dir string) *UpResult {
	h.t.Helper()
	h.t.Cleanup(func() {
		if _, err := NewDowner(h.reg, h.log).Down(context.Background(), dir); err != nil {
			h.t.Errorf("cleanup down %s: %v", dir, err)
		}
	})
	res, err := NewUpper(h.reg, h.log).Up(context.Background(), dir)
	if err != nil {
		h.t.Fatalf("up %s: %v", dir, err)
	}
	return res
}

func (h *harness) down(dir string) *DownResult {
	h.t.Helper()
	res, err := NewDowner(h.reg, h.log).Down(context.Background(), dir)
	if err != nil {
		h.t.Fatalf("down %s: %v", dir, err)
	}
	return res
}

// labelled counts the Docker resources carrying the world label of id.
func (h *harness) labelled(id string) string {
	h.t.Helper()
	filter := "label=" + compose.LabelWorld + "=" + id
	var parts []string
	for _, list := range [][]string{
		{"ps", "-aq", "--filter", filter},
		{"volume", "ls", "-q", "--filter", filter},
		{"network", "ls", "-q", "--filter", filter},
	} {
		out, err := queryDocker(context.Background(), list...)
		if err != nil {
			h.t.Fatal(err)
		}
		parts = append(parts, fmt.Sprintf("%s=%d", list[0], len(strings.Fields(string(out)))))
	}
	return strings.Join(parts, " ")
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func leasedPort(t *testing.T, res *UpResult, service string, target uint32) int {
	t.Helper()
	for _, r := range res.Plan.Ports {
		if r.Service == service && r.Port.Target == target {
			return res.Leases[r.Key]
		}
	}
	t.Fatalf("no leased port for %s:%d", service, target)
	return 0
}

// request sends one request bounded by timeout, including reading the body.
func request(method, u string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	return string(body), nil
}

// waitGet retries GET until the app answers 200 (it has no healthcheck, so `up --wait` can
// return before Spring has started), then returns the body. Only safe methods are retried.
func waitGet(t *testing.T, u string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		body, err := request(http.MethodGet, u, 10*time.Second)
		if err == nil {
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s: %v", u, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// once sends a non-idempotent request exactly once; a retry could write twice.
func once(t *testing.T, method, u string) string {
	t.Helper()
	body, err := request(method, u, 30*time.Second)
	if err != nil {
		t.Fatalf("%s %s: %v", method, u, err)
	}
	return body
}

// TestIntegrationTwoWorldsAreIsolated is the Day 7 acceptance test: two copies of the Spring
// sample, whose compose file collides on container names, host ports and volume names, run
// side by side; a note written through world A's app (Postgres + Redis) is absent in world B;
// down leaves nothing labelled behind and an empty registry.
func TestIntegrationTwoWorldsAreIsolated(t *testing.T) {
	h := newHarness(t)
	root := t.TempDir()
	dirA, dirB := filepath.Join(root, "agent-a"), filepath.Join(root, "agent-b")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dirA)
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dirB)

	a := h.up(dirA)
	b := h.up(dirB)
	if a.Project == b.Project {
		t.Fatalf("both worlds use project %s", a.Project)
	}
	for ka, pa := range a.Leases {
		for kb, pb := range b.Leases {
			if pa == pb {
				t.Errorf("port %d leased to both worlds (%s, %s)", pa, ka, kb)
			}
		}
	}

	appA := fmt.Sprintf("http://127.0.0.1:%d/notes", leasedPort(t, a, "app", 8080))
	appB := fmt.Sprintf("http://127.0.0.1:%d/notes", leasedPort(t, b, "app", 8080))
	waitGet(t, appA) // both apps ready before the single write
	waitGet(t, appB)
	once(t, http.MethodPost, appA+"?text="+url.QueryEscape("only-in-a"))
	if got := once(t, http.MethodGet, appA); !strings.Contains(got, "only-in-a") || !strings.Contains(got, `"writes":"1"`) {
		t.Errorf("world A lost its own write: %s", got)
	}
	if got := once(t, http.MethodGet, appB); strings.Contains(got, "only-in-a") || !strings.Contains(got, `"writes":"null"`) {
		t.Errorf("world A's data (Postgres or Redis) leaked into world B: %s", got)
	}

	worlds, err := List(context.Background(), h.reg, queryDocker)
	if err != nil {
		t.Fatal(err)
	}
	if len(worlds) != 2 {
		t.Fatalf("ps lists %d worlds, want 2", len(worlds))
	}
	for _, w := range worlds {
		if w.Phase != registry.Ready || w.Running != 3 || w.Containers != 3 {
			t.Errorf("world %s: phase %s, %d/%d running; want ready, 3/3", w.ID, w.Phase, w.Running, w.Containers)
		}
	}

	for _, w := range []*UpResult{a, b} {
		h.down(w.Dir)
		if got := h.labelled(w.ID); got != "ps=0 volume=0 network=0" {
			t.Errorf("world %s left labelled resources after down: %s", w.ID, got)
		}
	}
	if st := load(t, h.reg); len(st.Worlds) != 0 || len(st.Leases) != 0 {
		t.Errorf("registry not empty after down: %+v", st)
	}
}

// TestIntegrationUpConvergesAfterKilledComposeUp cancels a real `up` while `docker compose up`
// is running (the compose client is killed, as when worldtree dies), then re-runs it: the
// world must come up ready with all containers running and the ports leased before.
func TestIntegrationUpConvergesAfterKilledComposeUp(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Join(t.TempDir(), "crash")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dir)
	id := ID(dir)
	t.Cleanup(func() { _, _ = NewDowner(h.reg, h.log).Down(context.Background(), dir) })

	errKilled := errors.New("killed by the test after compose created a container")
	ctx, cancel := context.WithCancelCause(context.Background())
	upDone := make(chan struct{})

	// mu orders the kill against the end of the real `docker compose up`: the scenario only
	// counts if the kill happened while compose was still running.
	var mu sync.Mutex
	composeReturned, killedWhileRunning := false, false
	u := NewUpper(h.reg, h.log)
	runCompose := u.Run
	u.Run = func(ctx context.Context, dir string, log io.Writer, args ...string) error {
		err := runCompose(ctx, dir, log, args...)
		mu.Lock()
		composeReturned = true
		mu.Unlock()
		return err
	}
	go func() {
		for i := 0; i < 3000; i++ { // up to 5 min (first run builds the image)
			select {
			case <-upDone:
				return // up returned on its own: no kill
			default:
			}
			out, _ := queryDocker(context.Background(), "ps", "-aq", "--filter", "label="+compose.LabelWorld+"="+id)
			if len(strings.Fields(string(out))) > 0 {
				mu.Lock()
				if !composeReturned {
					cancel(errKilled)
					killedWhileRunning = true
				}
				mu.Unlock()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	_, err := u.Up(ctx, dir)
	close(upDone)
	cancel(nil)
	mu.Lock()
	killed := killedWhileRunning
	mu.Unlock()
	if !killed {
		t.Fatalf("the kill did not land while docker compose up was running (up err: %v)", err)
	}
	// up reports the context's cause when compose dies under a cancelled context.
	if !errors.Is(err, errKilled) {
		t.Fatalf("up did not fail because of the container-triggered kill (err: %v)", err)
	}
	st := load(t, h.reg)
	if w := st.Worlds[id]; w == nil || w.Phase != registry.Creating {
		t.Fatalf("after the kill: world = %+v, want phase creating", w)
	}
	leased := st.LeasesOf(id)
	if len(leased) == 0 {
		t.Fatal("after the kill: no leases recorded, nothing for the re-run to keep")
	}

	res := h.up(dir)
	for k, p := range leased {
		if res.Leases[k] != p {
			t.Errorf("lease %s moved %d -> %d across the crash", k, p, res.Leases[k])
		}
	}
	waitGet(t, fmt.Sprintf("http://127.0.0.1:%d/notes", leasedPort(t, res, "app", 8080)))
	worlds, err := List(context.Background(), h.reg, queryDocker)
	if err != nil {
		t.Fatal(err)
	}
	if len(worlds) != 1 || worlds[0].Phase != registry.Ready || worlds[0].Running != 3 {
		t.Errorf("after re-run: %+v, want one ready world with 3 running containers", worlds)
	}
}

// TestIntegrationUpReleasesPortTakenByAnotherProcess: the world's containers are stopped, a
// non-worldtree process takes the app's leased port, and `up` must move the app to a new port
// instead of failing on every re-run.
func TestIntegrationUpReleasesPortTakenByAnotherProcess(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Join(t.TempDir(), "stolen")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dir)
	first := h.up(dir)
	oldPort := leasedPort(t, first, "app", 8080)

	// Stop the stack but keep the world (registry entry and leases), as after a reboot.
	if _, err := queryDocker(context.Background(), "compose", "-p", first.Project, "down"); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", oldPort))
	if err != nil {
		t.Fatalf("taking port %d: %v", oldPort, err)
	}
	defer ln.Close()

	second := h.up(dir)
	newPort := leasedPort(t, second, "app", 8080)
	if newPort == oldPort {
		t.Fatalf("app still on stolen port %d", oldPort)
	}
	if got := waitGet(t, fmt.Sprintf("http://127.0.0.1:%d/notes", newPort)); !strings.Contains(got, "notes") {
		t.Errorf("app on new port %d answered %q", newPort, got)
	}
	if !strings.Contains(h.log.String(), fmt.Sprintf("port %d", oldPort)) {
		t.Error("up did not report the re-leased port")
	}
}

// TestIntegrationDownRemovesContainerOwnedBindData covers down's permission fallback for real.
// A Postgres bind mount outside the project is remapped into .worldtree/binds/; the daemon
// creates that dir as root and Postgres chowns its data to its own uid with mode 0700, so on
// Linux a non-root `down` cannot delete it and must use the cleanup container.
func TestIntegrationDownRemovesContainerOwnedBindData(t *testing.T) {
	h := newHarness(t)
	dir, outside := t.TempDir(), t.TempDir()
	cfg := fmt.Sprintf(`services:
  db:
    image: postgres:17
    environment: { POSTGRES_PASSWORD: integration }
    volumes:
      - type: bind
        source: %q
        target: /var/lib/postgresql/data
    healthcheck: { test: ["CMD", "pg_isready", "-U", "postgres"], interval: 2s, retries: 60 }
`, filepath.ToSlash(outside))
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	res := h.up(dir)
	data := filepath.Join(dir, ".worldtree", "binds", "db")
	if _, err := os.Stat(data); err != nil {
		t.Fatalf("remapped bind dir missing after up: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("postgres wrote into the original bind source %s; it must stay untouched", outside)
	}

	h.down(dir)
	if _, err := os.Stat(filepath.Join(dir, ".worldtree")); !os.IsNotExist(err) {
		t.Errorf(".worldtree still exists after down: %v", err)
	}
	if got := h.labelled(res.ID); got != "ps=0 volume=0 network=0" {
		t.Errorf("labelled resources left: %s", got)
	}
	fallback := strings.Contains(h.log.String(), "holds files owned by a container user")
	if runtime.GOOS == "linux" && os.Getuid() != 0 && !fallback {
		t.Error("on Linux as non-root, down should have needed the cleanup container (fallback not exercised)")
	}
	t.Logf("cleanup-container fallback used: %v (GOOS=%s)", fallback, runtime.GOOS)
}

// buildWorldtree builds the worldtree binary for tests that need a real process to kill.
func buildWorldtree(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "worldtree")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, filepath.Join("..", "..", "cmd", "worldtree")).CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// worldtree runs the binary against the harness registry.
func (h *harness) worldtree(bin string, args ...string) string {
	h.t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "WORLDTREE_HOME="+h.reg.Dir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("worldtree %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// assertGone checks that nothing of world id is left, also a while later: a `docker compose up`
// that outlived the killed worldtree would go on creating containers.
func (h *harness) assertGone(id string) {
	h.t.Helper()
	const none = "ps=0 volume=0 network=0"
	for i := 0; i < 2; i++ {
		if got := h.labelled(id); got != none {
			h.t.Fatalf("labelled resources of %s after gc: %s, want %s", id, got, none)
		}
		if st := load(h.t, h.reg); len(st.Worlds) != 0 || len(st.Leases) != 0 {
			h.t.Fatalf("registry after gc: %+v, want empty (lease freed)", st)
		}
		if i == 0 {
			time.Sleep(15 * time.Second)
		}
	}
}

// TestIntegrationGCAfterKill9MidUp: the worldtree process is killed (SIGKILL / TerminateProcess)
// while `docker compose up` is creating the world; `gc --yes` must leave nothing behind.
func TestIntegrationGCAfterKill9MidUp(t *testing.T) {
	h := newHarness(t)
	bin := buildWorldtree(t)
	dir := filepath.Join(t.TempDir(), "killed")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dir)
	id := ID(dir)
	t.Cleanup(func() { _, _ = NewDowner(h.reg, h.log).Down(context.Background(), dir) })

	up := exec.Command(bin, "up", dir)
	up.Env = append(os.Environ(), "WORLDTREE_HOME="+h.reg.Dir())
	up.Stdout, up.Stderr = h.log, h.log
	if err := up.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- up.Wait() }()
	// Runs before the Down cleanup above (cleanups are LIFO): a failed test must not leave
	// `up` running, holding the world lock or creating resources.
	var waited bool
	t.Cleanup(func() {
		if !waited {
			_ = up.Process.Kill()
			<-exited
		}
	})
	created := false
	for i := 0; i < 3000 && !created; i++ { // up to 5 min (first run builds the image)
		select {
		case err := <-exited:
			waited = true
			t.Fatalf("up exited before the kill: %v", err)
		default:
		}
		out, _ := queryDocker(context.Background(), "ps", "-aq", "--filter", "label="+compose.LabelWorld+"="+id)
		created = len(strings.Fields(string(out))) > 0
		if !created {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !created {
		t.Fatal("no container of the world appeared")
	}
	if err := up.Process.Kill(); err != nil {
		t.Fatalf("kill -9: %v", err)
	}
	<-exited
	waited = true

	if w := load(t, h.reg).Worlds[id]; w == nil || w.Phase != registry.Creating {
		t.Fatalf("after kill -9: world = %+v, want phase creating", w)
	}
	dry := h.worldtree(bin, "gc")
	if !strings.Contains(dry, id) || !strings.Contains(dry, ReasonUpNeverReady) || !strings.Contains(dry, "Nothing removed") {
		t.Fatalf("gc dry run does not list the killed world:\n%s", dry)
	}
	if load(t, h.reg).Worlds[id] == nil {
		t.Fatal("gc dry run changed the registry")
	}
	out := h.worldtree(bin, "gc", "--yes")
	if !strings.Contains(out, "removed "+id) {
		t.Fatalf("gc --yes did not remove %s:\n%s", id, out)
	}
	h.assertGone(id)
}

// TestIntegrationGCAfterWorldDirDeleted: the worktree is deleted under a running world.
func TestIntegrationGCAfterWorldDirDeleted(t *testing.T) {
	h := newHarness(t)
	bin := buildWorldtree(t)
	dir := filepath.Join(t.TempDir(), "deleted")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dir)
	t.Cleanup(func() { _, _ = NewDowner(h.reg, h.log).Down(context.Background(), dir) })
	res, err := NewUpper(h.reg, h.log).Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("rm -rf world dir: %v", err)
	}
	out := h.worldtree(bin, "gc", "--yes")
	if !strings.Contains(out, ReasonDirGone) || !strings.Contains(out, "removed "+res.ID) {
		t.Fatalf("gc --yes did not remove the world of the deleted dir:\n%s", out)
	}
	h.assertGone(res.ID)
}

// doctorJSON runs `worldtree doctor --prove --json` against the harness registry and returns
// its report and whether it exited 0.
func (h *harness) doctorJSON(bin string) (*DoctorReport, bool) {
	h.t.Helper()
	cmd := exec.Command(bin, "doctor", "--prove", "--json")
	cmd.Env = append(os.Environ(), "WORLDTREE_HOME="+h.reg.Dir())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		h.t.Fatalf("doctor: %v", err)
	}
	var rep DoctorReport
	if jerr := json.Unmarshal(stdout.Bytes(), &rep); jerr != nil {
		h.t.Fatalf("doctor output is not JSON: %v\n%s\n%s", jerr, stdout.String(), stderr.String())
	}
	h.t.Logf("doctor (exit ok=%v):\n%s%s", err == nil, stdout.String(), stderr.String())
	return &rep, err == nil
}

// TestIntegrationDoctorProvesIsolation is the Day 10 acceptance test: `doctor --prove` passes
// on two worlds of the Spring sample (ports, volumes, Postgres and Redis sentinels), and fails,
// exiting 1, once a container of world B mounts world A's database volume.
func TestIntegrationDoctorProvesIsolation(t *testing.T) {
	h := newHarness(t)
	bin := buildWorldtree(t)
	root := t.TempDir()
	dirA, dirB := filepath.Join(root, "doctor-a"), filepath.Join(root, "doctor-b")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dirA)
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), dirB)
	a := h.up(dirA)
	b := h.up(dirB)

	rep, ok := h.doctorJSON(bin)
	if !ok || !rep.OK || !rep.Proved {
		t.Fatalf("doctor --prove failed on two isolated worlds: %+v", rep.Failed())
	}
	got := map[string]int{}
	for _, c := range rep.Checks {
		got[c.Check]++
	}
	if want := map[string]int{CheckPorts: 2, CheckVolumes: 1, CheckPostgres: 1, CheckRedis: 1}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("checks = %v, want %v", got, want)
	}

	// Deliberately share world A's database volume with world B. Removed before the worlds
	// (cleanups run last-in first-out), so their `down` can remove the volume.
	intruder := "worldtree-doctor-intruder-" + b.ID
	t.Cleanup(func() { _, _ = queryDocker(context.Background(), "rm", "-f", intruder) })
	if _, err := queryDocker(context.Background(), "run", "-d", "--name", intruder,
		"--label", compose.LabelWorld+"="+b.ID, "--label", compose.LabelHome+"="+h.reg.Owner(),
		"-v", a.Project+"_pgdata:/steal", CleanupImage, "sleep", "600"); err != nil {
		t.Fatal(err)
	}
	rep, ok = h.doctorJSON(bin)
	if ok || rep.OK {
		t.Fatal("doctor --prove passed with world A's database volume mounted by world B")
	}
	failed := rep.Failed()
	if len(failed) != 1 || failed[0].Check != CheckVolumes ||
		!strings.Contains(failed[0].Detail, "volume "+a.Project+"_pgdata") || !strings.Contains(failed[0].Detail, intruder) {
		t.Errorf("want only the volumes check to fail, naming the volume and %s: %+v", intruder, failed)
	}
}

// worktrunkBin finds the worktrunk binary: $WORLDTREE_WT, else git-wt, else wt (not on
// Windows, where wt is Windows Terminal).
func worktrunkBin() string {
	if p := os.Getenv("WORLDTREE_WT"); p != "" {
		return p
	}
	if p, err := exec.LookPath("git-wt"); err == nil {
		return p
	}
	if runtime.GOOS != "windows" {
		if p, err := exec.LookPath("wt"); err == nil {
			return p
		}
	}
	return ""
}

// TestIntegrationWorktrunkEndToEnd is the Day 11 acceptance test with the real worktrunk:
// after `worldtree init`, `wt switch -c` gives each new worktree a ready world (two of them,
// isolated per `doctor --prove`), and `wt remove` tears its world down. Skipped without worktrunk.
func TestIntegrationWorktrunkEndToEnd(t *testing.T) {
	wt := worktrunkBin()
	if wt == "" {
		t.Skip("worktrunk not found: set WORLDTREE_WT or put git-wt on PATH")
	}
	h := newHarness(t)
	bin := buildWorldtree(t)
	cfg := t.TempDir() // worktrunk's user/system config and approvals: never the user's
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "WORKTRUNK_") { // e.g. WORKTRUNK_CONFIG_PATH
			env = append(env, kv)
		}
	}
	env = append(env,
		"WORLDTREE_HOME="+h.reg.Dir(),
		"PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"), // hooks run `worldtree`
		"APPDATA="+cfg, "XDG_CONFIG_HOME="+cfg,
		"WORKTRUNK_CONFIG_PATH="+filepath.Join(cfg, "config.toml"),
		"WORKTRUNK_SYSTEM_CONFIG_PATH="+filepath.Join(cfg, "system.toml"),
		"WORKTRUNK_APPROVALS_PATH="+filepath.Join(cfg, "approvals.toml"))
	repo := filepath.Join(t.TempDir(), "notes")
	copyDir(t, filepath.Join("..", "..", "testdata", "compose", "spring-notes"), repo)
	run := func(dir, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", filepath.Base(name), args, err, out)
		}
		return string(out)
	}
	git := func(args ...string) string {
		return run(repo, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	}
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-q", "-m", "sample")
	run(repo, bin, "init")
	git("add", ".config/wt.toml")
	git("commit", "-q", "-m", "worldtree hooks")

	worktree := func(branch string) string { // "" if none; never fails, so cleanups can use it
		cmd := exec.Command("git", "worktree", "list", "--porcelain")
		cmd.Dir, cmd.Env = repo, env
		out, _ := cmd.Output()
		for _, block := range strings.Split(string(out), "\n\n") {
			if strings.Contains(block, "branch refs/heads/"+branch) {
				p, _, _ := strings.Cut(strings.TrimPrefix(block, "worktree "), "\n")
				return filepath.FromSlash(strings.TrimSpace(p))
			}
		}
		return ""
	}
	ids, dirs := map[string]string{}, map[string]string{}
	for _, branch := range []string{"feat-x", "feat-y"} {
		t.Cleanup(func() { // if `wt switch` (its pre-start hook), `wt remove` or a check fails
			dir := dirs[branch] // Down is idempotent and sweeps by world ID even once dir is gone
			if dir == "" {
				dir = worktree(branch)
			}
			if dir != "" {
				_, _ = NewDowner(h.reg, h.log).Down(context.Background(), dir)
			}
		})
		t.Logf("wt switch -c %s:\n%s", branch, run(repo, wt, "switch", "--create", branch, "--yes"))
		dir := worktree(branch)
		if dir == "" {
			t.Fatalf("no worktree for %s", branch)
		}
		dirs[branch] = dir
		w := load(t, h.reg).Worlds[ID(dir)]
		if w == nil || w.Phase != registry.Ready {
			t.Fatalf("after wt switch -c %s: world %+v, want ready (pre-start must block until up is done)", branch, w)
		}
		ids[branch] = w.ID
	}
	if rep, ok := h.doctorJSON(bin); !ok || !rep.OK || !rep.Proved {
		t.Fatalf("doctor --prove on the two worktrunk worlds: %+v", rep.Failed())
	}

	for _, branch := range []string{"feat-x", "feat-y"} {
		dir := worktree(branch)
		t.Logf("wt remove %s:\n%s", branch, run(repo, wt, "remove", branch, "--foreground", "--yes"))
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("worktree %s still exists after wt remove: %v", dir, err)
		}
		if w := load(t, h.reg).Worlds[ids[branch]]; w != nil {
			t.Errorf("world of %s still registered after wt remove: %+v", branch, w)
		}
		if got := h.labelled(ids[branch]); got != "ps=0 volume=0 network=0" {
			t.Errorf("world of %s left labelled resources: %s", branch, got)
		}
	}
}
