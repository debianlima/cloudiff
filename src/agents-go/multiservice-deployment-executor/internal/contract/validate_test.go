package contract

import (
	"encoding/json"
	"sort"
	"testing"
)

const (
	testImage    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testDigestA  = "2222222222222222222222222222222222222222222222222222222222222222"
	testDigestB  = "3333333333333333333333333333333333333333333333333333333333333333"
	testRevision = 7
)

func digest(value any) string { return DigestOf(value) }

func basePayload(t *testing.T) map[string]any {
	t.Helper()
	variables := map[string]any{"web": map[string]any{"PORT": json.Number("3000")}}
	return map[string]any{
		"deployment_id":          "dep_0123456789abcdef01234567",
		"project_slug":           "demo",
		"environment":            "homologation",
		"build_job_id":           "build_0123456789abcdef01234567",
		"deployment_plan_digest": testDigestA,
		"build_plan_digest":      testDigestB,
		"config_revision":        json.Number("7"),
		"config_digest":          testDigestA,
		"toolchain_digest":       testDigestB,
		"archive_sha256":         testDigestA,
		"variables":              variables,
		"variables_digest":       digest(variables),
		"applications": []any{map[string]any{
			"service":            "web",
			"image_id":           testImage,
			"application_digest": testDigestA,
			"port":               json.Number("3000"),
			"healthcheck":        "/health",
		}},
		"routes": []any{map[string]any{"pathPrefix": "/", "service": "web", "stripPrefix": false}},
	}
}

func TestNormalizePayloadHappyPath(t *testing.T) {
	payload := basePayload(t)
	payload["routes"] = []any{
		map[string]any{"pathPrefix": "/", "service": "web"},
		map[string]any{"pathPrefix": "/api/", "service": "web", "stripPrefix": true},
	}
	request, err := NormalizePayload(payload)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if request.DeploymentID != "dep_0123456789abcdef01234567" || request.ConfigRevision != 7 {
		t.Fatalf("unexpected request: %+v", request)
	}
	if len(request.Routes) != 2 || request.Routes[0].PathPrefix != "/api" {
		t.Fatalf("routes must be sorted by length and trimmed: %+v", request.Routes)
	}
	if request.Routes[0].PathPrefix != "/api" || !request.Routes[0].StripPrefix {
		t.Fatalf("stripPrefix lost: %+v", request.Routes[0])
	}
	if request.Variables["web"]["PORT"] != "3000" {
		t.Fatalf("variable not normalised: %+v", request.Variables)
	}
	if request.Variables["web"]["CLOUDIF_SERVICE"] != "" {
		t.Fatalf("unexpected injected variable")
	}
}

func TestNormalizePayloadErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		code   string
		status int
	}{
		{"missing", func(p map[string]any) { delete(p, "deployment_id") }, "required_field_missing", 400},
		{"deployment id", func(p map[string]any) { p["deployment_id"] = "dep_xyz" }, "invalid_deployment_id", 400},
		{"slug", func(p map[string]any) { p["project_slug"] = "Demo" }, "invalid_project_slug", 400},
		{"environment", func(p map[string]any) { p["environment"] = "staging" }, "invalid_environment", 400},
		{"build job", func(p map[string]any) { p["build_job_id"] = "build_1" }, "invalid_build_job_id", 400},
		{"digest", func(p map[string]any) { p["config_digest"] = "nope" }, "invalid_digest", 400},
		{"revision", func(p map[string]any) { p["config_revision"] = json.Number("0") }, "configuration_required", 422},
		{"applications empty", func(p map[string]any) { p["applications"] = []any{} }, "invalid_applications", 422},
		{"application type", func(p map[string]any) { p["applications"] = []any{"web"} }, "invalid_application", 422},
		{"service name", func(p map[string]any) { firstApp(p)["service"] = "Web" }, "invalid_service_name", 422},
		{"image", func(p map[string]any) { firstApp(p)["image_id"] = "sha256:abc" }, "invalid_image_id", 422},
		{"application digest", func(p map[string]any) { firstApp(p)["application_digest"] = "x" }, "invalid_application_digest", 422},
		{"port low", func(p map[string]any) { firstApp(p)["port"] = json.Number("80") }, "invalid_container_port", 422},
		{"healthcheck", func(p map[string]any) { firstApp(p)["healthcheck"] = "health" }, "invalid_healthcheck", 422},
		{"routes empty", func(p map[string]any) { p["routes"] = []any{} }, "routes_required", 422},
		{"route prefix", func(p map[string]any) { firstRoute(p)["pathPrefix"] = "api" }, "invalid_route_prefix", 422},
		{"route service", func(p map[string]any) { firstRoute(p)["service"] = "ghost" }, "route_service_not_found", 422},
		{"root route", func(p map[string]any) { firstRoute(p)["pathPrefix"] = "/api" }, "invalid_routes", 422},
		{"variables type", func(p map[string]any) { p["variables"] = []any{} }, "invalid_variables", 422},
		{"variables digest", func(p map[string]any) { p["variables_digest"] = testDigestB }, "variables_digest_mismatch", 409},
		{"variable name", func(p map[string]any) {
			v := map[string]any{"web": map[string]any{"bad-name": "x"}}
			p["variables"] = v
			p["variables_digest"] = digest(v)
		}, "invalid_variable_name", 422},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			payload := basePayload(t)
			testCase.mutate(payload)
			_, err := NormalizePayload(payload)
			typed, ok := AsError(err)
			if !ok {
				t.Fatalf("expected contract error, got %v", err)
			}
			if typed.Code != testCase.code || typed.Status != testCase.status {
				t.Fatalf("got %s/%d want %s/%d", typed.Code, typed.Status, testCase.code, testCase.status)
			}
		})
	}
}

