package config

import (
	"strings"
	"testing"
)

var envNames = []string{
	"CLOUDIF_ARTIFACT_EXECUTOR_BIND", "CLOUDIF_ARTIFACT_EXECUTOR_PORT",
	"CLOUDIF_ARTIFACT_EXECUTOR_TOKEN", "CLOUDIFF_ARTIFACT_CLASSIC_TOKEN",
	"CLOUDIF_STATIC_BASE_IMAGE", "CLOUDIF_NODE24_BUILDER_IMAGE", "CLOUDIF_NODE24_RUNTIME_IMAGE",
	"SYFT_IMAGE", "TRIVY_IMAGE", "CLOUDIF_SCANNER_ENV", "CLOUDIF_TRIVY_CACHE",
	"CLOUDIF_ARTIFACT_ROOT", "CLOUDIF_MULTISERVICE_ARTIFACT_ROOT",
	"CLOUDIF_ARTIFACT_EXECUTOR_STATE", "CLOUDIF_TOOLCHAIN_CATALOG",
	"CLOUDIF_ARTIFACT_SIGNING_KEY", "CLOUDIF_ARTIFACT_SIGNING_PUBLIC_KEY",
	"CLOUDIF_FORJA_LOCAL_URL", "FORJA_AGENT_TOKEN",
	"CLOUDIF_ARTIFACT_EXECUTOR_TAG_PREFIX", "CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON",
	"CLOUDIF_ARTIFACT_EXECUTOR_FETCH_ATTEMPTS", "CLOUDIF_ARTIFACT_EXECUTOR_MAX_BODY_BYTES",
	"CLOUDIF_ARTIFACT_EXECUTOR_MAX_CONCURRENT_BUILDS",
	"CLOUDIF_ARTIFACT_EXECUTOR_REQUEST_TIMEOUT_SECONDS",
	"CLOUDIF_ARTIFACT_EXECUTOR_SHUTDOWN_TIMEOUT_SECONDS",
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range envNames {
		t.Setenv(name, "")
	}
}

const pinned = "@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("SYFT_IMAGE", "cgr.dev/chainguard/syft"+pinned)
	t.Setenv("TRIVY_IMAGE", "cgr.dev/chainguard/trivy"+pinned)
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_TOKEN", "secret-token")

	options, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if options.Bind != "10.62.91.2" || options.Port != 18216 {
		t.Fatalf("bind/port: %s:%d", options.Bind, options.Port)
	}
	if options.Token != "secret-token" {
		t.Fatalf("token: %q", options.Token)
	}
	if len(options.Sites) != 3 {
		t.Fatalf("expected the three legacy sites, got %d", len(options.Sites))
	}
	if _, ok := options.Sites["atalhos-cloudif-iff1860746"]; !ok {
		t.Fatalf("missing default site map: %v", options.Sites)
	}
	if options.StateRoot != "/var/lib/cloudif/artifact-executor" {
		t.Fatalf("state root: %s", options.StateRoot)
	}
	if options.TagPrefix != "cloudif-static" {
		t.Fatalf("tag prefix: %s", options.TagPrefix)
	}
	if options.FetchAttempts != 2 {
		t.Fatalf("fetch attempts: %d", options.FetchAttempts)
	}
	if options.SyftImage != "cgr.dev/chainguard/syft"+pinned {
		t.Fatalf("syft image: %s", options.SyftImage)
	}
}

func TestLoadRequiresScannerImages(t *testing.T) {
	clearEnv(t)
	t.Setenv("TRIVY_IMAGE", "cgr.dev/chainguard/trivy"+pinned)
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "SYFT_IMAGE") {
		t.Fatalf("expected SYFT_IMAGE error, got %v", err)
	}
}

func TestLoadRejectsInvalidSitesAndPort(t *testing.T) {
	clearEnv(t)
	t.Setenv("SYFT_IMAGE", "syft"+pinned)
	t.Setenv("TRIVY_IMAGE", "trivy"+pinned)
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON", "{not json")
	if _, err := Load(); err == nil {
		t.Fatalf("invalid sites json must fail")
	}
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON", `{"slug":"/srv/site"}`)
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_PORT", "70000")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "porta") {
		t.Fatalf("invalid port must fail, got %v", err)
	}
}

func TestLoadSitesOverrideAndClassicToken(t *testing.T) {
	clearEnv(t)
	t.Setenv("SYFT_IMAGE", "syft"+pinned)
	t.Setenv("TRIVY_IMAGE", "trivy"+pinned)
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON", `{"slug":"/srv/site"}`)
	t.Setenv("CLOUDIFF_ARTIFACT_CLASSIC_TOKEN", "classic")
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_PORT", "19000")
	options, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(options.Sites) != 1 || options.Sites["slug"] != "/srv/site" {
		t.Fatalf("sites: %v", options.Sites)
	}
	if options.ClassicToken != "classic" {
		t.Fatalf("classic token: %q", options.ClassicToken)
	}
	if options.Port != 19000 {
		t.Fatalf("port: %d", options.Port)
	}
}

func TestLoadRejectsInvalidNumericAndUnpinnedImages(t *testing.T) {
	clearEnv(t)
	t.Setenv("SYFT_IMAGE", "syft"+pinned)
	t.Setenv("TRIVY_IMAGE", "trivy"+pinned)
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_PORT", "abc")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Fatalf("non-numeric port must fail, got %v", err)
	}
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_PORT", "")
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_REQUEST_TIMEOUT_SECONDS", "abc")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "REQUEST_TIMEOUT") {
		t.Fatalf("non-numeric timeout must fail, got %v", err)
	}
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_REQUEST_TIMEOUT_SECONDS", "")
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_SHUTDOWN_TIMEOUT_SECONDS", "0")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "shutdown") {
		t.Fatalf("zero shutdown timeout must fail, got %v", err)
	}
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_SHUTDOWN_TIMEOUT_SECONDS", "")
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_FETCH_ATTEMPTS", "0")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "fetch") {
		t.Fatalf("zero fetch attempts must fail, got %v", err)
	}
	t.Setenv("CLOUDIF_ARTIFACT_EXECUTOR_FETCH_ATTEMPTS", "")
	t.Setenv("SYFT_IMAGE", "cgr.dev/chainguard/syft:latest")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "fixadas") {
		t.Fatalf("unpinned scanner image must fail, got %v", err)
	}
}
