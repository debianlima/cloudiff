package dockerops

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy()

	allowedContainers := []string{
		"cloudif-demo-web",
		"cloudif-p1-d2-web",
		"cloudif-p1-w1-preview-web",
		"cloudif-p1-base-editor",
		"cloudif-demo-web-1",
	}
	for _, ref := range allowedContainers {
		if err := p.checkContainerRef(ref); err != nil {
			t.Errorf("container %q rejected: %v", ref, err)
		}
	}
	rejectedContainers := []string{
		"komodo",
		"mongo",
		"cloudif",
		"cloudif-",
		"CloudIF-demo",
		"cloudif demo",
		"cloudif/demo",
		"-cloudif-demo",
		"other-p1-d2-web",
	}
	for _, ref := range rejectedContainers {
		if err := p.checkContainerRef(ref); !errors.Is(err, ErrNotAllowed) && !errors.Is(err, ErrInvalid) {
			t.Errorf("container %q error = %v, want ErrNotAllowed/ErrInvalid", ref, err)
		}
	}
	// The default policy allowlists no IDs.
	if err := p.checkContainerRef(strings.Repeat("a", 64)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("default policy must reject container IDs, got %v", err)
	}
	if err := p.checkContainerRef("0123456789ab"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("default policy must reject container ID prefixes, got %v", err)
	}

	allowedImages := []string{
		"cloudif/demo-web:runtime",
		"cloudif/preview-p1-w1:runtime",
		"cloudif-demo-web",
		"cloudif-demo-web:latest",
		"cloudif-demo-web@sha256:" + strings.Repeat("a", 64),
		"cloudif/base:php-8.2",
	}
	for _, ref := range allowedImages {
		if _, err := p.checkImageRef(ref, true); err != nil {
			t.Errorf("image %q rejected: %v", ref, err)
		}
	}
	rejectedImages := []string{
		"ubuntu:22.04",
		"komodo/core:1",
		"node:22",
		"php:8.2-apache",
		"cloudif/../evil:1",
		"cloudif/demo:bad tag",
		"cloudif/demo:",
		"cloudif/demo@md5:abc",
		"-cloudif/demo:1",
		"sha256:" + strings.Repeat("b", 64),
	}
	for _, ref := range rejectedImages {
		if _, err := p.checkImageRef(ref, true); !errors.Is(err, ErrNotAllowed) && !errors.Is(err, ErrInvalid) {
			t.Errorf("image %q error = %v, want ErrNotAllowed/ErrInvalid", ref, err)
		}
	}

	allowedNetworks := []string{"cloudif-publications", "cloudif_p1_d2_default", "cloudif-net"}
	for _, n := range allowedNetworks {
		if err := p.checkNetwork(n); err != nil {
			t.Errorf("network %q rejected: %v", n, err)
		}
	}
	for _, n := range []string{"bridge", "host", "none", "komodo", "cloudif", "cloudif net"} {
		if err := p.checkNetwork(n); !errors.Is(err, ErrNotAllowed) && !errors.Is(err, ErrInvalid) {
			t.Errorf("network %q error = %v, want ErrNotAllowed/ErrInvalid", n, err)
		}
	}
}

func TestZeroPolicyDeniesEverything(t *testing.T) {
	var p Policy
	if err := p.checkContainerRef("cloudif-demo-web"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy container = %v", err)
	}
	if err := p.checkContainerName("name", "cloudif-demo-web"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy name = %v", err)
	}
	if _, err := p.checkImageRef("cloudif/demo:1", true); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy image = %v", err)
	}
	if _, err := p.checkImageTarget("cloudif/demo:1"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy target = %v", err)
	}
	if err := p.checkNetwork("cloudif-publications"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy network = %v", err)
	}
	root := t.TempDir()
	file := filepath.Join(root, "runtime.env")
	if err := os.WriteFile(file, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.checkHostPath("env_file", p.hostPathRoots, file); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy host path = %v", err)
	}
	// A zero policy must also refuse to build argv.
	if _, err := runArgs(p, RunSpec{Name: "cloudif-demo-web", Image: "cloudif/demo:1"}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy runArgs = %v", err)
	}
	if _, err := buildArgs(p, BuildSpec{Tag: "cloudif/demo:1", ContextDir: root}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("zero policy buildArgs = %v", err)
	}
}

