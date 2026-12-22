package integration

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// previewCheckout materialises the Forgejo-shaped checkout the executor only
// accepts from two fixed roots. It refuses to touch an existing checkout and
// removes the tree it created.
func previewCheckout(t *testing.T, slug string) string {
	t.Helper()
	root := "/etc/komodo/stacks/cloudif-" + slug
	if runtime.GOOS == "windows" {
		// filepath.Abs("/etc/...") resolves against the current drive.
		root = filepath.FromSlash(root)
		if volume := filepath.VolumeName(filepath.FromSlash("/etc")); volume == "" {
			root = "C:" + filepath.FromSlash("/etc/komodo/stacks/cloudif-"+slug)
		}
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("abs checkout: %v", err)
	}
	if _, err := os.Stat(absolute); err == nil {
		t.Fatalf("refusing to reuse an existing checkout at %s", absolute)
	}
	if err := os.MkdirAll(absolute, 0o755); err != nil {
		t.Skipf("cannot create the authorised checkout %s: %v", absolute, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(absolute) })
	if err := os.WriteFile(filepath.Join(absolute, "README"), []byte("preview\n"), 0o644); err != nil {
		t.Fatalf("write checkout file: %v", err)
	}
	for _, args := range [][]string{
		{"init", "-q"}, {"add", "README"},
		{"-c", "user.name=integration", "-c", "user.email=integration@example.invalid", "commit", "-q", "-m", "preview"},
	} {
		if out, code := gitCommand(t, absolute, args...); code != 0 {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	commit, code := gitCommand(t, absolute, "rev-parse", "HEAD")
	if code != 0 {
		t.Fatalf("rev-parse: %s", commit)
	}
	return absolute
}

// TestScenario08PreviewRuntimeSnapshot captures a real preview app container.
// The W1/307 edge itself (NPM redirect) is out of scope for this host and is
// listed in BLOCKED-HOST.md; the executor side of the edge is exercised here.
func TestScenario08PreviewRuntimeSnapshot(t *testing.T) {
	requireIntegration(t)
	slug := "demo"
	checkout := previewCheckout(t, slug)
	commit, _ := gitCommand(t, checkout, "rev-parse", "HEAD")
	commit = strings.TrimSpace(commit)

	h := newHarness(t, nil)
	name := "cloudif-p31-w1-preview-app"
	spec := imageSpec{project: slug, service: "app", configRevision: 1,
		configDigest: digestOf("config", slug), toolchainDigest: digestOf("toolchain", slug),
		archiveSHA256: digestOf("archive", slug), applicationDigest: digestOf("application", slug, "app"),
		command: `CMD ["httpd","-f","-p","8080","-h","/www"]`}
	image := buildAppImage(t, h.box, spec)
	// The preview app is not created by this executor, so the test creates the
	// same shape the Preview stack creates (labels + loopback publish).
	stdout, stderr, code := dockerRun(t, "run", "-d", "--name", name,
		"-p", "127.0.0.1::8080",
		"--label", "org.cloudiff.project="+slug,
		"--label", "org.cloudiff.stage=preview",
		"--label", "org.cloudiff.public-number=31",
		"--label", "org.cloudiff.stage-number=1",
		"--label", "org.cloudiff.source-commit="+commit,
		image)
	if code != 0 {
		t.Fatalf("run preview app: %s%s", stdout, stderr)
	}
	t.Cleanup(func() { dockerRunTimeout(t, 60*time.Second, "rm", "-f", name) })

	created := h.mustStatus(http.MethodPost, "/v1/preview-runtime-snapshots", map[string]any{
		"project_slug": slug, "public_number": 31, "generation": 1,
		"expected_source_commit": commit, "app_container": name,
		"source_checkout": checkout,
	}, http.StatusCreated)
	snapshotID, _ := created["snapshot_id"].(string)
	if !strings.HasPrefix(snapshotID, "snap_") {
		t.Fatalf("preview snapshot = %v", created)
	}
	if created["status"] != "ready" || created["edge_service"] != "app" || created["edge_port"] != float64(8080) {
		t.Fatalf("preview snapshot identity = %v", created)
	}
	if created["source_commit"] != commit {
		t.Fatalf("source_commit = %v want %s", created["source_commit"], commit)
	}
	root := filepath.Join(h.cfg.SnapshotRoot, snapshotID)
	for _, file := range []string{"manifest.json", "private-spec.json"} {
		if _, err := os.Stat(filepath.Join(root, file)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	// The manifest records the runtime identity and the rootfs was exported.
	manifest := mustReadFile(t, filepath.Join(root, "manifest.json"))
	if !strings.Contains(manifest, `"source_kind": "preview-runtime"`) && !strings.Contains(manifest, `"source_kind":"preview-runtime"`) {
		t.Fatalf("manifest = %s", manifest)
	}
	// The snapshot is queryable and removable through the contract routes.
	status := h.mustStatus(http.MethodGet, "/v1/compose-snapshots/"+snapshotID, nil, http.StatusOK)
	if status["status"] != "ready" {
		t.Fatalf("snapshot status = %v", status)
	}
	removed := h.mustStatus(http.MethodDelete, "/v1/compose-snapshots/"+snapshotID, nil, http.StatusOK)
	if removed["removed"] != true {
		t.Fatalf("remove snapshot = %v", removed)
	}
	if _, err := os.Stat(root); err == nil {
		t.Fatalf("snapshot directory survived DELETE")
	}
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}
