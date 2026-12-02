package world

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/envfile"
	"github.com/iam-mkd/WorldTree/internal/ports"
	"github.com/iam-mkd/WorldTree/internal/registry"
)

// OverridePath is where `up` writes the world's compose override, relative to the world dir.
const OverridePath = ".worldtree/compose.override.yml"

// EnvPath is where `up` writes the world's environment (envfile.Render), relative to the
// world dir. It holds the database password, so it is written with mode 0600.
const EnvPath = ".worldtree/env"

// Analysis is a compose project analysed for one world.
type Analysis struct {
	Dir     string   // absolute world dir
	Files   []string // compose files, resolved once; analysis and `up` both use exactly these
	ID      string
	Project string
	Plan    *compose.Plan
	Config  *compose.Config // the normalised compose model (holds resolved secrets: memory only)
}

// Loader runs `docker compose config` for dir with exactly files (compose.LoadConfig).
type Loader func(ctx context.Context, dir string, files []string) ([]byte, error)

// Analyse resolves the compose files of absDir once, then loads and analyses them. home is
// the registry the world belongs to (registry.Owner; compose.Options.Home). load needs the compose CLI
// but creates nothing in Docker.
func Analyse(ctx context.Context, absDir, home string, load Loader) (*Analysis, error) {
	files, err := compose.DefaultFiles(absDir)
	if err != nil {
		return nil, err
	}
	raw, err := load(ctx, absDir, files)
	if err != nil {
		return nil, err
	}
	cfg, err := compose.ParseConfig(raw)
	if err != nil {
		return nil, err
	}
	id := ID(absDir)
	project := ProjectName(filepath.Base(absDir), id)
	plan, err := compose.NewPlan(cfg, compose.Options{
		WorldID: id, Home: home, Project: project, ProjectDir: absDir, IsFile: isFile,
	})
	if err != nil {
		return nil, err
	}
	return &Analysis{Dir: absDir, Files: files, ID: id, Project: project, Plan: plan, Config: cfg}, nil
}

// Upper brings worlds up. Load and Run are the only ways it reaches Docker,
// so tests can replace them.
type Upper struct {
	Reg   *registry.Registry
	Alloc ports.Allocator
	Load  Loader
	// Run runs `docker <args>` in dir, streaming output to log.
	Run func(ctx context.Context, dir string, log io.Writer, args ...string) error
	// Query runs `docker <args>` and returns stdout.
	Query func(ctx context.Context, args ...string) ([]byte, error)
	Log   io.Writer
	Now   func() time.Time
	// LockTimeout bounds the wait for another `up`/`down` of the same world.
	LockTimeout time.Duration

	// crashAfter, if set, is called after each step of Up; a non-nil error stops Up there,
	// as if the process died. Tests use it to prove that a re-run converges from every step.
	crashAfter func(step string) error
}

// Steps of Up after which a crash is simulated in tests.
const (
	stepRegistered = "registered" // world recorded as creating, ports leased
	stepFiles      = "files"      // override and env written
	stepStarted    = "started"    // compose up done, world not yet marked ready
)

// NewUpper returns an Upper wired to the real registry, allocator and docker CLI.
func NewUpper(reg *registry.Registry, log io.Writer) *Upper {
	return &Upper{Reg: reg, Alloc: ports.Default(), Load: compose.LoadConfig, Run: runDocker, Query: queryDocker, Log: log,
		Now: time.Now, LockTimeout: 15 * time.Minute} // a first `up` can spend minutes building images
}

func (u *Upper) step(name string) error {
	if u.crashAfter == nil {
		return nil
	}
	return u.crashAfter(name)
}

// ownStates are container states whose configured port bindings count as the world's own.
// "created" covers a container the daemon is still starting after `up` was killed mid-way:
// its port can already be bound while `docker ps` does not list it as running yet.
var ownStates = map[string]bool{"running": true, "restarting": true, "paused": true, "created": true}