func TestNormalizePayloadRejectsControlCharacters(t *testing.T) {
	payload := basePayload(t)
	variables := map[string]any{"web": map[string]any{"TOKEN": "a\nb"}}
	payload["variables"] = variables
	payload["variables_digest"] = digest(variables)
	_, err := NormalizePayload(payload)
	typed, ok := AsError(err)
	if !ok || typed.Code != "invalid_variable_value" || typed.Status != 422 {
		t.Fatalf("newline must be rejected with invalid_variable_value/422, got %v", err)
	}
}

func TestNormalizeDependencies(t *testing.T) {
	payload := basePayload(t)
	variables := map[string]any{"web": map[string]any{"PORT": "3000", "MONGO_PASSWORD": "secret"}}
	payload["variables"] = variables
	payload["variables_digest"] = digest(variables)
	payload["dependencies"] = []any{map[string]any{
		"kind": "mongodb", "name": "db", "service": "web", "database": "appdb", "username": "appuser",
		"persistent": true,
		"variableMap": map[string]any{
			"host": "MONGO_HOST", "port": "MONGO_PORT", "database": "MONGO_DB",
			"username": "MONGO_USER", "password": "MONGO_PASSWORD",
		},
	}}
	request, err := NormalizePayload(payload)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(request.Dependencies) != 1 || request.Dependencies[0].Name != "db" {
		t.Fatalf("dependency lost: %+v", request.Dependencies)
	}

	payload["dependencies"].([]any)[0].(map[string]any)["persistent"] = false
	_, err = NormalizePayload(payload)
	if typed, ok := AsError(err); !ok || typed.Code != "dependency_must_be_persistent" || typed.Status != 409 {
		t.Fatalf("persistent flag must be enforced, got %v", err)
	}

	payload["dependencies"].([]any)[0].(map[string]any)["persistent"] = true
	delete(payload["variables"].(map[string]any)["web"].(map[string]any), "MONGO_PASSWORD")
	payload["variables_digest"] = digest(payload["variables"])
	_, err = NormalizePayload(payload)
	typed, ok := AsError(err)
	if !ok || typed.Code != "dependency_password_missing" || typed.Status != 409 {
		t.Fatalf("password must be required, got %v", err)
	}
}

func TestPyStrAndAsInt(t *testing.T) {
	if PyStr(nil) != "" || PyStr(true) != "True" || PyStr(false) != "False" {
		t.Fatal("python truthiness mismatch")
	}
	if PyStr(json.Number("12")) != "12" || PyStrDefault(nil, "/") != "/" {
		t.Fatal("number/default mismatch")
	}
	if value, ok := AsInt(json.Number("15")); !ok || value != 15 {
		t.Fatal("json.Number int mismatch")
	}
	if value, ok := AsInt("9"); !ok || value != 9 {
		t.Fatal("string int mismatch")
	}
}

func firstApp(payload map[string]any) map[string]any {
	return payload["applications"].([]any)[0].(map[string]any)
}

func firstRoute(payload map[string]any) map[string]any {
	return payload["routes"].([]any)[0].(map[string]any)
}

func TestRequiredFieldsAreSorted(t *testing.T) {
	payload := map[string]any{}
	_, err := NormalizePayload(payload)
	typed, ok := AsError(err)
	if !ok {
		t.Fatalf("expected error, got %v", err)
	}
	detail, ok := typed.Detail.(map[string]any)
	if !ok {
		t.Fatalf("expected detail map, got %T", typed.Detail)
	}
	missing := detail["missing"].([]string)
	if !sort.StringsAreSorted(missing) {
		t.Fatalf("missing list must be sorted: %v", missing)
	}
	if len(missing) != len(normalizeRequired) {
		t.Fatalf("unexpected missing count: %d", len(missing))
	}
}

// TestRouteJSONUsesWireNames pins the camelCase route shape the reference
// serialises. The deploy response and the stored routes blob are both read back
// by publication bridges, which look for "pathPrefix".
func TestRouteJSONUsesWireNames(t *testing.T) {
	raw, err := json.Marshal(Route{PathPrefix: "/api", Service: "web", StripPrefix: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `{"pathPrefix":"/api","service":"web","stripPrefix":true}` {
		t.Fatalf("route JSON = %s", raw)
	}
}
