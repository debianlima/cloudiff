package artifact

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const baseImageID = "sha256:e4ff957080737c90a9ecfeaa40e3d19ea9d687e9cacda2f2a031c75ffcdd72b7"

// multiserviceRunner simulates docker with a stateful "built images" set so
// pre-build inspect misses and post-build inspect hits behave like a daemon.
func multiserviceRunner() *fakeRunner {
	var mu sync.Mutex
	built := map[string]bool{}
	return &fakeRunner{fn: func(argv []string) (Result, error) {
		if len(argv) < 2 || argv[0] != "docker" {
			return Result{ExitCode: 0}, nil
		}
		joined := strings.Join(argv, " ")
		switch argv[1] {
		case "build":
			for index, item := range argv {
				if item == "-t" && index+1 < len(argv) {
					mu.Lock()
					built[argv[index+1]] = true
					mu.Unlock()
				}
			}
			return Result{ExitCode: 0}, nil
		case "image":
			if len(argv) > 3 && argv[2] == "inspect" {
				image := argv[3]
				if strings.Contains(image, "chainguard/nginx@sha256") {
					return Result{ExitCode: 0, Stdout: []byte(`[{"Id":"` + baseImageID + `","Config":{"User":"65532","Labels":{}}}]`)}, nil
				}
				mu.Lock()
				exists := built[image]
				mu.Unlock()
				if !exists {
					return Result{ExitCode: 1, Stderr: []byte("Error: No such image")}, nil
				}
				return Result{ExitCode: 0, Stdout: []byte(`[{"Id":"sha256:` + strings.Repeat("b", 64) + `","Config":{"User":"65532:65532","Labels":{}}}]`)}, nil
			}
		case "run":
			if strings.Contains(joined, "cyclonedx-json") {
				return Result{ExitCode: 0, Stdout: []byte(cleanSBOM)}, nil
			}
			if strings.Contains(joined, "--skip-db-update") {
				return Result{ExitCode: 0, Stdout: []byte(cleanScan)}, nil
			}
			return Result{ExitCode: 0}, nil
		}
		return Result{ExitCode: 0}, nil
	}}
}

