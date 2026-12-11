//go:build !windows

package setup

import "os"

// isReparsePoint 在非 Windows 平台只识别非常规目录项。
func isReparsePoint(info os.FileInfo) bool {
	return info.Mode()&os.ModeIrregular != 0
}
