package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const testSlug = "atalhos-cloudif-iff1860746"

func newStaticEngine(t *testing.T, runner Runner, store Store, fetcher Fetcher) (*Engine, Options) {
	t.Helper()
	options := testOptions(t)
	siteRoot := filepath.Join(t.TempDir(), "sites")
	options.Sites[testSlug] = writeSite(t, siteRoot, testSlug)
	if fetcher == nil {
		fetcher = &fakeFetcher{}
	}
	engine, err := NewEngine(options, Dependencies{
		Runner: runner, Store: store, Fetcher: fetcher,
		Clock: fixedClock(), Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return engine, options
}

func staticPayload(buildID string) map[string]any {
	return map[string]any{"project_slug": testSlug, "build_id": buildID}
}

func resultKeys() []string {
	return []string{
		"ok", "build_id", "project_slug", "artifact_tag", "artifact_image_id",
		"base_image", "sbom_ready", "sbom_format", "sbom_spec_version",
		"sbom_components", "sbom_sha256", "scanner_ready", "scanner_policy",
		"scanner_counts", "scanner_sha256", "scanner_blocked", "runtime_proof",
		"production_ready", "secrets_exposed", "idempotent",
	}
}

func TestBuildStaticPipeline(t *testing.T) {
	buildID := "01234567-89ab-cdef-0123-456789abcdef"
	store := NewMemoryStore()
	runner := dockerRunner(cleanSBOM, cleanScan)
	engine, options := newStaticEngine(t, runner, store, nil)

	result, err := engine.buildStatic(context.Background(), staticPayload(buildID))
	if err != nil {
		t.Fatalf("buildStatic: %v", err)
	}
	if ok := boolValue(result["ok"]); !ok {
		t.Fatalf("expected ok=true: %v", result)
	}
	if boolValue(result["idempotent"]) {
		t.Fatalf("fresh build must not be idempotent")
	}
	keys := make([]string, 0, len(result))
	for key := range result {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	expectedKeys := resultKeys()
	sort.Strings(expectedKeys)
	if strings.Join(keys, ",") != strings.Join(expectedKeys, ",") {
		t.Fatalf("result keys drifted:\nwant %v\ngot  %v", expectedKeys, keys)
	}
	if tag := textValue(result["artifact_tag"]); tag != "cloudif-static/"+testSlug+":build-"+buildID[:12] {
		t.Fatalf("artifact_tag: %s", tag)
	}
	if imageID := textValue(result["artifact_image_id"]); imageID != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("artifact_image_id: %s", imageID)
	}
	if base := textValue(result["base_image"]); base != BaseImage {
		t.Fatalf("base_image: %s", base)
	}
	if components, ok := intValue(result["sbom_components"]); !ok || components != 2 {
		t.Fatalf("sbom_components: %v (sha=%v)", result["sbom_components"], result["sbom_sha256"])
	}
	if format := textValue(result["sbom_format"]); format != "CycloneDX" {
		t.Fatalf("sbom_format: %s", format)
	}
	if spec := textValue(result["sbom_spec_version"]); spec != "1.5" {
		t.Fatalf("sbom_spec_version: %s", spec)
	}
	proof := result["runtime_proof"].(map[string]any)
	if port, ok := intValue(proof["listen_port"]); textValue(proof["user"]) != "65532:65532" ||
		!boolValue(proof["read_only"]) || !ok || port != 8080 ||
		arrayLength(proof["cap_drop"]) != 1 || arrayLength(proof["published_ports"]) != 0 {
		t.Fatalf("runtime_proof: %v", proof)
	}
	if exported := boolValue(result["secrets_exposed"]); exported {
		t.Fatalf("secrets_exposed must be false")
	}

	// The site tree and generated context files must be present.
	contextDir := filepath.Join(options.ArtifactRoot, testSlug, buildID, "context")
	if _, err := os.Stat(filepath.Join(contextDir, "site", "index.html")); err != nil {
		t.Fatalf("site copy missing: %v", err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(contextDir, "Dockerfile"))
	if err != nil {
		t.Fatalf("dockerfile: %v", err)
	}
	expectedDockerfile := "FROM " + BaseImage + "\nCOPY --chown=65532:65532 site/ /usr/share/nginx/html/\nCOPY --chown=65532:65532 nginx.conf /etc/nginx/nginx.conf\nEXPOSE 8080\n"
	if string(dockerfile) != expectedDockerfile {
		t.Fatalf("dockerfile drifted:\n%s", dockerfile)
	}
	nginxConfig, err := os.ReadFile(filepath.Join(contextDir, "nginx.conf"))
	if err != nil {
		t.Fatalf("nginx.conf: %v", err)
	}
	if string(nginxConfig) != NginxConfig {
		t.Fatalf("nginx.conf drifted")
	}

	// Command sequence: build, image inspect, proof run, proof inspect, syft, trivy.
	calls := runner.recorded()
	buildCall := findCall(calls, "docker", "build")
	if buildCall == nil {
		t.Fatalf("docker build not executed: %v", calls)
	}
	if strings.Join(buildCall, " ") != strings.Join([]string{
		"docker", "build", "--pull=false", "--network=none", "-t",
		"cloudif-static/" + testSlug + ":build-" + buildID[:12], contextDir,
	}, " ") {
		t.Fatalf("docker build argv drifted: %v", buildCall)
	}
	syftCall := findCall(calls, "docker", "run", "--rm", "--network", "none", "--read-only")
	if syftCall == nil || !strings.Contains(strings.Join(syftCall, " "), "cyclonedx-json=/out/sbom.cdx.json") {
		t.Fatalf("syft call missing: %v", calls)
	}
	trivy := false
	for _, call := range calls {
		if strings.Contains(strings.Join(call, " "), "--skip-db-update") && strings.Contains(strings.Join(call, " "), "/out/trivy.json") {
			trivy = true
		}
	}
	if !trivy {
		t.Fatalf("trivy call missing: %v", calls)
	}

	record, found, err := store.Get(context.Background(), buildID)
	if err != nil || !found {
		t.Fatalf("store get: %v %v", found, err)
	}
	if record.Status != "succeeded" {
		t.Fatalf("store status: %s", record.Status)
	}
	if !strings.Contains(record.Log, "$ docker build --pull=false --network=none ...") {
		t.Fatalf("log head missing: %q", record.Log[:min(len(record.Log), 120)])
	}

	// A repeated call returns the persisted result marked idempotent.
	callsBefore := len(runner.recorded())
	again, err := engine.buildStatic(context.Background(), staticPayload(buildID))
	if err != nil {
		t.Fatalf("second buildStatic: %v", err)
	}
	if !boolValue(again["idempotent"]) {
		t.Fatalf("repeated build must be idempotent")
	}
	if len(runner.recorded()) != callsBefore {
		t.Fatalf("idempotent replay must not run docker again")
	}
	if textValue(again["artifact_image_id"]) != textValue(result["artifact_image_id"]) {
		t.Fatalf("idempotent replay changed the artifact")
	}
}

func TestBuildStaticBlockedByScanner(t *testing.T) {
	buildID := "11111111-2222-3333-4444-555555555555"
	store := NewMemoryStore()
	engine, _ := newStaticEngine(t, dockerRunner(cleanSBOM, blockedScan), store, nil)
	result, err := engine.buildStatic(context.Background(), staticPayload(buildID))
	if err != nil {
		t.Fatalf("buildStatic: %v", err)
	}
	if ok := boolValue(result["ok"]); ok {
		t.Fatalf("expected ok=false for HIGH finding")
	}
	if !boolValue(result["scanner_blocked"]) {
		t.Fatalf("scanner_blocked must be true")
	}
	if boolValue(result["production_ready"]) {
		t.Fatalf("production_ready must be false")
	}
	counts := result["scanner_counts"].(map[string]any)
	if textValue(counts["HIGH"]) != "1" || textValue(counts["LOW"]) != "1" {
		t.Fatalf("scanner_counts: %v", counts)
	}
	record, _, _ := store.Get(context.Background(), buildID)
	if record.Status != "blocked" {
		t.Fatalf("store status: %s", record.Status)
	}
}

func TestBuildStaticFailureSanitizesLog(t *testing.T) {
	buildID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	store := NewMemoryStore()
	runner := &fakeRunner{fn: func(argv []string) (Result, error) {
		if len(argv) > 1 && argv[0] == "docker" && argv[1] == "build" {
			return Result{ExitCode: 1, Stderr: []byte("login failed token=supersecretvalue")}, nil
		}
		return Result{ExitCode: 0}, nil
	}}
	engine, _ := newStaticEngine(t, runner, store, nil)
	_, err := engine.buildStatic(context.Background(), staticPayload(buildID))
	if err == nil {
		t.Fatalf("expected failure")
	}
	var failure *commandFailure
	if !errors.As(err, &failure) {
		t.Fatalf("expected commandFailure, got %T", err)
	}
	record, _, _ := store.Get(context.Background(), buildID)
	if record.Status != "failed" {
		t.Fatalf("store status: %s", record.Status)
	}
	if strings.Contains(record.Log, "supersecretvalue") {
		t.Fatalf("secret leaked into the log: %s", record.Log)
	}
	if !strings.Contains(record.Log, "token=[redacted]") {
		t.Fatalf("log not redacted: %s", record.Log)
	}
	if !strings.HasSuffix(record.Log, "RuntimeError") {
		t.Fatalf("log must end with the Python class name: %q", record.Log)
	}
	var failureBody map[string]any
	if err := json.Unmarshal(record.Result, &failureBody); err != nil {
		t.Fatalf("result json: %v", err)
	}
	if textValue(failureBody["error"]) != "artifact_pipeline_failed" || boolValue(failureBody["secrets_exposed"]) {
		t.Fatalf("failure body drifted: %v", failureBody)
	}
}

func TestBuildStaticRejectsInvalidIdentity(t *testing.T) {
	engine, _ := newStaticEngine(t, dockerRunner(cleanSBOM, cleanScan), NewMemoryStore(), nil)
	_, err := engine.buildStatic(context.Background(), map[string]any{"project_slug": "not-allowed", "build_id": "01234567-89ab-cdef-0123-456789abcdef"})
	var valueErr *ValueError
	if !errors.As(err, &valueErr) || valueErr.Message != "project_not_allowed" {
		t.Fatalf("expected project_not_allowed, got %v", err)
	}
	_, err = engine.buildStatic(context.Background(), map[string]any{"project_slug": testSlug, "build_id": "short"})
	if !errors.As(err, &valueErr) || valueErr.Message != "invalid_build_id" {
		t.Fatalf("expected invalid_build_id, got %v", err)
	}
}

func TestBuildClassicV2FromArchive(t *testing.T) {
	buildID := "99999999-8888-7777-6666-555555555555"
	archive := tarGz(t, map[string]string{
		"project-main/site/index.html":     "<h1>archive</h1>",
		"project-main/site/assets/app.css": "body{}",
	})
	fetcher := &fakeFetcher{raw: archive}
	store := NewMemoryStore()
	engine, _ := newStaticEngine(t, dockerRunner(cleanSBOM, cleanScan), store, fetcher)
	payload := map[string]any{
		"project_slug": testSlug, "build_id": buildID,
		"ref": "main", "archive_sha256": sha256Hex(archive),
		"profile": "classic-static-v2",
	}
	result, err := engine.buildClassicV2(context.Background(), payload)
	if err != nil {
		t.Fatalf("buildClassicV2: %v", err)
	}
	if textValue(result["source_mode"]) != "forja-archive" {
		t.Fatalf("source_mode: %v", result["source_mode"])
	}
	if textValue(result["ref"]) != "main" {
		t.Fatalf("ref: %v", result["ref"])
	}
	if textValue(result["archive_sha256"]) != sha256Hex(archive) {
		t.Fatalf("archive_sha256: %v", result["archive_sha256"])
	}
	if fetcher.call != 1 {
		t.Fatalf("expected one archive fetch, got %d", fetcher.call)
	}
	if _, err := engine.buildClassicV2(context.Background(), map[string]any{
		"project_slug": testSlug, "build_id": buildID, "ref": "../x", "archive_sha256": sha256Hex(archive),
	}); err == nil {
		t.Fatalf("expected invalid_archive_source")
	}
}
