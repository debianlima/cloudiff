//go:build !linux

package collector

import (
	"hash/fnv"
	"os"
)

// inodeOf provides a stable per-path identifier on non-Linux hosts (unit tests
// run on Windows). Rotation detection by inode is Linux-only; production runs
// on Debian 13 where inode_linux.go is used.
func inodeOf(path string, _ os.FileInfo) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	return int64(h.Sum64() & 0x7fffffffffffffff)
}
