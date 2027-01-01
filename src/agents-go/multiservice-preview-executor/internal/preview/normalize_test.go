package preview_test

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
)

func repeat(char string, count int) string { return strings.Repeat(char, count) }

func validPayload() map[string]any {
	return map[string]any{
		"preview_id":      "pv_" + repeat("1", 24),
		"project_slug":    "project-a",
		"build_job_id":    "build_" + repeat("2", 24),
		"plan_digest":     repeat("3", 64),
		"config_revision": 1,
		"archive_sha256":  repeat("4", 64),
		"applications": []any{
			map[string]any{
				"service":            "web",
				"image_id":           "sha256:" + repeat("5", 64),
				"application_digest": repeat("6", 64),
				"port":               8080,
				"healthcheck":        "/",
			},
			map[string]any{
				"service":            "api",
				"image_id":           "sha256:" + repeat("7", 64),
				"application_digest": repeat("8", 64),
				"port":               3000,
				"healthcheck":        "/health",
			},
		},
		"routes": []any{
			map[string]any{"pathPrefix": "/api", "service": "api", "stripPrefix": true},
			map[string]any{"pathPrefix": "/", "service": "web", "stripPrefix": false},
		},
		"ttl_seconds": 900,
	}
}

func requireContractError(t *testing.T, err error, code string, status int) *contract.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected contract error %q, got nil", code)
	}
	var contractErr *contract.Error
	if !errors.As(err, &contractErr) {
		t.Fatalf("expected contract error %q, got %T: %v", code, err, err)
	}
	if contractErr.Code != code {
		t.Fatalf("expected code %q, got %q (%v)", code, contractErr.Code, err)
	}
	if contractErr.Status != status {
		t.Fatalf("expected status %d, got %d", status, contractErr.Status)
	}
	return contractErr
}

func TestNormalizeAcceptsValidPayload(t *testing.T) {
	request, err := preview.Normalize(validPayload())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(request.Applications) != 2 {
		t.Fatalf("expected 2 applications, got %d", len(request.Applications))
	}
	if request.Applications[0].Service != "web" || request.Applications[0].Healthcheck != "/" {
		t.Fatalf("unexpected first application: %+v", request.Applications[0])
	}
	if request.Routes[0].PathPrefix != "/api" || !request.Routes[0].StripPrefix {
		t.Fatalf("routes were not sorted by prefix length: %+v", request.Routes)
	}
	if request.TTLSeconds != 900 {
		t.Fatalf("expected ttl 900, got %d", request.TTLSeconds)
	}
}

