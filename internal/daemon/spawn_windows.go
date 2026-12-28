//go:build windows

package daemon

import (
	"os/exec"

	"golang.org/x/sys/windows"
)

func configureDetachedSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &windows.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
}
