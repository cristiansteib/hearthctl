package runtime

import (
	"os/exec"
	"syscall"
)

// setParentDeathSignal makes the kernel kill a controller process when the
// daemon dies, so a crashed daemon never leaves orphans behind.
func setParentDeathSignal(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}