func TestNormalizeLowercasesDigestsAndAcceptsNumericStrings(t *testing.T) {
	payload := validPayload()
	payload["plan_digest"] = repeat("A", 64)
	payload["archive_sha256"] = repeat("B", 64)
	payload["applications"].([]any)[0].(map[string]any)["application_digest"] = repeat("C", 64)
	payload["ttl_seconds"] = "900"
	payload["config_revision"] = "2"
	request, err := preview.Normalize(payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if request.PlanDigest != repeat("a", 64) || request.ArchiveSHA256 != repeat("b", 64) {
		t.Fatalf("digests were not lowercased: %q %q", request.PlanDigest, request.ArchiveSHA256)
	}
	if request.Applications[0].ApplicationDigest != repeat("c", 64) {
		t.Fatalf("application digest was not lowercased")
	}
	if request.ConfigRevision != 2 || request.TTLSeconds != 900 {
		t.Fatalf("numeric strings were not accepted: revision=%d ttl=%d", request.ConfigRevision, request.TTLSeconds)
	}
}

func TestNormalizeAcceptsServiceBounds(t *testing.T) {
	for _, count := range []int{1, 16} {
		payload := validPayload()
		applications := make([]any, 0, count)
		for index := 0; index < count; index++ {
			name := "svc-" + strconv.Itoa(index)
			if index == 0 {
				name = "web"
			}
			if index == 1 {
				name = "api"
			}
			applications = append(applications, map[string]any{
				"service":            name,
				"image_id":           "sha256:" + repeat("a", 64),
				"application_digest": repeat("b", 64),
				"port":               8080,
				"healthcheck":        "/",
			})
		}
		payload["applications"] = applications
		if count == 1 {
			payload["routes"] = []any{map[string]any{"pathPrefix": "/", "service": "web"}}
		}
		request, err := preview.Normalize(payload)
		if err != nil {
			t.Fatalf("count %d: unexpected error: %v", count, err)
		}
		if len(request.Applications) != count {
			t.Fatalf("count %d: got %d applications", count, len(request.Applications))
		}
	}

	payload := validPayload()
	applications := make([]any, 0, 17)
	for index := 0; index < 17; index++ {
		applications = append(applications, map[string]any{
			"service":            "svc-" + strconv.Itoa(index),
			"image_id":           "sha256:" + repeat("a", 64),
			"application_digest": repeat("b", 64),
			"port":               8080,
			"healthcheck":        "/",
		})
	}
	payload["applications"] = applications
	_, err := preview.Normalize(payload)
	requireContractError(t, err, "invalid_applications", 422)
}

func TestNormalizeRejectsInvalidPayloads(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		status int
		mutate func(map[string]any)
	}{
		{"missing field", "required_field_missing", 400, func(p map[string]any) { delete(p, "ttl_seconds") }},
		{"preview id", "invalid_preview_id", 400, func(p map[string]any) { p["preview_id"] = "pv_short" }},
		{"project slug", "invalid_project_slug", 400, func(p map[string]any) { p["project_slug"] = "Project_A" }},
		{"build job", "invalid_build_job_id", 400, func(p map[string]any) { p["build_job_id"] = "job_1" }},
		{"plan digest", "invalid_digest", 400, func(p map[string]any) { p["plan_digest"] = "zz" }},
		{"archive digest", "invalid_digest", 400, func(p map[string]any) { p["archive_sha256"] = repeat("q", 64) }},
		{"revision zero", "configuration_required", 422, func(p map[string]any) { p["config_revision"] = 0 }},
		{"revision not numeric", "invalid_config_revision", 400, func(p map[string]any) { p["config_revision"] = "abc" }},
		{"ttl low", "invalid_ttl", 400, func(p map[string]any) { p["ttl_seconds"] = 299 }},
		{"ttl high", "invalid_ttl", 400, func(p map[string]any) { p["ttl_seconds"] = 7201 }},
		{"applications empty", "invalid_applications", 422, func(p map[string]any) { p["applications"] = []any{} }},
		{"application not object", "invalid_application", 422, func(p map[string]any) { p["applications"] = []any{"web"} }},
		{"duplicate service", "invalid_service_name", 422, func(p map[string]any) {
			p["applications"].([]any)[1].(map[string]any)["service"] = "web"
		}},
		{"service name", "invalid_service_name", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["service"] = "Web"
		}},
		{"mutable image", "invalid_image_id", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["image_id"] = "cloudif/app:latest"
		}},
		{"application digest", "invalid_application_digest", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["application_digest"] = "x"
		}},
		{"port low", "invalid_container_port", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["port"] = 80
		}},
		{"port high", "invalid_container_port", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["port"] = 70000
		}},
		{"healthcheck traversal", "invalid_healthcheck", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["healthcheck"] = "/../admin"
		}},
		{"healthcheck relative", "invalid_healthcheck", 422, func(p map[string]any) {
			p["applications"].([]any)[0].(map[string]any)["healthcheck"] = "health"
		}},
		{"routes empty", "routes_required", 422, func(p map[string]any) { p["routes"] = []any{} }},
		{"route not object", "invalid_route", 422, func(p map[string]any) { p["routes"] = []any{"/"} }},
		{"route prefix relative", "invalid_route_prefix", 422, func(p map[string]any) {
			p["routes"].([]any)[0].(map[string]any)["pathPrefix"] = "api"
		}},
		{"route prefix double slash", "invalid_route_prefix", 422, func(p map[string]any) {
			p["routes"].([]any)[0].(map[string]any)["pathPrefix"] = "/api//v1"
		}},
		{"route prefix traversal", "invalid_route_prefix", 422, func(p map[string]any) {
			p["routes"].([]any)[0].(map[string]any)["pathPrefix"] = "/../api"
		}},
		{"route unknown service", "route_service_not_found", 422, func(p map[string]any) {
			p["routes"].([]any)[0].(map[string]any)["service"] = "ghost"
		}},
		{"route duplicate", "duplicate_route", 422, func(p map[string]any) {
			p["routes"] = []any{
				map[string]any{"pathPrefix": "/", "service": "web"},
				map[string]any{"pathPrefix": "/", "service": "api"},
			}
		}},
		{"route root missing", "root_route_required", 422, func(p map[string]any) {
			p["routes"] = []any{map[string]any{"pathPrefix": "/api", "service": "api", "stripPrefix": true}}
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			payload := validPayload()
			testCase.mutate(payload)
			_, err := preview.Normalize(payload)
			requireContractError(t, err, testCase.code, testCase.status)
		})
	}
}

