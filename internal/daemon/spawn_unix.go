//go:build unix

package daemon

import (
	"os/exec"
	"syscall"
)

func configureDetachedSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}
