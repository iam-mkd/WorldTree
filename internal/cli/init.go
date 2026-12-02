package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/iam-mkd/WorldTree/internal/worktrunk"
	"github.com/spf13/cobra"
)

func newInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init [dir]",
		Short: "Add worktrunk hooks so every worktree gets its own world",
		Long: `init adds two hooks to the worktrunk project config (.config/wt.toml) of the git
repository containing dir (default: current directory):

  pre-start  = "worldtree up"     # blocking: 'wt switch -c' returns once the world is ready
  pre-remove = "worldtree down"   # blocking: the world is removed before its worktree

Other settings in the file are kept. Running init again changes nothing. If the file already
defines pre-start or pre-remove with other commands, init changes nothing and shows how to add
worldtree to them yourself.

Commit .config/wt.toml so every clone gets the hooks. worktrunk asks once before running a
project's hooks; approve them, or run 'wt config approvals add'.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			root, err := gitRoot(dir)
			if err != nil {
				return err
			}
			path := filepath.Join(root, filepath.FromSlash(worktrunk.ConfigPath))
			for _, p := range []string{filepath.Dir(path), path} { // a link could point outside the repo
				if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
					return fmt.Errorf("%s is a symbolic link; edit the worktrunk config yourself", p)
				}
			}
			old, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			out, added, err := worktrunk.AddHooks(string(old))
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if len(added) == 0 {
				fmt.Fprintf(w, "%s already has the worldtree hooks; nothing changed\n", path)
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := replaceFile(path, old, []byte(out)); err != nil {
				return err
			}
			fmt.Fprintf(w, "added %s to %s\n", strings.Join(added, " and "), path)
			fmt.Fprintln(w, "next: commit it; 'wt switch -c <branch>' then brings up the new worktree's world")
			fmt.Fprintln(w, "(worktrunk asks once before running project hooks; or run 'wt config approvals add')")
			return nil
		},
	}
}

// replaceFile atomically replaces path (holding old, nil if absent) with data: written to a
// temporary file beside it, then renamed over it unless path changed since it was read. An
// existing file keeps its permissions; a new one is 0644, like any committed project file.
func replaceFile(path string, old, data []byte) error {
	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".wt.toml.*") // 0600 until written
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op once renamed
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), mode); err != nil {
		return err
	}
	now, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !bytes.Equal(now, old) || (now == nil) != (old == nil) {
		return fmt.Errorf("%s changed while init was running; run it again", path)
	}
	return os.Rename(f.Name(), path)
}

// gitRoot returns the top-level directory of the git repository containing dir.
func gitRoot(dir string) (string, error) {
	var out, errb bytes.Buffer
	c := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("%s is not in a git repository (worktrunk works on git worktrees): %s", dir, strings.TrimSpace(errb.String()))
	}
	return filepath.FromSlash(strings.TrimSpace(out.String())), nil
}
