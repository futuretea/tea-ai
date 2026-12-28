//go:build windows

package paths

import (
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

func isReparsePoint(info fs.FileInfo) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if attr, ok := info.Sys().(*windows.Win32FileAttributeData); ok {
		return attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	}
	return false
}

func hardenPrivateDir(_ string, _ fs.FileInfo) error {
	return nil
}

func hardenFilePerm(_ string, _ fs.FileMode) error {
	return nil
}

func atomicReplaceFile(tmpPath, destPath string) error {
	src, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return fmt.Errorf("encode temp path: %w", err)
	}
	dst, err := windows.UTF16PtrFromString(destPath)
	if err != nil {
		return fmt.Errorf("encode target path: %w", err)
	}
	flags := uint32(windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH)
	return windows.MoveFileEx(src, dst, flags)
}