func TestNormalizeRejectsNonObjectPayload(t *testing.T) {
	_, err := preview.Normalize([]any{})
	requireContractError(t, err, "invalid_request", 400)
}

func TestNormalizeReportsMissingFieldsSorted(t *testing.T) {
	payload := validPayload()
	delete(payload, "ttl_seconds")
	delete(payload, "plan_digest")
	_, err := preview.Normalize(payload)
	contractErr := requireContractError(t, err, "required_field_missing", 400)
	detail, ok := contractErr.Detail.(map[string]any)
	if !ok {
		t.Fatalf("unexpected detail type %T", contractErr.Detail)
	}
	missing, ok := detail["missing"].([]string)
	if !ok || len(missing) != 2 || missing[0] != "plan_digest" || missing[1] != "ttl_seconds" {
		t.Fatalf("unexpected missing list: %#v", detail["missing"])
	}
	if contractErr.Dict()["documentation"] != "multiservice-preview-v1" {
		t.Fatalf("error envelope lost documentation field")
	}
}

func TestNormalizeAcceptsBoundaryTTL(t *testing.T) {
	for _, ttl := range []int{300, 7200} {
		payload := validPayload()
		payload["ttl_seconds"] = ttl
		if _, err := preview.Normalize(payload); err != nil {
			t.Fatalf("ttl %d: unexpected error: %v", ttl, err)
		}
	}
}

func TestNormalizeIgnoresUnknownFields(t *testing.T) {
	payload := validPayload()
	payload["runtime_variables"] = map[string]any{"web": map[string]any{"A": "B"}}
	payload["generated_secrets"] = map[string]any{}
	if _, err := preview.Normalize(payload); err != nil {
		t.Fatalf("unknown fields must be ignored: %v", err)
	}
}

func TestNormalizeRejectsFractionalNumbers(t *testing.T) {
	cases := []struct {
		name   string
		key    string
		value  json.Number
		code   string
		status int
	}{
		{"config revision", "config_revision", json.Number("1.5"), "invalid_config_revision", 400},
		{"ttl seconds", "ttl_seconds", json.Number("900.5"), "invalid_ttl", 400},
		{"container port", "port", json.Number("8080.5"), "invalid_container_port", 422},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			payload := validPayload()
			if testCase.key == "port" {
				payload["applications"].([]any)[0].(map[string]any)["port"] = testCase.value
			} else {
				payload[testCase.key] = testCase.value
			}
			_, err := preview.Normalize(payload)
			requireContractError(t, err, testCase.code, testCase.status)
		})
	}
}

func TestNormalizeAppliesLegacyDefaults(t *testing.T) {
	payload := validPayload()
	app := payload["applications"].([]any)[0].(map[string]any)
	delete(app, "healthcheck")
	for _, raw := range payload["routes"].([]any) {
		route := raw.(map[string]any)
		if route["pathPrefix"] == "/api" {
			delete(route, "stripPrefix")
		}
	}

	request, err := preview.Normalize(payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if request.Applications[0].Healthcheck != "/" {
		t.Fatalf("healthcheck default must be /, got %q", request.Applications[0].Healthcheck)
	}
	if request.Routes[0].PathPrefix != "/api" || request.Routes[0].StripPrefix {
		t.Fatalf("stripPrefix must default to false: %+v", request.Routes[0])
	}
	if request.Routes[1].PathPrefix != "/" {
		t.Fatalf("root route must sort last: %+v", request.Routes)
	}
}

// CONTRACT §9.7 also holds for callers that decode JSON without UseNumber and
// hand Normalize plain float64 values: fractional numbers are rejected instead
// of truncated; integral values keep working.
func TestNormalizeRejectsFractionalFloatsFromProgrammaticCallers(t *testing.T) {
	payload := validPayload()
	payload["config_revision"] = 1.5
	_, err := preview.Normalize(payload)
	requireContractError(t, err, "invalid_config_revision", 400)

	payload = validPayload()
	payload["applications"].([]any)[0].(map[string]any)["port"] = 8080.5
	_, err = preview.Normalize(payload)
	requireContractError(t, err, "invalid_container_port", 422)

	payload = validPayload()
	payload["ttl_seconds"] = 900.0
	request, err := preview.Normalize(payload)
	if err != nil {
		t.Fatalf("integral float64 rejected: %v", err)
	}
	if request.TTLSeconds != 900 {
		t.Fatalf("ttl_seconds = %d, want 900", request.TTLSeconds)
	}
}
