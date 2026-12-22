package dockerops

import (
	"path/filepath"
	"testing"
)

const (
	testContainerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testImageIDHex  = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
)

// testEnv holds a compiled policy and the temp roots it allowlists.
type testEnv struct {
	policy    Policy
	buildRoot string
	hostRoot  string
}

func newTestEnv(t *testing.T) testEnv {
	t.Helper()
	buildRoot := t.TempDir()
	hostRoot := t.TempDir()
	p, err := CompilePolicy(PolicySpec{
		ContainerNames: []string{`cloudif-[A-Za-z0-9][A-Za-z0-9_.-]*`},
		ContainerIDs:   []string{testContainerID},
		ImageRepos:     []string{`cloudif/[a-z0-9][a-z0-9._-]*`, `cloudif-[a-z0-9][a-z0-9._-]*`},
		ImageIDs:       []string{"sha256:" + testImageIDHex},
		Networks:       []string{`cloudif[-_][A-Za-z0-9_.-]+`},
		BuildRoots:     []string{buildRoot},
		HostPathRoots:  []string{hostRoot},
	})
	if err != nil {
		t.Fatalf("compile test policy: %v", err)
	}
	return testEnv{policy: p, buildRoot: buildRoot, hostRoot: hostRoot}
}

func testPolicy(t *testing.T) Policy {
	t.Helper()
	return newTestEnv(t).policy
}

// resolvePath returns the same symlink-resolved path the validation uses.
func resolvePath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		t.Fatalf("resolve %s: %v", p, err)
	}
	return filepath.Clean(resolved)
}

func assertArgs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("argv length = %d, want %d\n got: %q\nwant: %q", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("argv[%d] = %q, want %q\n got: %q\nwant: %q", i, got[i], want[i], got, want)
		}
	}
}
