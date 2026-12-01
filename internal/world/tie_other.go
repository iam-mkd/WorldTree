//go:build !linux && !windows

package world

import "os/exec"

// startTied starts cmd. macOS has no way to have a child die with its parent: after kill -9
// of worldtree, `docker compose` keeps running until it is done; re-run `worldtree gc --yes`
// once it has exited.
func startTied(cmd *exec.Cmd) error { return cmd.Start() }
