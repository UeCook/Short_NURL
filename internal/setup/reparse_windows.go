//go:build windows

package setup

import (
	"os"
	"syscall"
)

// isReparsePoint 判断目录项是否为 Windows 重解析点（目录联接等）。
func isReparsePoint(info os.FileInfo) bool {
	if info.Mode()&os.ModeIrregular != 0 {
		return true
	}
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && attrs.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
