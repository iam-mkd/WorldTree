package world

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iam-mkd/WorldTree/internal/registry"
)

// TestGCFindsOrphansAndLeavesTheRest covers every row of the registry x Docker x filesystem join.
func TestGCFindsOrphansAndLeavesTheRest(t *testing.T) {
	reg, err := registry.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	live := t.TempDir()
	gone := filepath.Join(t.TempDir(), "deleted-worktree")
	otherHome := "0123456789abcdef " + t.TempDir()
	twin := "fedcba9876543210 " + reg.Dir() // same path, other registry (another WSL distro)
	once := time.Unix(100, 0)
	worlds := []registry.World{
		{ID: "ready001", Dir: live, Phase: registry.Ready, ReadyAt: once},
		{ID: "retry001", Dir: live, Phase: registry.Creating, ReadyAt: once}, // re-up failed: keep its data
		{ID: "busy0001", Dir: live, Phase: registry.Creating},                // an `up` is running
		{ID: "never001", Dir: live, Phase: registry.Creating},
		{ID: "remov001", Dir: live, Phase: registry.Removing},
		{ID: "gone0001", Dir: gone, Phase: registry.Ready, ReadyAt: once},
		{ID: "shared01", Dir: gone, Phase: registry.Ready, ReadyAt: once}, // same dir in another registry
	}
	err = reg.Update(func(s *registry.State) error {
		for _, w := range worlds {
			s.Put(w, once)
		}
		s.Leases = append(s.Leases, registry.Lease{Port: 20001, World: "stray001", Key: "db/0.0.0.0/5432/tcp"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := reg.LockWorld("busy0001", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	d, _, fq := newTestDowner(reg)
	fq.answers["ps -a"] = "ready001\t" + reg.Owner() + "\n" +
		"unreg001\t" + reg.Owner() + "\n" +
		"twinreg1\t" + twin + "\n" +
		"oldhome1\t" + "0000000000000001 " + filepath.Join(t.TempDir(), "removed-home") + "\n" +
		"otherhm1\t" + otherHome + "\n" +
		"nolabel1\t\n" +
		"../../evil\t" + reg.Owner() + "\n" +
		"shared01\t" + reg.Owner() + "\n" +
		"shared01\t" + otherHome + "\n" +
		"shared02\t" + reg.Owner() + "\n" +
		"shared02\t" + otherHome + "\n" +
		"stray001\t" + otherHome + "\n"
	fq.answers["volume ls"] = "unreg001\t" + reg.Owner() + "\n"
	// stray001's leases are only an orphan once nothing in Docker carries its id.
	if err := reg.Update(func(s *registry.State) error {
		s.Leases = append(s.Leases, registry.Lease{Port: 20002, World: "stray002", Key: "db/0.0.0.0/5432/tcp"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	scan, err := d.Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, o := range scan.Orphans {
		got[o.ID] = o.Reason
	}
	want := map[string]string{
		"never001": ReasonUpNeverReady,
		"remov001": ReasonDownCut,
		"gone0001": ReasonDirGone,
		"unreg001": ReasonUnregistered,
		"stray002": ReasonLeasesOnly,
	}
	if len(got) != len(want) {
		t.Errorf("orphans = %v, want %v", got, want)
	}
	for id, r := range want {
		if got[id] != r {
			t.Errorf("%s: reason %q, want %q", id, got[id], r)
		}
	}
	if all := strings.Join(scan.OtherHomes, ","); len(scan.OtherHomes) != 3 || !strings.Contains(all, otherHome) || !strings.Contains(all, twin) {
		t.Errorf("other homes = %v, want %s, %s and the missing one", scan.OtherHomes, otherHome, twin)
	}
	if strings.Join(scan.Unlabelled, ",") != "nolabel1" {
		t.Errorf("unlabelled = %v, want [nolabel1]", scan.Unlabelled)
	}
	if strings.Join(scan.Shared, ",") != "shared01,shared02" {
		t.Errorf("shared = %v, want [shared01 shared02]", scan.Shared)
	}
	if n := len(load(t, reg).Worlds); n != len(worlds) {
		t.Errorf("scan changed the registry: %d worlds, want %d", n, len(worlds))
	}
}

func TestGCCollectRemovesWorldOfDeletedDir(t *testing.T) {
	u, _ := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	up, err := u.Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	d, calls, _ := newTestDowner(u.Reg)
	scan, err := d.Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Orphans) != 1 || scan.Orphans[0].Reason != ReasonDirGone {
		t.Fatalf("orphans = %+v, want the world of the deleted dir", scan.Orphans)
	}
	if _, err := d.Collect(context.Background(), scan.Orphans[0]); err != nil {
		t.Fatal(err)
	}
	if st := load(t, u.Reg); len(st.Worlds) != 0 || len(st.Leases) != 0 {
		t.Errorf("registry after gc = %+v, want empty", st)
	}
	if len(*calls) != 1 || !strings.Contains((*calls)[0].args, "compose -p "+up.Project+" down -v") {
		t.Errorf("docker calls = %v, want compose down of %s", *calls, up.Project)
	}
}

func TestGCCollectSweepsUnregisteredByLabel(t *testing.T) {
	reg, err := registry.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, calls, fq := newTestDowner(reg)
	// c9 is another registry's container for the same id, created after Collect's ownership check.
	fq.answers["ps -a label=dev.worldtree.world=unreg001"] = "c1\t" + reg.Owner() + "\nc9\tfedcba9876543210 " + reg.Dir() + "\n"
	if _, err := d.Collect(context.Background(), Orphan{ID: "unreg001", Reason: ReasonUnregistered}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 {
		t.Errorf("compose was run for a world without a known project: %v", *calls)
	}
	joined := strings.Join(fq.calls, "\n")
	removed := ""
	for _, c := range fq.calls {
		if strings.HasPrefix(c, "rm -f ") {
			removed = c
		}
	}
	if removed != "rm -f c1" {
		t.Errorf("sweep of unreg001 must remove c1 and only c1:\n%s", joined)
	}
}

// TestGCCollectLeavesIdSharedWithAnotherRegistry: resources with the orphan's id that another
// registry made since the scan are not removed.
func TestGCCollectLeavesIdSharedWithAnotherRegistry(t *testing.T) {
	reg, err := registry.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, calls, fq := newTestDowner(reg)
	fq.answers["ps -a"] = "unreg001\t" + reg.Owner() + "\nunreg001\tfedcba9876543210 " + reg.Dir() + "\n"
	if _, err := d.Collect(context.Background(), Orphan{ID: "unreg001", Reason: ReasonUnregistered}); !errors.Is(err, ErrShared) {
		t.Errorf("err = %v, want ErrShared", err)
	}
	for _, c := range fq.calls {
		if strings.HasPrefix(c, "rm ") || strings.Contains(c, " rm ") {
			t.Errorf("removed something: %s", c)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("compose was run: %v", *calls)
	}
}

func TestGCCollectReleasesStrayLeasesWithoutDocker(t *testing.T) {
	reg, err := registry.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Update(func(s *registry.State) error {
		s.Leases = append(s.Leases, registry.Lease{Port: 20002, World: "stray002", Key: "k"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d, calls, fq := newTestDowner(reg)
	if _, err := d.Collect(context.Background(), Orphan{ID: "stray002", Reason: ReasonLeasesOnly}); err != nil {
		t.Fatal(err)
	}
	if n := len(load(t, reg).Leases); n != 0 {
		t.Errorf("%d leases left", n)
	}
	for _, c := range fq.calls {
		if !strings.Contains(c, " ls ") && !strings.HasPrefix(c, "ps -a ") {
			t.Errorf("docker call beyond the listing: %s", c)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("compose was run: %v", *calls)
	}
}

// TestGCCollectRechecksUnderTheLock: what changed between the scan and the removal wins.
func TestGCCollectRechecksUnderTheLock(t *testing.T) {
	u, fd := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	fd.fail = errors.New("compose failed")
	if _, err := u.Up(context.Background(), dir); err == nil {
		t.Fatal("want failed up")
	}
	d, calls, _ := newTestDowner(u.Reg)
	scan, err := d.Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Orphans) != 1 || scan.Orphans[0].Reason != ReasonUpNeverReady {
		t.Fatalf("orphans = %+v, want the never-ready world", scan.Orphans)
	}
	o := scan.Orphans[0]

	unlock, err := u.Reg.LockWorld(o.ID, time.Second) // an `up` started meanwhile
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Collect(context.Background(), o); !errors.Is(err, ErrBusy) {
		t.Errorf("busy world: err = %v, want ErrBusy", err)
	}
	unlock()

	fd.fail = nil
	if _, err := u.Up(context.Background(), dir); err != nil { // ... and finished
		t.Fatal(err)
	}
	if _, err := d.Collect(context.Background(), o); !errors.Is(err, ErrNotOrphan) {
		t.Errorf("ready world: err = %v, want ErrNotOrphan", err)
	}
	if len(*calls) != 0 || load(t, u.Reg).Worlds[o.ID] == nil {
		t.Errorf("gc touched a live world: calls = %v", *calls)
	}
}

// TestGCKeepsLegacyReadyWorldWhoseReUpFailed: a world made ready before ReadyAt existed has
// none in its record; it must still not be taken for a crashed first `up`.
func TestGCKeepsLegacyReadyWorldWhoseReUpFailed(t *testing.T) {
	u, fd := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	if _, err := u.Up(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	legacy := `{"version":1,"worlds":{"` + ID(dir) + `":{"id":"` + ID(dir) + `","dir":` + strconv.Quote(dir) +
		`,"project":"p","phase":"ready","created_at":"2026-11-30T00:00:00Z","updated_at":"2026-11-30T00:00:00Z"}},"leases":[]}`
	if err := os.WriteFile(u.Reg.Path(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	fd.fail = errors.New("compose failed")
	if _, err := u.Up(context.Background(), dir); err == nil {
		t.Fatal("want failed re-up")
	}
	d, _, _ := newTestDowner(u.Reg)
	scan, err := d.Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Orphans) != 0 {
		t.Errorf("orphans = %+v, want none", scan.Orphans)
	}
}

// TestGCKeepsWorldWhoseReUpFailed: a world that was ready once is not garbage when a later
// `up` fails (phase creating): it may hold the agent's data.
func TestGCKeepsWorldWhoseReUpFailed(t *testing.T) {
	u, fd := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	if _, err := u.Up(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	fd.fail = errors.New("compose failed")
	if _, err := u.Up(context.Background(), dir); err == nil {
		t.Fatal("want failed re-up")
	}
	w := load(t, u.Reg).Worlds[ID(dir)]
	if w.Phase != registry.Creating || w.ReadyAt.IsZero() {
		t.Fatalf("after failed re-up: %+v, want creating with ReadyAt kept", w)
	}
	d, _, _ := newTestDowner(u.Reg)
	scan, err := d.Orphans(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Orphans) != 0 {
		t.Errorf("orphans = %+v, want none", scan.Orphans)
	}
}

// TestGCCollectSweepOfRegisteredWorldKeepsOtherRegistries: the sweep of a registered orphan
// removes its own and unlabelled (pre-label) resources, never one labelled with another home.
func TestGCCollectSweepOfRegisteredWorldKeepsOtherRegistries(t *testing.T) {
	u, _ := newTestUpper(t, colliding)
	dir := projectDir(t, "docker-compose.yml")
	up, err := u.Up(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	d, _, fq := newTestDowner(u.Reg)
	// Listed by the sweep only, i.e. c9 appeared after Collect's ownership check.
	fq.answers["ps -a label=dev.worldtree.world="+up.ID] = "c1\t" + u.Reg.Owner() + "\nc2\t\nc9\tfedcba9876543210 " + u.Reg.Dir() + "\n"
	if _, err := d.Collect(context.Background(), Orphan{ID: up.ID, Reason: ReasonDirGone}); err != nil {
		t.Fatal(err)
	}
	var removed []string
	for _, c := range fq.calls {
		if strings.HasPrefix(c, "rm -f ") {
			removed = append(removed, c)
		}
	}
	if strings.Join(removed, ";") != "rm -f c1 c2" {
		t.Errorf("removed %v, want [rm -f c1 c2]", removed)
	}
}
