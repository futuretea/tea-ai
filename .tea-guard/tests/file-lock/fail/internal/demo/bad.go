package sample

import "golang.org/x/sys/unix"

func bad(fd int) error { return unix.Flock(fd, unix.LOCK_EX) }
