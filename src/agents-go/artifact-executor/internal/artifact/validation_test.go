package artifact

import (
	"errors"
	"strings"
	"testing"
)

func TestSafeRelRules(t *testing.T) {
	cases := []struct {
		name     string
		input    any
		want     string
		wantCode string
	}{
		{"dot is accepted", ".", ".", ""},
		{"empty defaults to dot", "", ".", ""},
		{"simple path", "site", "site", ""},
		{"nested path", "web/dist", "web/dist", ""},
		{"leading slash trimmed", "/site/", "site", ""},
		{"windows separator", `web\dist`, "web/dist", ""},
		{"dot prefix is a normal name", "..foo", "..foo", ""},
		{"traversal", "../etc", "", "unsafe_path"},
		{"embedded traversal", "web/../../etc", "", "unsafe_path"},
		{"absolute escape", "/etc/passwd", "etc/passwd", ""},
		{"git root", ".git/config", "", "protected_path"},
		{"ignored component", "web/node_modules/x.js", "", "protected_path"},
		{"env file", "web/.env", "", "protected_path"},
		{"private key", "deploy/key.pem", "", "protected_path"},
		{"too long", strings.Repeat("a", 241), "", "invalid_path"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := safeRel(testCase.input, "field", true)
			if testCase.wantCode == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != testCase.want {
					t.Fatalf("got %q want %q", got, testCase.want)
				}
				return
			}
			var contractErr *Error
			if !errors.As(err, &contractErr) || contractErr.Code != testCase.wantCode {
				t.Fatalf("got %v want code %s", err, testCase.wantCode)
			}
		})
	}
}

func TestNormalizeCommandRules(t *testing.T) {
	command, err := normalizeCommand([]any{"npm", "run", "build"}, "services.0.build")
	if err != nil {
		t.Fatalf("valid command: %v", err)
	}
	if strings.Join(command, " ") != "npm run build" {
		t.Fatalf("command: %v", command)
	}
	if value, err := normalizeCommand(nil, "f"); err != nil || value != nil {
		t.Fatalf("nil command: %v %v", value, err)
	}
	if value, err := normalizeCommand("", "f"); err != nil || value != nil {
		t.Fatalf("empty command: %v %v", value, err)
	}
	for _, invalid := range []any{
		"npm run build",
		[]any{},
		[]any{1},
		[]any{strings.Repeat("x", 513)},
		[]any{"npm", "--token=supersecret"},
		[]any{"curl", "https://user:" + "pass@example"},
	} {
		if _, err := normalizeCommand(invalid, "f"); err == nil {
			t.Fatalf("expected invalid_command for %v", invalid)
		}
	}
	tooMany := make([]any, 33)
	for index := range tooMany {
		tooMany[index] = "x"
	}
	if _, err := normalizeCommand(tooMany, "f"); err == nil {
		t.Fatalf("command with 33 items must fail")
	}
}

func TestSanitizeRedactsAndCaps(t *testing.T) {
	input := "Authorization: Bearer abc123 token=deadbeef password: hunter2 api_key=xyz secret: s3cr3t"
	output := sanitize(input)
	for _, marker := range []string{"Bearer abc123", "deadbeef", "hunter2", "xyz", "s3cr3t"} {
		if strings.Contains(output, marker) {
			t.Fatalf("secret %q survived sanitize: %s", marker, output)
		}
	}
	if strings.Count(output, "[redacted]") != 5 {
		t.Fatalf("expected five redactions: %s", output)
	}
	long := strings.Repeat("á", 25000)
	if length := len([]rune(sanitize(long))); length != maxLogChars {
		t.Fatalf("truncate to runes: %d", length)
	}
}

func TestCanonicalDigestIsStable(t *testing.T) {
	left := map[string]any{"b": []any{1, "x"}, "a": map[string]any{"z": true}}
	right := map[string]any{"a": map[string]any{"z": true}, "b": []any{1, "x"}}
	if canonicalString(t, left) != canonicalString(t, right) {
		t.Fatalf("canonical form must ignore map order")
	}
	first, err := digestJSON(left)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	second, _ := digestJSON(right)
	if first != second {
		t.Fatalf("digest mismatch: %s %s", first, second)
	}
}