// ownPorts returns the host ports the world's live containers are configured to publish
// (HostConfig.PortBindings), whatever `docker ps` shows at that moment. Exited containers do
// not count, so a port taken by someone else while the stack was stopped is still re-leased.
func (u *Upper) ownPorts(ctx context.Context, id string) (map[int]bool, error) {
	out, err := u.Query(ctx, "ps", "-aq", "--filter", "label="+compose.LabelWorld+"="+id)
	if err != nil {
		return nil, fmt.Errorf("listing containers of world %s: %w", id, err)
	}
	ids := strings.Fields(string(out))
	own := map[int]bool{}
	if len(ids) == 0 {
		return own, nil
	}
	format := `{{.State.Status}}{{range $p, $b := .HostConfig.PortBindings}}{{range $b}} {{.HostPort}}{{end}}{{end}}`
	out, err = u.Query(ctx, append([]string{"inspect", "--format", format}, ids...)...)
	if err != nil {
		return nil, fmt.Errorf("inspecting containers of world %s: %w", id, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || !ownStates[f[0]] {
			continue
		}
		for _, hp := range f[1:] {
			if p, err := strconv.Atoi(hp); err == nil {
				own[p] = true
			}
		}
	}
	return own, nil
}

// refuseForeign fails if Docker holds resources of world id made by another registry
// (dev.worldtree.home of another owner). Unlabelled ones predate the label and are accepted.
func (u *Upper) refuseForeign(ctx context.Context, id string) error {
	format := `{{.Label "` + compose.LabelHome + `"}}`
	filter := "label=" + compose.LabelWorld + "=" + id
	for _, list := range [][]string{
		{"ps", "-a", "--filter", filter, "--format", format},
		{"volume", "ls", "--filter", filter, "--format", format},
		{"network", "ls", "--filter", filter, "--format", format},
	} {
		out, err := u.Query(ctx, list...)
		if err != nil {
			return fmt.Errorf("checking for another registry's world %s: %w", id, err)
		}
		for _, h := range strings.Split(string(out), "\n") {
			if h = strings.TrimSpace(h); h != "" && h != u.Reg.Owner() {
				return fmt.Errorf("this dir's world %s belongs to another worldtree registry (%s); use that "+
					"WORLDTREE_HOME, or remove it there with `worldtree down` first", id, registry.OwnerDir(h))
			}
		}
	}
	return nil
}

// UpResult describes a world after a successful `up`.
type UpResult struct {
	*Analysis
	Leases map[string]int // PortRequest.Key -> host port
}

// Up creates the world for absDir, or reconciles it if it exists. Every step is
// idempotent, so re-running after a failure or crash continues from what exists:
//
//  1. analyse the compose project; refuse it if it cannot be isolated (nothing is recorded)
//  2. register the world as `creating` and lease its ports, in one locked registry update,
//     before anything is created in Docker
//  3. write <dir>/.worldtree/compose.override.yml
//  4. docker compose -p <project> -f <project files...> -f <override> up -d --wait
//  5. mark the world `ready`
//
// If step 4 fails the world stays `creating` with its leases; re-run `up` or `gc` it.
//
// The whole sequence holds the per-world lock, so two `up`s of one dir cannot interleave
// (one could otherwise release a lease the other's containers are about to publish).
func (u *Upper) Up(ctx context.Context, absDir string) (*UpResult, error) {
	unlock, err := u.Reg.LockWorld(ID(absDir), u.LockTimeout)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ensureNoCleanup(ctx, u.Query, ID(absDir)); err != nil {
		return nil, err
	}
	// One dir, one registry: two registries on one daemon would share the compose project, and
	// one's `down` or `gc` could remove the other's resources.
	if err := u.refuseForeign(ctx, ID(absDir)); err != nil {
		return nil, err
	}

	a, err := Analyse(ctx, absDir, u.Reg.Owner(), u.Load)
	if err != nil {
		return nil, err
	}
	var errs int
	for _, f := range a.Plan.Findings {
		if f.Severity == compose.Error {
			errs++
			fmt.Fprintf(u.Log, "  %s\n", f.Explain())
		}
	}
	if errs > 0 {
		return nil, fmt.Errorf("%s cannot be isolated as is: %d problem(s) above, each with a fix; nothing was created (README: \"What worldtree refuses\")", absDir, errs)
	}
	for _, f := range a.Plan.Findings { // shared, not isolated: started anyway, but said every time
		if f.Severity == compose.Warn {
			fmt.Fprintf(u.Log, "  %s\n", f.Explain())
		}
	}

	keys := make([]string, len(a.Plan.Ports))
	for i, r := range a.Plan.Ports {
		keys[i] = r.Key
	}
	own, err := u.ownPorts(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	free := u.Alloc.Probe // the allocator's own notion of "free", so both always agree
	if free == nil {
		free = ports.Free
	}
	var leases map[string]int
	err = u.Reg.Update(func(s *registry.State) error {
		s.Put(registry.World{ID: a.ID, Dir: absDir, Project: a.Project, Phase: registry.Creating}, u.Now())
		// A leased port that is busy but not published by this world's own containers was
		// taken by someone else since it was leased; keeping it would make every re-run
		// fail on it, so release it and lease a new one.
		var stale []string
		for key, port := range s.LeasesOf(a.ID) {
			if !own[port] && !free(port) {
				fmt.Fprintf(u.Log, "port %d (%s) is in use by another process; leasing a new one\n", port, key)
				stale = append(stale, key)
			}
		}
		s.Release(a.ID, stale)
		var err error
		leases, err = s.Lease(a.ID, keys, u.Alloc)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := u.step(stepRegistered); err != nil {
		return nil, err
	}

	override, err := a.Plan.Render(leases)
	if err != nil {
		return nil, err
	}
	ovPath := filepath.Join(absDir, filepath.FromSlash(OverridePath))
	if err := writeIfChanged(ovPath, override, 0o644); err != nil {
		return nil, err
	}
	// Self-ignoring dir: the world's files never show up in the user's `git status`.
	if err := writeIfChanged(filepath.Join(filepath.Dir(ovPath), ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return nil, err
	}
	env := envfile.Render(envfile.Build(envfile.World{
		ID: a.ID, Project: a.Project, Config: a.Config, Ports: a.Plan.Ports, Leases: leases,
	}))
	if err := writeIfChanged(filepath.Join(absDir, filepath.FromSlash(EnvPath)), env, 0o600); err != nil {
		return nil, err
	}
	if err := u.step(stepFiles); err != nil {
		return nil, err
	}

	args := []string{"compose", "-p", a.Project, "--project-directory", absDir}
	for _, f := range a.Files {
		args = append(args, "-f", f)
	}
	args = append(args, "-f", ovPath, "up", "-d", "--wait")
	if err := u.Run(ctx, absDir, u.Log, args...); err != nil {
		if cause := context.Cause(ctx); cause != nil { // compose was killed because up was cancelled
			err = errors.Join(err, cause)
		}
		return nil, fmt.Errorf("docker compose up failed; world %s left in phase %q (re-run `worldtree up` or `worldtree gc`): %w", a.ID, registry.Creating, err)
	}
	if err := u.step(stepStarted); err != nil {
		return nil, err
	}

	err = u.Reg.Update(func(s *registry.State) error {
		w, ok := s.Worlds[a.ID]
		if !ok {
			return fmt.Errorf("world %s vanished from the registry during up (concurrent down?)", a.ID)
		}
		cp := *w
		cp.Phase = registry.Ready
		cp.ReadyAt = u.Now()
		s.Put(cp, u.Now())
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &UpResult{Analysis: a, Leases: leases}, nil
}

func writeIfChanged(path string, data []byte, mode os.FileMode) error {
	if st, err := os.Stat(path); err == nil && st.Mode().Perm() == mode {
		if old, err := os.ReadFile(path); err == nil && string(old) == string(data) {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil { // CreateTemp makes 0600
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func runDocker(ctx context.Context, dir string, log io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = log, log
	if err := startTied(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}