func newMultiserviceEngine(t *testing.T) (*Engine, Options, *fakeRunner) {
	t.Helper()
	options := testOptions(t)
	siteRoot := filepath.Join(t.TempDir(), "sites")
	options.Sites[testSlug] = writeSite(t, siteRoot, testSlug)
	writeEphemeralSigningKeys(t, options.SigningKey, options.SigningPublicKey)
	archive := tarGz(t, map[string]string{
		"repo-main/web/public/index.html":  "<h1>web</h1>",
		"repo-main/docs/public/index.html": "<h1>docs</h1>",
	})
	runner := multiserviceRunner()
	engine, err := NewEngine(options, Dependencies{
		Runner: runner, Fetcher: &fakeFetcher{raw: archive}, Store: NewMemoryStore(),
		Clock: fixedClock(), Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return engine, options, runner
}

func TestBuildMultiserviceStatic(t *testing.T) {
	engine, options, runner := newMultiserviceEngine(t)
	payload := loadJSONFile(t, "testdata/request-multiservice.json")
	services := payload["services"].([]any)
	web := services[0].(map[string]any)
	web["publish"] = "public"
	result, err := engine.buildMultiservice(context.Background(), payload)
	if err != nil {
		t.Fatalf("buildMultiservice: %v", err)
	}
	if !boolValue(result["ok"]) {
		t.Fatalf("not ok: %v", result)
	}
	if count, _ := intValue(result["serviceCount"]); count != 2 {
		t.Fatalf("serviceCount: %v", result["serviceCount"])
	}
	if count, _ := intValue(result["sourceFiles"]); count != 2 {
		t.Fatalf("sourceFiles: %v", result["sourceFiles"])
	}
	if !boolValue(result["signaturesVerified"]) || !boolValue(result["sourceRemoved"]) {
		t.Fatalf("multiservice flags: %v", result)
	}
	if boolValue(result["secretsIncluded"]) {
		t.Fatalf("secretsIncluded must be false")
	}
	toolchains := result["toolchains"].([]any)
	applications := result["applications"].([]any)
	if len(toolchains) != 2 || len(applications) != 2 {
		t.Fatalf("toolchains=%d applications=%d", len(toolchains), len(applications))
	}
	for index, rawApplication := range applications {
		application := rawApplication.(map[string]any)
		if !boolValue(application["signatureVerified"]) || textValue(application["signatureAlgorithm"]) != "Ed25519" {
			t.Fatalf("application %d signature: %v", index, application)
		}
		if digest := textValue(application["applicationDigest"]); len(digest) != 64 {
			t.Fatalf("applicationDigest: %q", digest)
		}
		if port, _ := intValue(application["containerPort"]); port != 8080 {
			t.Fatalf("containerPort: %v", application["containerPort"])
		}
		image := application["image"].(map[string]any)
		if textValue(image["user"]) != "65532:65532" {
			t.Fatalf("application user: %v", image["user"])
		}
	}
	toolchain := toolchains[0].(map[string]any)
	if !boolValue(toolchain["built"]) || boolValue(toolchain["reused"]) {
		t.Fatalf("first toolchain should be built: %v", toolchain)
	}
	if textValue(toolchain["validatedToolchainDigest"]) == "" {
		t.Fatalf("validatedToolchainDigest missing")
	}

	jobDir := filepath.Join(options.MultiserviceRoot, "build_89abcdef0123456789abcdef")
	if _, err := os.Stat(filepath.Join(jobDir, "result.json")); err != nil {
		t.Fatalf("result.json: %v", err)
	}
	for _, prefix := range []string{"toolchain", "application"} {
		if _, err := os.Stat(filepath.Join(jobDir, "web", prefix, prefix+"-provenance.sig")); err != nil {
			t.Fatalf("%s signature missing: %v", prefix, err)
		}
	}
	if _, err := os.Stat(filepath.Join(jobDir, "source-work")); !os.IsNotExist(err) {
		t.Fatalf("source-work must be removed")
	}

	buildsBefore := len(runner.recorded())
	again, err := engine.buildMultiservice(context.Background(), payload)
	if err != nil {
		t.Fatalf("idempotent build: %v", err)
	}
	if !boolValue(again["idempotent"]) {
		t.Fatalf("repeated job must be idempotent")
	}
	if len(runner.recorded()) != buildsBefore {
		t.Fatalf("idempotent replay must not build again")
	}

	conflicting := loadJSONFile(t, "testdata/request-multiservice.json")
	conflicting["plan_digest"] = strings.Repeat("9", 64)
	_, err = engine.buildMultiservice(context.Background(), conflicting)
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "job_id_conflict" || contractErr.Status != 409 {
		t.Fatalf("expected job_id_conflict, got %v", err)
	}
}

func TestBuildToolchainBundleDefersActiveImages(t *testing.T) {
	engine, _, _ := newMultiserviceEngine(t)
	payload := loadJSONFile(t, "testdata/request-static.json")
	payload["activeToolchainImages"] = map[string]any{
		"web": map[string]any{"imageRef": "cloudif-toolchain/x-web:1", "imageId": "sha256:" + strings.Repeat("9", 64)},
	}
	_, err := engine.buildToolchainBundle(context.Background(), payload)
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "active_toolchain_reuse_deferred" || contractErr.Status != 409 {
		t.Fatalf("expected active_toolchain_reuse_deferred, got %v", err)
	}
}

func TestBuildToolchainBundleStatic(t *testing.T) {
	engine, options, _ := newMultiserviceEngine(t)
	payload := loadJSONFile(t, "testdata/request-static.json")
	result, err := engine.buildToolchainBundle(context.Background(), payload)
	if err != nil {
		t.Fatalf("buildToolchainBundle: %v", err)
	}
	if !boolValue(result["ok"]) || textValue(result["status"]) != "ready" {
		t.Fatalf("bundle: %v", result)
	}
	if count, _ := intValue(result["imageCount"]); count != 1 {
		t.Fatalf("imageCount: %v", result["imageCount"])
	}
	if !boolValue(result["activationRequired"]) || boolValue(result["containersChanged"]) {
		t.Fatalf("bundle effects: %v", result)
	}
	if digest := textValue(result["toolchainSetDigest"]); len(digest) != 64 {
		t.Fatalf("toolchainSetDigest: %q", digest)
	}
	if _, err := os.Stat(filepath.Join(options.MultiserviceRoot, "build_0123456789abcdef01234567", "toolchain-result.json")); err != nil {
		t.Fatalf("toolchain-result.json: %v", err)
	}
}