func TestCompilePolicyRejectsBadSpecs(t *testing.T) {
	cases := []struct {
		name string
		spec PolicySpec
	}{
		{"invalid container pattern", PolicySpec{ContainerNames: []string{"["}}},
		{"empty container pattern", PolicySpec{ContainerNames: []string{""}}},
		{"pattern matching empty", PolicySpec{ContainerNames: []string{".*"}}},
		{"pattern matching empty alt", PolicySpec{ImageRepos: []string{"a*"}}},
		{"pattern with leading space", PolicySpec{Networks: []string{" cloudif-.*"}}},
		{"invalid network pattern", PolicySpec{Networks: []string{"("}}},
		{"short container id", PolicySpec{ContainerIDs: []string{"abc123"}}},
		{"uppercase container id", PolicySpec{ContainerIDs: []string{strings.Repeat("A", 64)}}},
		{"non-hex container id", PolicySpec{ContainerIDs: []string{strings.Repeat("z", 64)}}},
		{"bad image id", PolicySpec{ImageIDs: []string{"sha256:nothex"}}},
		{"relative build root", PolicySpec{BuildRoots: []string{"etc/komodo/stacks"}}},
		{"root build root", PolicySpec{BuildRoots: []string{"/"}}},
		{"comma build root", PolicySpec{BuildRoots: []string{"/etc/komodo/stacks,a"}}},
		{"empty host root", PolicySpec{HostPathRoots: []string{""}}},
		{"relative host root", PolicySpec{HostPathRoots: []string{"srv/cloudif"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CompilePolicy(tc.spec); !errors.Is(err, ErrInvalid) {
				t.Errorf("CompilePolicy error = %v, want ErrInvalid", err)
			}
		})
	}

	good := PolicySpec{
		ContainerNames: []string{`cloudif-[a-z0-9-]+`},
		ContainerIDs:   []string{"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		ImageRepos:     []string{`cloudif/[a-z0-9-]+`},
		ImageIDs:       []string{"sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"},
		Networks:       []string{`cloudif-[a-z0-9-]+`},
		BuildRoots:     []string{"/etc/komodo/stacks"},
		HostPathRoots:  []string{"/etc/komodo/stacks", "/srv/cloudif/stage-runtime"},
	}
	if _, err := CompilePolicy(good); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
}

func TestContainerIDAllowlistPrefixes(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	p, err := CompilePolicy(PolicySpec{
		ContainerNames: []string{`cloudif-[a-z0-9-]+`},
		ContainerIDs:   []string{full, "fedcba987654"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{full, full[:12], full[:20], full[:63], "fedcba987654"} {
		if err := p.checkContainerRef(ref); err != nil {
			t.Errorf("allowed id %q rejected: %v", ref, err)
		}
	}
	for _, ref := range []string{
		"f", // too short to be an ID and not a name match
		"ffffffffffff",
		full[:11],
		full[:12] + "0",
		"fedcba9876540", // longer than a short allowlisted prefix
	} {
		if err := p.checkContainerRef(ref); !errors.Is(err, ErrNotAllowed) && !errors.Is(err, ErrInvalid) {
			t.Errorf("id %q error = %v, want rejection", ref, err)
		}
	}
}

func TestParseImageRef(t *testing.T) {
	valid := []struct {
		ref            string
		repo, tag, dig string
	}{
		{"cloudif/demo-web:runtime", "cloudif/demo-web", "runtime", ""},
		{"cloudif-demo-web", "cloudif-demo-web", "", ""},
		{"cloudif-demo-web:latest", "cloudif-demo-web", "latest", ""},
		{"registry.example.com:5000/cloudif/app:1.2.3", "registry.example.com:5000/cloudif/app", "1.2.3", ""},
		{"localhost:5000/app", "localhost:5000/app", "", ""},
		{"cloudif/app@sha256:" + strings.Repeat("a", 64), "cloudif/app", "", "sha256:" + strings.Repeat("a", 64)},
		{"cloudif/app:v1@sha256:" + strings.Repeat("b", 64), "cloudif/app", "v1", "sha256:" + strings.Repeat("b", 64)},
		{"a/b/c", "a/b/c", "", ""},
	}
	for _, tc := range valid {
		got, err := parseImageRef(tc.ref)
		if err != nil {
			t.Errorf("parseImageRef(%q) error = %v", tc.ref, err)
			continue
		}
		if got.repo != tc.repo || got.tag != tc.tag || got.digest != tc.dig {
			t.Errorf("parseImageRef(%q) = %+v, want repo=%q tag=%q dig=%q", tc.ref, got, tc.repo, tc.tag, tc.dig)
		}
	}
	invalid := []string{
		"",
		"CloudIF/demo",
		"cloudif/Demo",
		"cloudif/demo:",
		"cloudif/demo:@sha256:" + strings.Repeat("a", 64),
		"cloudif/demo:bad tag",
		"cloudif/demo:tag with space",
		"cloudif/demo@md5:abc",
		"cloudif/demo@sha256:abc",
		"cloudif/demo@sha256:" + strings.Repeat("A", 64),
		"cloudif//demo",
		"cloudif/../demo",
		"-cloudif/demo",
		"cloudif/demo\n",
		"cloudif/demo\x00",
		strings.Repeat("a", 301),
	}
	for _, ref := range invalid {
		if _, err := parseImageRef(ref); !errors.Is(err, ErrInvalid) {
			t.Errorf("parseImageRef(%q) error = %v, want ErrInvalid", ref, err)
		}
	}
}

func TestCheckImageTarget(t *testing.T) {
	p := testPolicy(t)
	if _, err := p.checkImageTarget("cloudif/demo-web:snap"); err != nil {
		t.Errorf("valid target rejected: %v", err)
	}
	if _, err := p.checkImageTarget("cloudif/demo-web"); !errors.Is(err, ErrInvalid) {
		t.Errorf("target without tag = %v, want ErrInvalid", err)
	}
	if _, err := p.checkImageTarget("cloudif/demo-web:snap@sha256:" + strings.Repeat("c", 64)); !errors.Is(err, ErrInvalid) {
		t.Errorf("target with digest = %v, want ErrInvalid", err)
	}
	if _, err := p.checkImageTarget("ubuntu:22.04"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("foreign target = %v, want ErrNotAllowed", err)
	}
}

func TestCheckImageRefAllowlistedID(t *testing.T) {
	p := testPolicy(t)
	fullHex := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	for _, ref := range []string{"sha256:" + fullHex, "sha256:" + fullHex[:12]} {
		if _, err := p.checkImageRef(ref, true); err != nil {
			t.Errorf("image id %q rejected: %v", ref, err)
		}
	}
	if _, err := p.checkImageRef("sha256:"+strings.Repeat("e", 64), true); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("foreign image id = %v, want ErrNotAllowed", err)
	}
	// Run/inspect-by-tag paths do not accept IDs.
	if _, err := p.checkImageRef("sha256:"+fullHex, false); !errors.Is(err, ErrNotAllowed) && !errors.Is(err, ErrInvalid) {
		t.Errorf("image id on non-ID path = %v, want rejection", err)
	}
}

func TestCheckHostPath(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	outside := filepath.Join(other, "secret.env")
	if err := os.WriteFile(outside, []byte("S=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(root, "runtime.env")
	if err := os.WriteFile(inside, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	p := Policy{hostPathRoots: []string{root}}

	resolvedInside := resolvePath(t, inside)
	got, err := p.checkHostPath("env_file", p.hostPathRoots, inside)
	if err != nil || got != resolvedInside {
		t.Fatalf("inside path = %q, %v; want %q", got, err, resolvedInside)
	}
	if got, err := p.checkHostPath("mount_source", p.hostPathRoots, sub); err != nil || got != resolvePath(t, sub) {
		t.Errorf("subdir = %q, %v", got, err)
	}

	cases := []struct {
		name string
		path string
		want error
	}{
		{"empty", "", ErrInvalid},
		{"relative", "etc/komodo/runtime.env", ErrInvalid},
		{"outside", outside, ErrNotAllowed},
		{"dotdot escape", filepath.Join(root, "..", filepath.Base(other), "secret.env"), ErrNotAllowed},
		{"missing inside", filepath.Join(root, "missing.env"), ErrInvalid},
		{"comma", filepath.Join(root, "a,b.env"), ErrInvalid},
		{"newline", filepath.Join(root, "a\nb.env"), ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.checkHostPath("env_file", p.hostPathRoots, tc.path); !errors.Is(err, tc.want) {
				t.Errorf("checkHostPath(%q) = %v, want %v", tc.path, err, tc.want)
			}
		})
	}

	// A symlink inside the root pointing outside must be refused.
	link := filepath.Join(root, "link.env")
	if err := os.Symlink(outside, link); err == nil {
		if _, err := p.checkHostPath("env_file", p.hostPathRoots, link); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("symlink escape = %v, want ErrNotAllowed", err)
		}
	}
}

func TestCheckHostPathSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	outside := filepath.Join(other, "secret.env")
	if err := os.WriteFile(outside, []byte("S=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.env")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable on this host: %v", err)
	}
	p := Policy{hostPathRoots: []string{root}}
	if _, err := p.checkHostPath("env_file", p.hostPathRoots, link); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("symlink escape = %v, want ErrNotAllowed", err)
	}
}

func TestCheckContainerPath(t *testing.T) {
	for _, p := range []string{"/var/www/html", "/run/cloudif/runtime.env", "/etc/apache2/conf-enabled/cloudif-preview-security.conf"} {
		if err := checkContainerPath("mount_target", p); err != nil {
			t.Errorf("valid container path %q rejected: %v", p, err)
		}
	}
	for _, p := range []string{"", "var/www", "/a/../b", "/a/./b", "/a/", "/a//b", "/a b", "/a,b", "/a\nb", "/" + strings.Repeat("a", 300)} {
		if err := checkContainerPath("mount_target", p); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid container path %q = %v, want ErrInvalid", p, err)
		}
	}
}

func TestValidRelativePath(t *testing.T) {
	for _, p := range []string{"Dockerfile", "Dockerfile.runtime", ".cloudif/Dockerfile.runtime", "a/b/c.txt", "dir-1/file_2"} {
		if !validRelativePath(p) {
			t.Errorf("validRelativePath(%q) = false", p)
		}
	}
	for _, p := range []string{"", "/abs", "../x", "a/../b", "./Dockerfile", "a/./b", "a//b", "a b", "a\\b", "a,b", "a\nb", strings.Repeat("a", 256)} {
		if validRelativePath(p) {
			t.Errorf("validRelativePath(%q) = true", p)
		}
	}
}

func TestInspectTypesNeverExposeEnv(t *testing.T) {
	assertNoEnvJSONField(t, reflect.TypeOf(ContainerInspect{}), "ContainerInspect")
	assertNoEnvJSONField(t, reflect.TypeOf(ImageInspect{}), "ImageInspect")
}

func assertNoEnvJSONField(t *testing.T, typ reflect.Type, path string) {
	t.Helper()
	for typ.Kind() == reflect.Ptr {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")[0]
			if strings.EqualFold(tag, "env") || strings.EqualFold(f.Name, "Env") {
				t.Errorf("%s.%s exposes environment values", path, f.Name)
			}
			assertNoEnvJSONField(t, f.Type, path+"."+f.Name)
		}
	case reflect.Slice, reflect.Array, reflect.Map:
		assertNoEnvJSONField(t, typ.Elem(), path+"[]")
	}
}
