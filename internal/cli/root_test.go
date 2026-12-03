package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	cmd := NewRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	want := "worldtree dev (none) " + runtime.GOOS + "/" + runtime.GOARCH
	if got := strings.TrimSpace(out.String()); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestBuildVersionKeepsLdflagsValues(t *testing.T) {
	if v, c := buildVersion("1.2.3", "abc1234"); v != "1.2.3" || c != "abc1234" {
		t.Fatalf("got %s (%s), want 1.2.3 (abc1234)", v, c)
	}
}

func TestVersionRejectsArgs(t *testing.T) {
	cmd := NewRootCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"version", "extra"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected error for extra argument")
	}
}

func TestInitWritesHooksOnceAndRefusesOutsideGit(t *testing.T) {
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Skipf("git not available: %v %s", err, out)
	}
	sub := filepath.Join(repo, "svc")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string) (string, error) {
		cmd := NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"init", dir})
		err := cmd.Execute()
		return out.String(), err
	}
	if out, err := run(sub); err != nil || !strings.Contains(out, "added pre-start and pre-remove") {
		t.Fatalf("first init: %v\n%s", err, out)
	}
	cfg, err := os.ReadFile(filepath.Join(repo, ".config", "wt.toml")) // at the repo root, not in svc/
	if err != nil || !strings.Contains(string(cfg), `pre-start = "worldtree up"`) {
		t.Fatalf("config: %v\n%s", err, cfg)
	}
	if out, err := run(repo); err != nil || !strings.Contains(out, "nothing changed") {
		t.Errorf("second init: %v\n%s", err, out)
	}
	if _, err := run(t.TempDir()); err == nil || !strings.Contains(err.Error(), "not in a git repository") {
		t.Errorf("init outside git: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(repo, ".config")); len(ents) != 1 {
		t.Errorf("temporary files left beside wt.toml: %v", ents)
	}

	// An owner-only config stays owner-only when init rewrites it.
	if runtime.GOOS != "windows" {
		private := filepath.Join(repo, ".config", "wt.toml")
		if err := os.WriteFile(private, []byte("post-start = \"x\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(private, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := run(repo); err != nil {
			t.Fatalf("init on a private config: %v\n%s", err, out)
		}
		if fi, err := os.Stat(private); err != nil {
			t.Error(err)
		} else if fi.Mode().Perm() != 0o600 {
			t.Errorf("private config mode after init: %v", fi.Mode())
		}
	}

	// A linked .config could send the write outside the repository: refused, target untouched.
	other := t.TempDir()
	linked := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", linked).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := os.Symlink(other, filepath.Join(linked, ".config")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if _, err := run(linked); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("init through a linked .config: %v", err)
	}
	if ents, _ := os.ReadDir(other); len(ents) != 0 {
		t.Errorf("init wrote through the link: %v", ents)
	}
}
