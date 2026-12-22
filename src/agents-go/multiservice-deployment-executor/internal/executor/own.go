package executor

import "os"

// fileOwnership returns numeric ownership for tar headers.
//
// The reference implementation shells out to `tar --numeric-owner`, which
// preserves uid/gid. A portable Go build cannot read uid/gid on every platform,
// so archives are written with uid/gid 0 and restored by the root helper
// container. This is documented in CONTRACT.md (difference D3); modes, names
// and links are preserved exactly.
func fileOwnership(_ os.FileInfo) (int, int, string, string) {
	return 0, 0, "", ""
}
