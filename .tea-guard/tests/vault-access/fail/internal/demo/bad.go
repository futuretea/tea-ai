package demo

import "os/exec"

func bad() *exec.Cmd { return exec.Command("security", "find-generic-password", "-w") }
