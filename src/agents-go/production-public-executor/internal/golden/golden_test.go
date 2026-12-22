package golden

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const slug = "atalhos-cloudif-iff1860746"

func writeCapture(t *testing.T, dir, name string, code int, body string, headers map[string]string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".code"), []byte(fmt.Sprintf("%d\n", code)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".body"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if headers == nil {
		headers = map[string]string{}
	}
	var b strings.Builder
	b.WriteString("HTTP/1.1 status\r\n")
	for k, v := range headers {
		b.WriteString(k + ": " + v + "\r\n")
	}
	b.WriteString("\r\n")
	if err := os.WriteFile(filepath.Join(dir, name+".hdr"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func jsonHeaders(body string, goImpl bool) map[string]string {
	h := map[string]string{
		"Content-Type":   "application/json",
		"Cache-Control":  "no-store",
		"Content-Length": fmt.Sprintf("%d", len(body)),
	}
	if goImpl {
		h["X-Request-Id"] = "0123456789abcdef0123456789abcdef"
	}
	return h
}

func statusBody(t *testing.T, withCurrent bool) string {
	t.Helper()
	pub := "https://cloudiff.duckdns.org/production/" + slug + "/"
	if !withCurrent {
		return `{"ok":true,"project_slug":"` + slug + `","current":null,"history":[],"public_url":"` + pub + `","public_traffic":false,"secrets_exposed":false}`
	}
	result := `{"ok":true}`
	cur := `{"id":2,"execution_id":"prd_` + strings.Repeat("b", 24) +
		`","image_id":"sha256:` + strings.Repeat("a", 64) +
		`","container_name":"cloudif-prod-public-bbbbbbbbbbbb","status":"active","created_at":1760000000,"previous_release_id":1,"body_sha256":"deadbeef","result_json":` + quoteJSON(result) + `}`
	hist := `[{"id":2,"execution_id":"prd_` + strings.Repeat("b", 24) +
		`","image_id":"sha256:` + strings.Repeat("a", 64) +
		`","container_name":"cloudif-prod-public-bbbbbbbbbbbb","status":"active","created_at":1760000000,"previous_release_id":1,"body_sha256":"deadbeef"}]`
	return `{"ok":true,"project_slug":"` + slug + `","current":` + cur + `,"history":` + hist + `,"public_url":"` + pub + `","public_traffic":true,"secrets_exposed":false}`
}

func quoteJSON(s string) string {
	return `"{\"ok\":true}"`
}

func buildPythonCapture(t *testing.T, dir string) {
	t.Helper()
	jh := func(body string) map[string]string { return jsonHeaders(body, false) }
	health := `{"ok":true,"service":"production-public-executor"}`
	writeCapture(t, dir, "health", 200, health, jh(health))
	unauth := `{"ok":false,"error":"unauthorized"}`
	writeCapture(t, dir, "healthz", 401, unauth, jh(unauth))
	writeCapture(t, dir, "readyz", 401, unauth, jh(unauth))
	writeCapture(t, dir, "metrics", 401, unauth, jh(unauth))
	status := statusBody(t, false)
	writeCapture(t, dir, "status", 200, status, jh(status))
	writeCapture(t, dir, "status_noauth", 401, unauth, jh(unauth))
	nf := `{"ok":false,"error":"not_found"}`
	writeCapture(t, dir, "status_query", 404, nf, jh(nf))
	writeCapture(t, dir, "unknown", 404, nf, jh(nf))
	writeCapture(t, dir, "method", 501, "<html><body>Unsupported method</body></html>", map[string]string{"Content-Type": "text/html"})
	badJSON := `{"ok":false,"error":"Expecting value: line 1 column 1 (char 0)"}`
	writeCapture(t, dir, "bad_json", 400, badJSON, jh(badJSON))
	for _, c := range []struct{ name, err string }{
		{"extra_key", "invalid_request"},
		{"bad_slug", "invalid_request"},
		{"bad_exec", "invalid_execution_id"},
		{"bad_image", "invalid_image_id"},
		{"rollback_none", "previous_missing"},
	} {
		body := `{"ok":false,"error":"` + c.err + `"}`
		writeCapture(t, dir, c.name, 400, body, jh(body))
	}
}

func buildGoCapture(t *testing.T, dir string) {
	t.Helper()
	jh := func(body string) map[string]string { return jsonHeaders(body, true) }
	health := `{"ok":true,"service":"production-public-executor"}`
	writeCapture(t, dir, "health", 200, health, jh(health))
	writeCapture(t, dir, "healthz", 200, health, jh(health))
	ready := `{"ok":true,"ready":true,"service":"production-public-executor"}`
	writeCapture(t, dir, "readyz", 200, ready, jh(ready))
	metrics := "# HELP cloudiff_production_public_requests_total x\ncloudiff_production_public_build_info{version=\"0.1.0\"} 1\n"
	writeCapture(t, dir, "metrics", 200, metrics, map[string]string{
		"Content-Type": "text/plain; version=0.0.4; charset=utf-8", "Cache-Control": "no-store", "X-Request-Id": "id",
	})
	status := statusBody(t, true)
	writeCapture(t, dir, "status", 200, status, jh(status))
	unauth := `{"ok":false,"error":"unauthorized"}`
	writeCapture(t, dir, "status_noauth", 401, unauth, jh(unauth))
	nf := `{"ok":false,"error":"not_found"}`
	writeCapture(t, dir, "status_query", 404, nf, jh(nf))
	writeCapture(t, dir, "unknown", 404, nf, jh(nf))
	method := `{"ok":false,"error":"method_not_allowed"}`
	writeCapture(t, dir, "method", 405, method, jh(method))
	badJSON := `{"ok":false,"error":"invalid_json"}`
	writeCapture(t, dir, "bad_json", 400, badJSON, jh(badJSON))
	for _, c := range []struct{ name, err string }{
		{"extra_key", "invalid_request"},
		{"bad_slug", "invalid_request"},
		{"bad_exec", "invalid_execution_id"},
		{"bad_image", "invalid_image_id"},
		{"rollback_none", "previous_missing"},
	} {
		body := `{"ok":false,"error":"` + c.err + `"}`
		writeCapture(t, dir, c.name, 400, body, jh(body))
	}
}

func TestVerifyPythonCapturePasses(t *testing.T) {
	dir := t.TempDir()
	buildPythonCapture(t, dir)
	rep, err := VerifyDir(dir, ModePython)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed() {
		t.Fatalf("python fixture failed: %+v", rep.Failures())
	}
	if len(rep.Checks) < len(Names) {
		t.Fatalf("expected at least one check per capture, got %d", len(rep.Checks))
	}
}

func TestVerifyGoCapturePasses(t *testing.T) {
	dir := t.TempDir()
	buildGoCapture(t, dir)
	rep, err := VerifyDir(dir, ModeGo)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed() {
		t.Fatalf("go fixture failed: %+v", rep.Failures())
	}
}

func TestVerifyDetectsContractViolations(t *testing.T) {
	cases := []struct {
		name     string
		capture  Capture
		mode     string
		wantFail string
	}{
		{
			name: "health wrong body in go",
			capture: Capture{Name: "health", Code: 200, Body: []byte(`{"ok":true}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store"}},
			mode: ModeGo, wantFail: "health.body",
		},
		{
			name: "missing x-request-id in go",
			capture: Capture{Name: "health", Code: 200, Body: []byte(`{"ok":true,"service":"production-public-executor"}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store"}},
			mode: ModeGo, wantFail: "health.x-request-id",
		},
		{
			name: "python additive endpoint accidentally present",
			capture: Capture{Name: "healthz", Code: 200, Body: []byte(`{"ok":true,"service":"production-public-executor"}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store"}},
			mode: ModePython, wantFail: "healthz.status",
		},
		{
			name: "python method code mismatch",
			capture: Capture{Name: "method", Code: 405, Body: []byte(`{"ok":false,"error":"method_not_allowed"}`),
				Header: map[string]string{}},
			mode: ModePython, wantFail: "method.status",
		},
		{
			name: "go invalid json code",
			capture: Capture{Name: "bad_json", Code: 400, Body: []byte(`{"ok":false,"error":"Expecting value"}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store", "x-request-id": "x"}},
			mode: ModeGo, wantFail: "bad_json.error",
		},
		{
			name: "status extra key",
			capture: Capture{Name: "status", Code: 200,
				Body:   []byte(`{"ok":true,"project_slug":"` + slug + `","current":null,"history":[],"public_url":"u","public_traffic":false,"secrets_exposed":false,"extra":1}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store", "x-request-id": "x"}},
			mode: ModeGo, wantFail: "status.keys",
		},
		{
			name: "history entry with result_json",
			capture: Capture{Name: "status", Code: 200,
				Body:   []byte(`{"ok":true,"project_slug":"` + slug + `","current":null,"history":[{"id":1,"execution_id":"prd_x","image_id":"sha256:x","container_name":"c","status":"active","created_at":1,"previous_release_id":null,"body_sha256":"b","result_json":""}],"public_url":"u","public_traffic":false,"secrets_exposed":false}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store", "x-request-id": "x"}},
			mode: ModeGo, wantFail: "status.history[0].result_json",
		},
		{
			name: "content-length mismatch",
			capture: Capture{Name: "health", Code: 200, Body: []byte(`{"ok":true,"service":"production-public-executor"}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store", "content-length": "1", "x-request-id": "x"}},
			mode: ModeGo, wantFail: "health.content-length",
		},
		{
			name: "wrong unauthorized error",
			capture: Capture{Name: "status_noauth", Code: 401, Body: []byte(`{"ok":false,"error":"forbidden"}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store"}},
			mode: ModePython, wantFail: "status_noauth.error",
		},
		{
			name: "rollback none code",
			capture: Capture{Name: "rollback_none", Code: 400, Body: []byte(`{"ok":false,"error":"invalid_request"}`),
				Header: map[string]string{"content-type": "application/json", "cache-control": "no-store"}},
			mode: ModePython, wantFail: "rollback_none.error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checks := VerifyCapture(&tc.capture, tc.mode)
			found := false
			for _, c := range checks {
				if c.Name == tc.wantFail {
					found = true
					if c.Passed {
						t.Fatalf("%s unexpectedly passed", tc.wantFail)
					}
				}
			}
			if !found {
				t.Fatalf("missing check %q in %+v", tc.wantFail, checks)
			}
		})
	}
}

func TestVerifyDirReportsMissingFiles(t *testing.T) {
	rep, err := VerifyDir(t.TempDir(), ModePython)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed() {
		t.Fatal("empty capture directory must fail")
	}
	if len(rep.Failures()) != len(Names) {
		t.Fatalf("expected %d missing-file failures, got %d", len(Names), len(rep.Failures()))
	}
}

func TestVerifyDirRejectsUnknownMode(t *testing.T) {
	if _, err := VerifyDir(t.TempDir(), "ruby"); err == nil {
		t.Fatal("expected error for unknown mode")
	}
}

func TestLoadRejectsBadCode(t *testing.T) {
	dir := t.TempDir()
	writeCapture(t, dir, "health", 200, "x", nil)
	if err := os.WriteFile(filepath.Join(dir, "health.code"), []byte("oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, "health"); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestParseHeadersHandlesCRLFAndRepeatedValues(t *testing.T) {
	h := parseHeaders("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nSet-Cookie: a=1\r\nSet-Cookie: b=2\r\n\r\n")
	if h["content-type"] != "application/json" {
		t.Fatalf("content-type = %q", h["content-type"])
	}
	if h["set-cookie"] != "a=1, b=2" {
		t.Fatalf("set-cookie = %q", h["set-cookie"])
	}
}
