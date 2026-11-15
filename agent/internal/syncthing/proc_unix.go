//go:build !windows

package syncthing

import (
	"os/exec"
	"syscall"
)

// ownProcessTree runs cmd in a process group of its own, so that
// killProcessTree reaches the processes it starts.
func ownProcessTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree kills cmd and every process it started.
func killProcessTree(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
