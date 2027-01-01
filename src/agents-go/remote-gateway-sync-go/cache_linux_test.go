//go:build linux

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWriteCacheLinuxPerms(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "leases.json")
	group := ""
	if os.Geteuid() == 0 {
		group = "cloudif-authz"
	}
	if err := WriteCache(cache, []byte("x\n"), group); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(cache)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o640 {
		t.Fatalf("mode = %o, want 640", perm)
	}
	if group != "" {
		sys := st.Sys().(*syscall.Stat_t)
		g, err := lookupGroupIDForTest(group)
		if err != nil {
			t.Fatal(err)
		}
		if int(sys.Gid) != g {
			t.Fatalf("gid = %d, want %d", sys.Gid, g)
		}
		if sys.Uid != 0 {
			t.Fatalf("uid = %d, want 0", sys.Uid)
		}
	}
}
