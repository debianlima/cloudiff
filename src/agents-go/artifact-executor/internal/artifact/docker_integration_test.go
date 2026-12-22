package artifact

// Real-Docker integration tests. They are skipped unless the operator opts in:
//
//	CLOUDIF_ARTIFACT_DOCKER_INTEGRATION=1 \
//	SYFT_IMAGE=anchore/syft@sha256:<digest> \
//	TRIVY_IMAGE=aquasec/trivy@sha256:<digest> \
//	CLOUDIF_DOCKER_TRIVY_CACHE=/path/with/trivy-db \
//	go test -run TestDockerIntegration -v ./internal/artifact
//
// The Trivy cache must already contain the vulnerability database because the
// executor always scans with --skip-db-update. The scan is run against the
// contract base image, so the digests must be the pinned ones from the
// environment; nothing here reads production configuration.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const dockerIntegrationEnv = "CLOUDIF_ARTIFACT_DOCKER_INTEGRATION"

func requireDockerIntegration(t *testing.T) (syft, trivy string) {
	t.Helper()
	if os.Getenv(dockerIntegrationEnv) != "1" {
		t.Skipf("set %s=1 (plus SYFT_IMAGE, TRIVY_IMAGE and CLOUDIF_DOCKER_TRIVY_CACHE) to run real Docker integration", dockerIntegrationEnv)
	}
	syft = strings.TrimSpace(os.Getenv("SYFT_IMAGE"))
	trivy = strings.TrimSpace(os.Getenv("TRIVY_IMAGE"))
	cache := strings.TrimSpace(os.Getenv("CLOUDIF_DOCKER_TRIVY_CACHE"))
	for name, value := range map[string]string{"SYFT_IMAGE": syft, "TRIVY_IMAGE": trivy, "CLOUDIF_DOCKER_TRIVY_CACHE": cache} {
		if value == "" {
			t.Fatalf("%s is required for the Docker integration run", name)
		}
	}
	for name, value := range map[string]string{"SYFT_IMAGE": syft, "TRIVY_IMAGE": trivy} {
		if !strings.Contains(value, "@sha256:") {
			t.Fatalf("%s must be pinned by digest, got %q", name, value)
		}
	}
	output, err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		t.Fatalf("docker daemon is not reachable: %v\n%s", err, output)
	}
	t.Logf("docker server %s, syft=%s, trivy=%s", strings.TrimSpace(string(output)), syft, trivy)
	return syft, trivy
}

func integrationLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func randomBuildID() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func randomHex(t *testing.T, size int) string {
	t.Helper()
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(raw)
}