func TestValidateRequestErrorCodes(t *testing.T) {
	engine := newTestEngine(t, Dependencies{Clock: fixedClock(), Sleep: noSleep})
	base := loadJSONFile(t, "testdata/request-static.json")

	assertError := func(t *testing.T, payload map[string]any, code string, status int) {
		t.Helper()
		_, err := engine.validateRequest(t.Context(), payload)
		var contractErr *Error
		if !errors.As(err, &contractErr) {
			t.Fatalf("expected ArtifactError %s, got %v", code, err)
		}
		if contractErr.Code != code || contractErr.Status != status {
			t.Fatalf("got %s/%d want %s/%d", contractErr.Code, contractErr.Status, code, status)
		}
	}

	clone := func() map[string]any {
		copied := map[string]any{}
		for key, value := range base {
			copied[key] = value
		}
		return copied
	}

	t.Run("missing field", func(t *testing.T) {
		payload := clone()
		delete(payload, "plan_digest")
		assertError(t, payload, "required_field_missing", 400)
	})
	t.Run("slug", func(t *testing.T) {
		payload := clone()
		payload["project_slug"] = "Bad Slug"
		assertError(t, payload, "invalid_project_slug", 400)
	})
	t.Run("ref", func(t *testing.T) {
		payload := clone()
		payload["ref"] = "../etc"
		assertError(t, payload, "invalid_ref", 400)
	})
	t.Run("digest", func(t *testing.T) {
		payload := clone()
		payload["archive_sha256"] = "nothex"
		assertError(t, payload, "invalid_digest", 400)
	})
	t.Run("job identity", func(t *testing.T) {
		payload := clone()
		payload["job_id"] = "build_short"
		assertError(t, payload, "invalid_job_identity", 400)
	})
	t.Run("revision", func(t *testing.T) {
		payload := clone()
		payload["config_revision"] = 0
		assertError(t, payload, "configuration_required", 422)
	})
	t.Run("services", func(t *testing.T) {
		payload := clone()
		payload["services"] = []any{}
		assertError(t, payload, "invalid_services", 422)
	})
	t.Run("environment", func(t *testing.T) {
		payload := clone()
		payload["environment"] = "staging"
		assertError(t, payload, "invalid_environment", 400)
	})
	t.Run("unsafe path", func(t *testing.T) {
		payload := clone()
		payload["services"] = []any{map[string]any{"name": "web", "runtime": "static", "path": "../escape"}}
		assertError(t, payload, "unsafe_path", 422)
	})
	t.Run("command secret", func(t *testing.T) {
		payload := clone()
		payload["services"] = []any{map[string]any{
			"name": "web", "runtime": "static", "path": "site", "publish": "public",
			"build": []any{"npm", "run", "build", "--token=supersecretvalue"},
		}}
		assertError(t, payload, "secret_value_not_allowed", 422)
	})
	t.Run("php blocked", func(t *testing.T) {
		payload := clone()
		payload["services"] = []any{map[string]any{"name": "web", "runtime": "php", "path": "site", "publish": "public"}}
		assertError(t, payload, "runtime_policy_blocked", 422)
	})
	t.Run("unknown active image", func(t *testing.T) {
		payload := clone()
		payload["activeToolchainImages"] = map[string]any{"ghost": map[string]any{}}
		assertError(t, payload, "unknown_active_toolchain_service", 400)
	})
}

func TestServiceEffectiveEnvironment(t *testing.T) {
	payload := loadJSONFile(t, "testdata/request-multiservice.json")
	engine := newTestEngine(t, Dependencies{Clock: fixedClock(), Sleep: noSleep})
	request, err := engine.validateRequest(t.Context(), payload)
	if err != nil {
		t.Fatalf("validateRequest: %v", err)
	}
	contract, err := serviceEffectiveEnvironment(request, "web")
	if err != nil {
		t.Fatalf("effective environment: %v", err)
	}
	public := contract["publicBuildEnvironment"].(map[string]any)
	if textValue(public["DEBUG"]) != "false" || textValue(public["API_URL"]) != "https://api.example" {
		t.Fatalf("public build env: %v", public)
	}
	secrets := contract["secretRuntimeReferences"].(map[string]any)
	if textValue(secrets["DB"]) != "vault://kv/cloudiff/db" {
		t.Fatalf("secret references: %v", secrets)
	}
	if boolValue(contract["secretValuesIncluded"]) {
		t.Fatalf("secretValuesIncluded must be false")
	}

	missing := loadJSONFile(t, "testdata/request-multiservice.json")
	delete(missing, "effectiveEnvironment")
	request, err = engine.validateRequest(t.Context(), missing)
	if err != nil {
		t.Fatalf("validateRequest without env: %v", err)
	}
	if _, err := serviceEffectiveEnvironment(request, "web"); err == nil {
		t.Fatalf("missing effectiveEnvironment must fail")
	}

	leaky := loadJSONFile(t, "testdata/request-multiservice.json")
	leaky["effectiveEnvironment"].(map[string]any)["secretBuildReferences"] = map[string]any{
		"web": map[string]any{"BUILD_TOKEN": "vault://kv/cloudiff/build"},
	}
	request, err = engine.validateRequest(t.Context(), leaky)
	if err != nil {
		t.Fatalf("validateRequest leaky: %v", err)
	}
	_, err = serviceEffectiveEnvironment(request, "web")
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "build_secret_injection_unavailable" {
		t.Fatalf("expected build_secret_injection_unavailable, got %v", err)
	}
}
