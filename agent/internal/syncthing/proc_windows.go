//go:build windows

package syncthing

import (
	"os/exec"
	"strconv"
)

// ownProcessTree is a no-op on Windows: taskkill /T follows the tree.
func ownProcessTree(*exec.Cmd) {}

// killProcessTree kills cmd and every process it started. On Windows
// Syncthing does its work in a child process, which killing the parent alone
// would leave running.
func killProcessTree(cmd *exec.Cmd) {
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}