func sha256Text(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func integrationOptions(t *testing.T, syft, trivy, cache, forjaURL string) Options {
	t.Helper()
	options := testOptions(t)
	options.Token = "integration-token"
	options.ClassicToken = "integration-classic-token"
	options.SyftImage = syft
	options.TrivyImage = trivy
	options.TrivyCache = cache
	options.ScanEnvFile = ""
	options.ForjaURL = forjaURL
	options.ForjaToken = "forja-token"
	options.ToolchainCatalog = filepath.Join("testdata", "toolchain-catalog-v2.json")
	options.FetchAttempts = 1
	options.RequestTimeout = 20 * time.Minute
	writeEphemeralSigningKeys(t, options.SigningKey, options.SigningPublicKey)
	return options
}

func dockerOutput(t *testing.T, argv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	output, err := exec.CommandContext(ctx, "docker", argv...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(argv, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

func removeImage(t *testing.T, tag string) {
	t.Helper()
	if tag == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_ = exec.CommandContext(ctx, "docker", "image", "rm", "-f", tag).Run()
}

// containerFile reads a file from the image without relying on any binary
// inside the (deliberately minimal) artifact image.
func containerFile(t *testing.T, tag, path string) string {
	t.Helper()
	name := "cloudiff-integration-inspect-" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run()
	dockerOutput(t, "create", "--name", name, tag, "/nonexistent-inspect-command")
	defer exec.Command("docker", "rm", "-f", name).Run()
	output, err := exec.CommandContext(ctx, "docker", "cp", name+":"+path, "-").Output()
	if err != nil {
		t.Fatalf("docker cp %s:%s: %v", name, path, err)
	}
	return string(output)
}

// labBaseCatalog builds a scratch-based base image (no packages, therefore
// scan-clean) and writes a catalog v2 that pins it by image ID. It keeps the
// real catalog policy (architectures, blocked runtimes, provision policy) and
// only replaces the static base identity.
func labBaseCatalog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	contextDir := filepath.Join(dir, "base")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		t.Fatalf("lab base context: %v", err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "index.html"), []byte("<h1>lab base</h1>"), 0o644); err != nil {
		t.Fatalf("lab base index: %v", err)
	}
	dockerfile := "FROM scratch\nCOPY index.html /usr/share/nginx/html/index.html\n"
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatalf("lab base Dockerfile: %v", err)
	}
	tag := "cloudiff-integration-base:" + randomHex(t, 4)
	dockerOutput(t, "build", "--network=none", "-t", tag, contextDir)
	t.Cleanup(func() { removeImage(t, tag) })
	imageID := dockerOutput(t, "image", "inspect", tag, "--format", "{{.Id}}")

	raw, err := os.ReadFile(filepath.Join("testdata", "toolchain-catalog-v2.json"))
	if err != nil {
		t.Fatalf("read catalog: %v", err)
	}
	var catalog map[string]any
	if err := decodeJSONBytes(raw, &catalog); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	baseImages, ok := objValue(catalog["baseImages"])
	if !ok {
		t.Fatal("catalog has no baseImages")
	}
	static, ok := objValue(baseImages["static"])
	if !ok {
		t.Fatal("catalog has no static base")
	}
	versions, ok := objValue(static["versions"])
	if !ok {
		t.Fatal("catalog static base has no versions")
	}
	entry, ok := objValue(versions["default"])
	if !ok {
		t.Fatal("catalog static base has no default version")
	}
	entry["image"] = tag
	entry["imageId"] = imageID
	entry["scannerCounts"] = map[string]any{}
	entry["scannerBlocked"] = false

	encoded, err := marshalJSON(catalog)
	if err != nil {
		t.Fatalf("encode catalog: %v", err)
	}
	path := filepath.Join(dir, "toolchain-catalog-lab.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	return path
}

func TestDockerIntegrationClassicPipeline(t *testing.T) {
	syft, trivy := requireDockerIntegration(t)
	cache := os.Getenv("CLOUDIF_DOCKER_TRIVY_CACHE")
	slug := "validacao-botao-cloudif-iff1860746"
	site := writeSite(t, t.TempDir(), slug)
	options := integrationOptions(t, syft, trivy, cache, "http://127.0.0.1:1")
	options.Sites = map[string]string{slug: site}

	engine, err := NewEngine(options, Dependencies{Logger: integrationLogger()})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	buildID := randomBuildID()
	result, err := engine.buildStatic(ctx, map[string]any{"project_slug": slug, "build_id": buildID})
	if err != nil {
		var contractErr *Error
		if errors.As(err, &contractErr) {
			t.Fatalf("buildStatic: %s (%d) %+v", contractErr.Code, contractErr.Status, contractErr.Detail)
		}
		t.Fatalf("buildStatic: %v", err)
	}
	tag := textValue(result["artifact_tag"])
	defer removeImage(t, tag)
	t.Logf("built %s", tag)

	if textValue(result["project_slug"]) != slug || textValue(result["build_id"]) != buildID {
		t.Fatalf("identity fields drifted: %+v", result)
	}
	if textValue(result["base_image"]) != BaseImage {
		t.Fatalf("base image: %s", textValue(result["base_image"]))
	}
	imageID := textValue(result["artifact_image_id"])
	if !strings.HasPrefix(imageID, "sha256:") || len(imageID) != len("sha256:")+64 {
		t.Fatalf("artifact_image_id: %q", imageID)
	}
	if inspected := dockerOutput(t, "image", "inspect", tag, "--format", "{{.Id}}"); inspected != imageID {
		t.Fatalf("docker image id %s != result %s", inspected, imageID)
	}
	if user := dockerOutput(t, "image", "inspect", tag, "--format", "{{.Config.User}}"); user != "65532" && user != "65532:65532" {
		t.Fatalf("image user: %s", user)
	}
	if body := containerFile(t, tag, "/usr/share/nginx/html/index.html"); !strings.Contains(body, "ok") {
		t.Fatalf("published index.html: %q", body)
	}
	if textValue(result["sbom_format"]) != "CycloneDX" || textValue(result["sbom_spec_version"]) == "" {
		t.Fatalf("sbom metadata: %+v", result)
	}
	if components, _ := intValue(result["sbom_components"]); components <= 0 {
		t.Fatalf("sbom components: %v", result["sbom_components"])
	}
	if textValue(result["scanner_policy"]) != "block HIGH/CRITICAL" {
		t.Fatalf("scanner policy: %s", textValue(result["scanner_policy"]))
	}

	outDir := filepath.Join(options.ArtifactRoot, slug, buildID)
	for name, field := range map[string]string{"sbom.cdx.json": "sbom_sha256", "trivy.json": "scanner_sha256"} {
		raw, readErr := os.ReadFile(filepath.Join(outDir, name))
		if readErr != nil {
			t.Fatalf("read %s: %v", name, readErr)
		}
		if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != textValue(result[field]) {
			t.Fatalf("%s digest does not match %s", name, field)
		}
	}

	status := resultStatus(t, engine, buildID)
	blocked, _ := result["scanner_blocked"].(bool)
	switch {
	case blocked && (status != "blocked" || boolValue(result["ok"]) || boolValue(result["production_ready"])):
		t.Fatalf("blocked result inconsistent: status=%s result=%+v", status, result)
	case !blocked && (status != "succeeded" || !boolValue(result["ok"]) || !boolValue(result["production_ready"])):
		t.Fatalf("successful result inconsistent: status=%s result=%+v", status, result)
	}
	t.Logf("scanner counts: %v blocked=%v status=%s", result["scanner_counts"], blocked, status)

	proof, ok := objValue(result["runtime_proof"])
	if !ok || textValue(proof["user"]) != "65532:65532" || !boolValue(proof["read_only"]) ||
		intValueOrZero(proof["listen_port"]) != 8080 || arrayLength(proof["published_ports"]) != 0 {
		t.Fatalf("runtime proof: %+v", result["runtime_proof"])
	}

	record, found, err := engine.store.Get(ctx, buildID)
	if err != nil || !found {
		t.Fatalf("store record: found=%v err=%v", found, err)
	}
	if record.Status != status {
		t.Fatalf("stored status %s != %s", record.Status, status)
	}
	if !strings.Contains(record.Log, "$ docker build") || !strings.Contains(record.Log, "docker run") {
		t.Fatalf("build log is not the real command log:\n%s", record.Log)
	}

	replay, err := engine.buildStatic(ctx, map[string]any{"project_slug": slug, "build_id": buildID})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	// Contract §9: only `succeeded` replays; `blocked`/`failed` are
	// reprocessable, so a blocked build must be rebuilt instead.
	if status == "succeeded" {
		if !boolValue(replay["idempotent"]) {
			t.Fatalf("succeeded replay is not idempotent: %+v", replay)
		}
	} else if boolValue(replay["idempotent"]) {
		t.Fatalf("%s replay must not be idempotent: %+v", status, replay)
	}
	if textValue(replay["artifact_image_id"]) != imageID {
		t.Fatalf("replay image changed: %s", textValue(replay["artifact_image_id"]))
	}
}

func TestDockerIntegrationToolchainAndMultiservice(t *testing.T) {
	syft, trivy := requireDockerIntegration(t)
	cache := os.Getenv("CLOUDIF_DOCKER_TRIVY_CACHE")
	slug := "primeiros-passos-cloudif-iff1860746"
	ref := "release/1.2.3"
	archive := tarGz(t, map[string]string{
		"repo-main/web/index.html":         "<h1>web</h1>",
		"repo-main/web/public/index.html":  "<h1>web published</h1>",
		"repo-main/web/public/app.css":     "body{margin:0}",
		"repo-main/docs/public/index.html": "<h1>docs published</h1>",
	})
	archiveSHA := sha256.Sum256(archive)
	archiveDigest := hex.EncodeToString(archiveSHA[:])

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/project/archive" {
			http.NotFound(writer, request)
			return
		}
		if request.Header.Get("Authorization") != "Bearer forja-token" {
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		query := request.URL.Query()
		if query.Get("project_slug") != slug || query.Get("ref") != ref {
			http.Error(writer, "bad query", http.StatusBadRequest)
			return
		}
		writer.Header().Set("Content-Type", "application/x-tar")
		writer.Header().Set("X-Archive-SHA256", archiveDigest)
		_, _ = writer.Write(archive)
	}))
	defer server.Close()

	options := integrationOptions(t, syft, trivy, cache, server.URL)
	// The contract base image is pinned to a 2026-08 digest; a current Trivy DB
	// correctly blocks it (see VALIDATION.md). The toolchain/application path is
	// exercised against a scratch-based lab base so a scanner verdict about the
	// production digest cannot hide pipeline defects.
	options.ToolchainCatalog = labBaseCatalog(t)
	engine, err := NewEngine(options, Dependencies{Logger: integrationLogger()})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	payload := integrationMultiservicePayload(t, slug, ref, archiveDigest)
	toolchainRequest := cloneMap(t, payload)
	toolchainRequest["job_id"] = "toolchain_" + randomHex(t, 12)

	bundle, err := engine.buildToolchainBundle(ctx, toolchainRequest)
	if err != nil {
		var contractErr *Error
		if errors.As(err, &contractErr) {
			t.Fatalf("buildToolchainBundle: %s (%d) %+v", contractErr.Code, contractErr.Status, contractErr.Detail)
		}
		t.Fatalf("buildToolchainBundle: %v", err)
	}
	toolchains, _ := arrValue(bundle["toolchains"])
	if len(toolchains) != 2 {
		t.Fatalf("toolchain count: %d", len(toolchains))
	}
	var toolchain map[string]any
	for _, rawToolchain := range toolchains {
		item := rawToolchain.(map[string]any)
		tag := textValue(item["image"].(map[string]any)["image"])
		t.Cleanup(func() { removeImage(t, tag) })
		if boolValue(item["built"]) != true {
			t.Fatalf("first toolchain build reported built=%v for %s", item["built"], item["service"])
		}
		if textValue(item["signatureAlgorithm"]) != "Ed25519" || !boolValue(item["signatureVerified"]) {
			t.Fatalf("toolchain signature for %s: %+v", item["service"], item)
		}
		if textValue(item["service"]) == "web" {
			toolchain = item
		}
	}
	if toolchain == nil {
		t.Fatal("no web toolchain in bundle")
	}
	toolchainTag := textValue(toolchain["image"].(map[string]any)["image"])
	jobDir := filepath.Join(options.MultiserviceRoot, textValue(toolchainRequest["job_id"]))
	rawResult, err := os.ReadFile(filepath.Join(jobDir, "toolchain-result.json"))
	if err != nil {
		t.Fatalf("toolchain-result.json: %v", err)
	}
	var persisted map[string]any
	if err := decodeJSONBytes(rawResult, &persisted); err != nil || textValue(persisted["toolchainSetDigest"]) != textValue(bundle["toolchainSetDigest"]) {
		t.Fatalf("persisted toolchain result drifted: %v %s", err, rawResult)
	}
	if user := dockerOutput(t, "image", "inspect", toolchainTag, "--format", "{{.Config.User}}"); user != "65532" && user != "65532:65532" {
		t.Fatalf("toolchain user: %s", user)
	}

	buildPayload := cloneMap(t, payload)
	buildPayload["job_id"] = "build_" + randomHex(t, 12)
	result, err := engine.buildMultiservice(ctx, buildPayload)
	if err != nil {
		var contractErr *Error
		if errors.As(err, &contractErr) {
			t.Fatalf("buildMultiservice: %s (%d) %+v", contractErr.Code, contractErr.Status, contractErr.Detail)
		}
		t.Fatalf("buildMultiservice: %v", err)
	}
	applications, _ := arrValue(result["applications"])
	if len(applications) != 2 || !boolValue(result["signaturesVerified"]) {
		t.Fatalf("application result: %+v", result)
	}
	reusedToolchains, _ := arrValue(result["toolchains"])
	for _, rawToolchain := range reusedToolchains {
		item := rawToolchain.(map[string]any)
		if !boolValue(item["reused"]) || boolValue(item["built"]) {
			t.Fatalf("toolchain %s was not reused from the bundle: built=%v reused=%v",
				item["service"], item["built"], item["reused"])
		}
	}
	var application map[string]any
	for _, rawApplication := range applications {
		item := rawApplication.(map[string]any)
		tag := textValue(item["image"].(map[string]any)["image"])
		t.Cleanup(func() { removeImage(t, tag) })
		if !boolValue(item["signatureVerified"]) {
			t.Fatalf("application signature for %s: %+v", item["service"], item)
		}
		if textValue(item["service"]) == "web" {
			application = item
		}
	}
	if application == nil {
		t.Fatal("no web application in result")
	}
	applicationTag := textValue(application["image"].(map[string]any)["image"])
	if intValueOrZero(application["containerPort"]) != 8080 || textValue(application["healthcheck"]) != "/__cloudif_health" {
		t.Fatalf("static runtime contract: %+v", application)
	}
	if user := dockerOutput(t, "image", "inspect", applicationTag, "--format", "{{.Config.User}}"); user != "65532:65532" {
		t.Fatalf("application user: %s", user)
	}
	if body := containerFile(t, applicationTag, "/usr/share/nginx/html/index.html"); !strings.Contains(body, "web published") {
		t.Fatalf("application content: %q", body)
	}
	provenancePath := textValue(application["provenancePath"])
	signaturePath := textValue(application["signaturePath"])
	if _, err := os.Stat(provenancePath); err != nil {
		t.Fatalf("provenance file: %v", err)
	}
	signature, err := os.ReadFile(signaturePath)
	if err != nil {
		t.Fatalf("signature file: %v", err)
	}
	if len(signature) != 64 {
		t.Fatalf("signature size: %d", len(signature))
	}

	replay, err := engine.buildMultiservice(ctx, buildPayload)
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if !boolValue(replay["idempotent"]) {
		t.Fatalf("multiservice replay: %+v", replay)
	}
	t.Logf("toolchainSetDigest=%s applications=%d", textValue(result["toolchainSetDigest"]), len(applications))
}

