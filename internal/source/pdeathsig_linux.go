//go:build linux

package source

import (
	"os/exec"
	"syscall"
)

// setPdeathsig makes the kernel terminate the ssh child when bosun dies by
// any means (SIGKILL, OOM kill, panic), so that no forward of a remote
// Docker socket is left running.
func setPdeathsig(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
