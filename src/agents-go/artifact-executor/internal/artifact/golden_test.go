package artifact

import (
	"context"
	"testing"
)

// requestView renders the normalized request exactly like the Python
// validate_request() return value.
func requestView(request *Request) map[string]any {
	services := []any{}
	for _, service := range request.Services {
		services = append(services, service.json())
	}
	validations := []any{}
	for _, validation := range request.Validations {
		validations = append(validations, validation)
	}
	active := map[string]any{}
	for name, item := range request.ActiveToolchainImages {
		active[name] = item
	}
	return map[string]any{
		"job_id": request.JobID, "project_slug": request.ProjectSlug, "ref": request.Ref,
		"archive_sha256": request.ArchiveSHA256, "config_revision": request.ConfigRevision,
		"config_digest": request.ConfigDigest, "toolchain_digest": request.ToolchainDigest,
		"plan_digest": request.PlanDigest, "services": services, "toolchain": request.Toolchain,
		"toolchainValidations": validations, "environment": request.Environment,
		"activeToolchainImages": active, "trace_id": request.TraceID,
	}
}

// TestValidateRequestMatchesPythonGolden pins the normalized request (services,
// per-service toolchain validations and digests) to fixtures produced by the
// original Python module.
func TestValidateRequestMatchesPythonGolden(t *testing.T) {
	engine := newTestEngine(t, Dependencies{Clock: fixedClock(), Sleep: noSleep})
	golden := loadJSONFile(t, "testdata/golden.json")
	cases := []struct {
		key  string
		file string
	}{
		{"static", "testdata/request-static.json"},
		{"multi", "testdata/request-multiservice.json"},
	}
	for _, testCase := range cases {
		t.Run(testCase.key, func(t *testing.T) {
			payload := loadJSONFile(t, testCase.file)
			request, err := engine.validateRequest(context.Background(), payload)
			if err != nil {
				t.Fatalf("validateRequest: %v", err)
			}
			expected := golden[testCase.key].(map[string]any)["request"]
			assertSameJSON(t, "normalized request", expected, requestView(request))
		})
	}
}

// TestValidateToolchainMatchesPythonGolden compares the full validation map,
// including the material digest, against Python output.
func TestValidateToolchainMatchesPythonGolden(t *testing.T) {
	catalog, err := loadCatalog(testCatalogPath(t))
	if err != nil {
		t.Fatalf("loadCatalog: %v", err)
	}
	golden := loadJSONFile(t, "testdata/golden.json")
	expectedCases := golden["toolchainCases"].(map[string]any)
	staticBase := map[string]any{"base": map[string]any{
		"runtime": "static", "version": "default", "image": BaseImage,
	}}
	cases := []struct {
		label   string
		runtime string
		version *string
		config  map[string]any
	}{
		{"static-empty", "static", nil, map[string]any{}},
		{"static-base", "static", strPtr("default"), staticBase},
		{"static-wrong-image", "static", nil, map[string]any{"base": map[string]any{"image": "cgr.dev/chainguard/nginx:latest"}}},
		{"node24", "node", strPtr("24"), map[string]any{}},
		{"amd32", "static", nil, map[string]any{"architecture": "arm64"}},
		{"unknown-tool", "static", nil, map[string]any{"tools": []any{"ripgrep"}}},
	}
	for _, testCase := range cases {
		t.Run(testCase.label, func(t *testing.T) {
			expected, ok := expectedCases[testCase.label]
			if !ok {
				t.Fatalf("golden missing %s", testCase.label)
			}
			actual, err := validateToolchain(context.Background(), testCase.config, testCase.runtime, testCase.version, "", catalog, nil)
			if err != nil {
				t.Fatalf("validateToolchain: %v", err)
			}
			assertSameJSON(t, testCase.label, expected, actual)
		})
	}
}

// TestValidateToolchainArchiveSetDigest pins the toolchainSetDigest of the
// side-effect-free validation route.
func TestValidateToolchainArchiveSetDigest(t *testing.T) {
	golden := loadJSONFile(t, "testdata/golden.json")
	for _, testCase := range []struct{ key, file string }{
		{"static", "testdata/request-static.json"},
		{"multi", "testdata/request-multiservice.json"},
	} {
		t.Run(testCase.key, func(t *testing.T) {
			payload := loadJSONFile(t, testCase.file)
			archive := tarGz(t, map[string]string{
				"project-main/site/index.html": "<h1>ok</h1>",
			})
			engine := newTestEngine(t, Dependencies{
				Fetcher: &fakeFetcher{raw: archive},
				Clock:   fixedClock(),
				Sleep:   noSleep,
			})
			result, err := engine.validateToolchainArchive(context.Background(), payload)
			if err != nil {
				t.Fatalf("validateToolchainArchive: %v", err)
			}
			expected := golden[testCase.key].(map[string]any)
			if digest := textValue(result["toolchainSetDigest"]); digest != textValue(expected["toolchainSetDigest"]) {
				t.Fatalf("toolchainSetDigest: want %s got %s", expected["toolchainSetDigest"], digest)
			}
			assertSameJSON(t, "services", expected["validations"], result["services"])
			if ok := boolValue(result["ok"]); !ok {
				t.Fatalf("expected ok=true, blockers=%v", result["blockers"])
			}
			if sideEffectFree := boolValue(result["sideEffectFree"]); !sideEffectFree {
				t.Fatalf("validation must be side-effect free")
			}
		})
	}
}