func integrationMultiservicePayload(t *testing.T, slug, ref, archiveDigest string) map[string]any {
	t.Helper()
	buildEnvironment := "2222222222222222222222222222222222222222222222222222222222222222"
	runtimeEnvironment := "3333333333333333333333333333333333333333333333333333333333333333"
	environment := "4444444444444444444444444444444444444444444444444444444444444444"
	return map[string]any{
		"job_id": "", "project_slug": slug, "ref": ref,
		"archive_sha256":   archiveDigest,
		"config_revision":  3,
		"config_digest":    randomHex(t, 32),
		"toolchain_digest": randomHex(t, 32),
		"plan_digest":      randomHex(t, 32),
		"trace_id":         "trace-integration-" + randomHex(t, 4),
		"environment":      "development",
		"toolchain":        map[string]any{},
		"services": []any{
			map[string]any{"name": "web", "runtime": "static", "path": "web", "publish": "public", "excludePaths": []any{"node_modules"}},
			map[string]any{"name": "docs", "runtime": "static", "path": "docs", "publish": "public"},
		},
		"effectiveEnvironment": map[string]any{
			"secretValuesIncluded":     false,
			"buildEnvironmentDigest":   buildEnvironment,
			"runtimeEnvironmentDigest": runtimeEnvironment,
			"environmentDigest":        environment,
			"publicBuildEnvironment": map[string]any{
				"web": map[string]any{"API_URL": "https://api.example", "DEBUG": false},
			},
			"publicRuntimeEnvironment": map[string]any{
				"web": map[string]any{"APP_NAME": "CloudIFF"},
			},
			"secretBuildReferences": map[string]any{},
			"secretRuntimeReferences": map[string]any{
				"web": map[string]any{"DB": "vault://kv/cloudiff/db"},
			},
		},
	}
}

func cloneMap(t *testing.T, source map[string]any) map[string]any {
	t.Helper()
	raw, err := marshalJSON(source)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	var target map[string]any
	if err := decodeJSONBytes(raw, &target); err != nil {
		t.Fatalf("clone decode: %v", err)
	}
	return target
}

func resultStatus(t *testing.T, engine *Engine, buildID string) string {
	t.Helper()
	record, found, err := engine.store.Get(context.Background(), buildID)
	if err != nil || !found {
		t.Fatalf("store status: found=%v err=%v", found, err)
	}
	return record.Status
}

func intValueOrZero(value any) int {
	number, _ := intValue(value)
	return number
}
