package world

import (
	"os/exec"
	"syscall"
)

// startTied starts cmd so that it is killed when worldtree dies, even by kill -9: the kernel
// sends SIGKILL to the child when its parent exits. The docker CLI's plugin socket then closes,
// which stops `docker compose` too.
func startTied(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd.Start()
}
