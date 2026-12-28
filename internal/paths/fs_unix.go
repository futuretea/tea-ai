//go:build unix

package paths

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func isReparsePoint(info fs.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0
}

func hardenPrivateDir(dir string, info fs.FileInfo) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		euid := os.Geteuid()
		if euid != 0 && int(stat.Uid) != euid {
			return fmt.Errorf("private directory %s is owned by uid %d, expected %d", dir, stat.Uid, euid)
		}
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod private dir %s: %w", dir, err)
		}
	}
	return nil
}

func hardenFilePerm(path string, perm fs.FileMode) error {
	if perm == 0 {
		perm = 0o600
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

func atomicReplaceFile(tmpPath, destPath string) error {
	return os.Rename(tmpPath, destPath)
}
