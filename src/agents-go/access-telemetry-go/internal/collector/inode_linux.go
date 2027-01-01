//go:build linux

package collector

import (
	"os"
	"syscall"
)

// inodeOf returns st_ino, matching pathlib.Path.stat().st_ino on Linux.
func inodeOf(_ string, fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(st.Ino)
	}
	return 0
}
