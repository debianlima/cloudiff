package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/taiga-reconciler/internal/django"
	"cloudiff.local/agents/taiga-reconciler/internal/py"
	"cloudiff.local/agents/taiga-reconciler/internal/reconciler"
)

type runnerCall struct {
	op      django.Operation
	stdin   string
	timeout time.Duration
}

type recordingRunner struct {
	calls []runnerCall
	fn    func(op django.Operation, stdin []byte, timeout time.Duration) (django.Result, error)
}

func (r *recordingRunner) Run(ctx context.Context, op django.Operation, stdin []byte, timeout time.Duration) (django.Result, error) {
	r.calls = append(r.calls, runnerCall{op: op, stdin: string(stdin), timeout: timeout})
	return r.fn(op, stdin, timeout)
}

func okRunner() *recordingRunner {
	return &recordingRunner{fn: func(op django.Operation, stdin []byte, _ time.Duration) (django.Result, error) {
		return django.Result{Stdout: []byte(fmt.Sprintf("{\"ok\": true, \"op\": %q}\n", op))}, nil
	}}
}

func newHandler(runner django.Runner, token string) http.Handler {
	return New(reconciler.New(runner, reconciler.DefaultTimeouts()), token)
}

func request(h http.Handler, method, target, bearer string, body []byte) *httptest.ResponseRecorder {
	return requestCL(h, method, target, bearer, body, -2)
}

// requestCL: contentLength == -2 keeps the natural length (0 for nil body),
// -1 simulates a request without Content-Length (chunked / unknown).
func requestCL(h http.Handler, method, target, bearer string, body []byte, contentLength int64) *httptest.ResponseRecorder {
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, target, bytes.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	if contentLength != -2 {
		r.ContentLength = contentLength
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	v, err := py.DecodeJSON(w.Body.Bytes())
	if err != nil {
		t.Fatalf("response is not valid json: %v (body=%q)", err, w.Body.String())
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("response is not an object: %#v", v)
	}
	return m
}

func expectError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d (body=%s)", w.Code, status, w.Body.String())
	}
	body := decodeBody(t, w)
	if body["ok"] != false || body["error"] != code {
		t.Fatalf("body = %#v, want ok=false error=%q", body, code)
	}
}

func expectOK(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d (body=%s)", w.Code, status, w.Body.String())
	}
	body := decodeBody(t, w)
	if body["ok"] != true {
		t.Fatalf("body = %#v, want ok=true", body)
	}
	return body
}

func paddedJSON(base string, size int) []byte {
	b := []byte(base)
	if len(b) >= size {
		return b
	}
	return append(b, bytes.Repeat([]byte(" "), size-len(b))...)
}

const token = "test-token"

func TestHealthNoAuthAndHeaders(t *testing.T) {
	h := newHandler(okRunner(), token)
	for _, target := range []string{"/health", "/health?x=1"} {
		w := request(h, http.MethodGet, target, "", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d", target, w.Code)
		}
		body := decodeBody(t, w)
		want := map[string]any{
			"ok": true, "service": "cloudif-taiga-reconciler", "version": "0.4.1",
		}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %#v, want %#v", body, want)
		}
		if got := w.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		if got := w.Header().Get("Server"); got != "cloudif-taiga-reconciler/0.4.1" {
			t.Errorf("Server = %q", got)
		}
		if got := w.Header().Get("Content-Length"); got != fmt.Sprintf("%d", w.Body.Len()) {
			t.Errorf("Content-Length = %q, body len %d", got, w.Body.Len())
		}
		if strings.HasSuffix(w.Body.String(), "\n") {
			t.Errorf("body has trailing newline: %q", w.Body.String())
		}
	}
}

func TestAuthBeforeRouting(t *testing.T) {
	h := newHandler(okRunner(), token)
	unauthorized := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/v1/projects/demo/summary"},
		{http.MethodGet, "/nope"},
		{http.MethodPost, "/v1/projects/demo/access/grant"},
		{http.MethodPost, "/v1/projects/demo/delete"},
		{http.MethodPost, "/v1/projects/demo/reconcile"},
		{http.MethodPost, "/nope"},
	}
	for _, tc := range unauthorized {
		for _, bearer := range []string{"", "wrong", token + "x"} {
			w := request(h, tc.method, tc.target, bearer, nil)
			expectError(t, w, http.StatusUnauthorized, "unauthorized")
		}
	}

	// With the right token, unknown routes are 404 (and no body parsing happened).
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "/nope"},
		{http.MethodPost, "/nope"},
	} {
		w := request(h, tc.method, tc.target, token, nil)
		expectError(t, w, http.StatusNotFound, "not_found")
	}

	// Wrong scheme / case is rejected like hmac.compare_digest.
	r := httptest.NewRequest(http.MethodGet, "/v1/projects/demo/summary", nil)
	r.Header.Set("Authorization", "bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	expectError(t, w, http.StatusUnauthorized, "unauthorized")

	// Empty configured token keeps every protected route closed.
	h2 := newHandler(okRunner(), "")
	r2 := httptest.NewRequest(http.MethodGet, "/v1/projects/demo/summary", nil)
	r2.Header.Set("Authorization", "Bearer ")
	w2 := httptest.NewRecorder()
	h2.ServeHTTP(w2, r2)
	expectError(t, w2, http.StatusUnauthorized, "unauthorized")
}

func TestMethodsOtherThanGetPostReturn501(t *testing.T) {
	h := newHandler(okRunner(), token)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead} {
		w := request(h, method, "/v1/projects/demo/summary", "", nil)
		expectError(t, w, http.StatusNotImplemented, "not_implemented")
	}
}

func TestSummaryQueryParsing(t *testing.T) {
	cases := []struct {
		target  string
		subject string
		include bool
	}{
		{"?subject=Alice+&include_members=YES", "alice", true},
		{"?subject=%41lice&include_members=TRUE", "alice", true},
		{"?subject=first&subject=second&include_members=1", "first", true},
		{"?subject=&include_members=", "", false},
		{"?include_members=yes", "", true},
		{"?include_members=0", "", false},
		{"?include_members=true&subject=alice", "alice", true},
		{"?include_members=1%20", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			runner := okRunner()
			h := newHandler(runner, token)
			w := request(h, http.MethodGet, "/v1/projects/demo/summary"+tc.target, token, nil)
			expectOK(t, w, http.StatusOK)
			if len(runner.calls) != 1 {
				t.Fatalf("runner calls = %d", len(runner.calls))
			}
			want, _ := py.Dump(py.Object{
				{Key: "slug", Value: "demo"},
				{Key: "subject", Value: tc.subject},
				{Key: "include_members", Value: tc.include},
			})
			if runner.calls[0].stdin != string(want) {
				t.Fatalf("stdin = %s, want %s", runner.calls[0].stdin, want)
			}
			if runner.calls[0].op != django.OpSummary {
				t.Fatalf("op = %s", runner.calls[0].op)
			}
		})
	}
}

func TestSummaryStatusMapping(t *testing.T) {
	t.Run("invalid subject", func(t *testing.T) {
		runner := okRunner()
		h := newHandler(runner, token)
		w := request(h, http.MethodGet, "/v1/projects/demo/summary?subject=bad%20subject", token, nil)
		expectError(t, w, http.StatusBadGateway, "invalid_subject")
		if len(runner.calls) != 0 {
			t.Fatalf("runner should not be called, got %d calls", len(runner.calls))
		}
	})
	t.Run("project_not_found", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{Stdout: []byte(`{"ok": false, "error": "project_not_found"}`)}, nil
		}
		h := newHandler(runner, token)
		w := request(h, http.MethodGet, "/v1/projects/demo/summary", token, nil)
		expectError(t, w, http.StatusNotFound, "project_not_found")
	})
	t.Run("subprocess failure", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{ExitCode: 7}, nil
		}
		h := newHandler(runner, token)
		w := request(h, http.MethodGet, "/v1/projects/demo/summary", token, nil)
		expectError(t, w, http.StatusBadGateway, "django_summary_failed")
		body := decodeBody(t, w)
		if body["returncode"] != json.Number("7") || body["error_type"] != "subprocess" {
			t.Fatalf("body = %#v", body)
		}
	})
	t.Run("response keeps utf8 and html characters raw", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{Stdout: []byte("{\"ok\": true, \"name\": \"São <x> & \\\"y\\\"\"}\n")}, nil
		}
		h := newHandler(runner, token)
		w := request(h, http.MethodGet, "/v1/projects/demo/summary", token, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"name":"São <x> & \"y\""`) {
			t.Fatalf("body = %s", w.Body.String())
		}
		if strings.Contains(w.Body.String(), `\u003c`) {
			t.Fatalf("Go html-escaped the body: %s", w.Body.String())
		}
	})
}

func TestGrantEndpoint(t *testing.T) {
	valid := []byte(`{"username":" Alice ","email":" Alice@Example.COM ","full_name":" Alice "}`)

	t.Run("valid forwards exact stdin and returns python body", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{Stdout: []byte(`{"ok": true, "slug": "demo", "taiga_username": "alice", "created_user": false, "created_membership": true, "is_admin": true, "identity_pending": false, "secrets_exposed": false}`)}, nil
		}
		h := newHandler(runner, token)
		w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, valid)
		body := expectOK(t, w, http.StatusOK)
		if body["taiga_username"] != "alice" {
			t.Fatalf("body = %#v", body)
		}
		want, _ := py.Dump(py.Object{
			{Key: "slug", Value: "demo"},
			{Key: "username", Value: "alice"},
			{Key: "email", Value: "alice@example.com"},
			{Key: "full_name", Value: "Alice"},
		})
		if len(runner.calls) != 1 || runner.calls[0].stdin != string(want) {
			t.Fatalf("calls = %#v, want stdin %s", runner.calls, want)
		}
		if runner.calls[0].op != django.OpGrant || runner.calls[0].timeout != 60*time.Second {
			t.Fatalf("call = %#v", runner.calls[0])
		}
	})

	t.Run("size limits", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		base := `{"username":"alice"}`
		if w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, nil); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("missing body status = %d", w.Code)
		}
		if w := requestCL(h, http.MethodPost, "/v1/projects/demo/access/grant", token, valid, -1); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("chunked/unknown length status = %d", w.Code)
		}
		if w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, paddedJSON(base, 8193)); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("8193 bytes status = %d", w.Code)
		}
		w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, paddedJSON(base, 8192))
		expectOK(t, w, http.StatusOK)
	})

	t.Run("invalid json and payload", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		for _, tc := range []struct {
			body   string
			status int
			code   string
		}{
			{`{"username":`, http.StatusBadRequest, "invalid_json"},
			{`[]`, http.StatusBadRequest, "invalid_payload"},
			{`null`, http.StatusBadRequest, "invalid_payload"},
			{`{"username":"bad name"}`, http.StatusBadRequest, "invalid_username"},
			{`{"username":"alice","email":"nope"}`, http.StatusBadRequest, "invalid_email"},
			{`{"username":"alice","email":"` + strings.Repeat("a", 320) + `@x.com"}`, http.StatusBadRequest, "invalid_email"},
		} {
			w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, []byte(tc.body))
			expectError(t, w, tc.status, tc.code)
		}
	})

	t.Run("status mapping for django errors", func(t *testing.T) {
		cases := []struct {
			stdout string
			status int
			code   string
		}{
			{`{"ok": false, "error": "project_not_found"}`, http.StatusNotFound, "project_not_found"},
			{`{"ok": false, "error": "email_required"}`, http.StatusBadRequest, "email_required"},
			{`{"ok": false, "error": "invalid_username"}`, http.StatusBadRequest, "invalid_username"},
			{`{"ok": false, "error": "something_else"}`, http.StatusBadGateway, "something_else"},
		}
		for _, tc := range cases {
			runner := okRunner()
			runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
				return django.Result{Stdout: []byte(tc.stdout)}, nil
			}
			h := newHandler(runner, token)
			w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, valid)
			expectError(t, w, tc.status, tc.code)
		}
	})

	t.Run("subprocess failure", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{ExitCode: 2}, nil
		}
		h := newHandler(runner, token)
		w := request(h, http.MethodPost, "/v1/projects/demo/access/grant", token, valid)
		expectError(t, w, http.StatusBadGateway, "django_grant_failed")
		if body := decodeBody(t, w); body["returncode"] != json.Number("2") {
			t.Fatalf("body = %#v", body)
		}
	})
}

func TestDeleteEndpoint(t *testing.T) {
	t.Run("confirmation", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		for _, body := range []string{
			`{}`,
			`{"confirm_slug":"other"}`,
			`{"confirm_slug":""}`,
			`{"confirm_slug":123}`,
			`[]`,
			`null`,
			`"demo"`,
		} {
			w := request(h, http.MethodPost, "/v1/projects/demo/delete", token, []byte(body))
			expectError(t, w, http.StatusBadRequest, "invalid_confirmation")
		}
	})

	t.Run("valid forwards slug and returns python body", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{Stdout: []byte(`{"ok": true, "status": "deleted", "slug": "demo", "project_id": 7, "project_deleted": true, "memberships_removed": 2, "global_users_deleted": 0, "secrets_exposed": false}`)}, nil
		}
		h := newHandler(runner, token)
		w := request(h, http.MethodPost, "/v1/projects/demo/delete", token, []byte(`{"confirm_slug":"demo","extra":1}`))
		body := expectOK(t, w, http.StatusOK)
		if body["status"] != "deleted" {
			t.Fatalf("body = %#v", body)
		}
		if len(runner.calls) != 1 || runner.calls[0].stdin != `{"slug": "demo"}` || runner.calls[0].op != django.OpDelete {
			t.Fatalf("calls = %#v", runner.calls)
		}
	})

	t.Run("size limits", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		base := `{"confirm_slug":"demo"}`
		if w := request(h, http.MethodPost, "/v1/projects/demo/delete", token, nil); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("missing body status = %d", w.Code)
		}
		if w := request(h, http.MethodPost, "/v1/projects/demo/delete", token, paddedJSON(base, 4097)); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("4097 bytes status = %d", w.Code)
		}
		w := request(h, http.MethodPost, "/v1/projects/demo/delete", token, paddedJSON(base, 4096))
		expectOK(t, w, http.StatusOK)
	})

	t.Run("invalid json and failures", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		w := request(h, http.MethodPost, "/v1/projects/demo/delete", token, []byte(`{"confirm_slug":`))
		expectError(t, w, http.StatusBadRequest, "invalid_json")

		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{ExitCode: 2}, nil
		}
		h = newHandler(runner, token)
		w = request(h, http.MethodPost, "/v1/projects/demo/delete", token, []byte(`{"confirm_slug":"demo"}`))
		expectError(t, w, http.StatusBadGateway, "django_delete_failed")
	})
}

func TestReconcileEndpoint(t *testing.T) {
	t.Run("slug from path overrides body and stdin is python-identical", func(t *testing.T) {
		runner := okRunner()
		runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
			return django.Result{Stdout: []byte(`{"ok": true, "status": "ready", "slug": "demo", "desired_count": 1, "secrets_exposed": false}`)}, nil
		}
		h := newHandler(runner, token)
		body := []byte(`{"slug":"other","name":"Projeto","owner":" Alice ","desired_members":[{"username":" Bob ","email":"","is_owner":true}]}`)
		w := request(h, http.MethodPost, "/v1/projects/demo/reconcile", token, body)
		resp := expectOK(t, w, http.StatusOK)
		if resp["status"] != "ready" {
			t.Fatalf("resp = %#v", resp)
		}
		want, _ := py.Dump(py.Object{
			{Key: "slug", Value: "demo"},
			{Key: "name", Value: "Projeto"},
			{Key: "description", Value: ""},
			{Key: "owner", Value: " Alice "},
			{Key: "desired_members", Value: []any{
				py.Object{
					{Key: "username", Value: "bob"},
					{Key: "email", Value: ""},
					{Key: "full_name", Value: "bob"},
					{Key: "is_owner", Value: true},
				},
			}},
		})
		if len(runner.calls) != 1 || runner.calls[0].stdin != string(want) {
			t.Fatalf("calls = %#v\nwant stdin %s", runner.calls, want)
		}
		if runner.calls[0].op != django.OpReconcile || runner.calls[0].timeout != 120*time.Second {
			t.Fatalf("call = %#v", runner.calls[0])
		}
	})

	t.Run("size limits", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		base := `{"desired_members":[]}`
		if w := request(h, http.MethodPost, "/v1/projects/demo/reconcile", token, nil); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("missing body status = %d", w.Code)
		}
		if w := request(h, http.MethodPost, "/v1/projects/demo/reconcile", token, paddedJSON(base, 200001)); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("200001 bytes status = %d", w.Code)
		}
		w := request(h, http.MethodPost, "/v1/projects/demo/reconcile", token, paddedJSON(base, 200000))
		expectOK(t, w, http.StatusOK)
	})

	t.Run("validation and errors", func(t *testing.T) {
		h := newHandler(okRunner(), token)
		for _, tc := range []struct {
			body   string
			status int
			code   string
		}{
			{`{"desired_members":`, http.StatusBadRequest, "invalid_json"},
			{`[]`, http.StatusBadGateway, "invalid_payload"},
			{`null`, http.StatusBadGateway, "invalid_payload"},
			{`"x"`, http.StatusBadGateway, "invalid_payload"},
			{`{"desired_members":{"a":1}}`, http.StatusBadGateway, "invalid_members"},
			{`{"desired_members":"abc"}`, http.StatusBadGateway, "invalid_members"},
		} {
			w := request(h, http.MethodPost, "/v1/projects/demo/reconcile", token, []byte(tc.body))
			expectError(t, w, tc.status, tc.code)
		}
	})

	t.Run("subprocess failure and malformed django output", func(t *testing.T) {
		cases := []struct {
			name   string
			result django.Result
			code   string
		}{
			{"rc3", django.Result{ExitCode: 3}, "django_reconcile_failed"},
			{"empty", django.Result{Stdout: []byte("INFO boot\n")}, "invalid_django_response"},
			{"bad json", django.Result{Stdout: []byte("{broken\n")}, "invalid_json_response"},
			{"ok false", django.Result{Stdout: []byte(`{"ok": false, "error": "boom"}`)}, "boom"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				runner := okRunner()
				runner.fn = func(django.Operation, []byte, time.Duration) (django.Result, error) {
					return tc.result, nil
				}
				h := newHandler(runner, token)
				w := request(h, http.MethodPost, "/v1/projects/demo/reconcile", token, []byte(`{"desired_members":[]}`))
				expectError(t, w, http.StatusBadGateway, tc.code)
			})
		}
	})
}

func TestPathRegexParity(t *testing.T) {
	runner := okRunner()
	h := newHandler(runner, token)

	if w := request(h, http.MethodGet, "/v1/projects/demo%2Fextra/summary", token, nil); w.Code != http.StatusNotFound {
		t.Errorf("percent-encoded slash status = %d, want 404", w.Code)
	}
	if w := request(h, http.MethodGet, "/v1/projects/Demo/summary", token, nil); w.Code != http.StatusNotFound {
		t.Errorf("uppercase slug status = %d, want 404", w.Code)
	}
	if w := request(h, http.MethodGet, "/v1/projects/-demo/summary", token, nil); w.Code != http.StatusNotFound {
		t.Errorf("leading hyphen slug status = %d, want 404", w.Code)
	}
	if w := request(h, http.MethodGet, "/v1/projects/"+strings.Repeat("a", 64)+"/summary", token, nil); w.Code != http.StatusNotFound {
		t.Errorf("64-char slug status = %d, want 404", w.Code)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("runner should not be called for non-matching paths: %d", len(runner.calls))
	}
	w := request(h, http.MethodGet, "/v1/projects/"+strings.Repeat("a", 63)+"/summary", token, nil)
	expectOK(t, w, http.StatusOK)
}

func TestParseQueryMatchesPython(t *testing.T) {
	cases := []struct {
		raw  string
		want map[string][]string
	}{
		{"", map[string][]string{}},
		{"subject=Alice&include_members=YES", map[string][]string{"subject": {"Alice"}, "include_members": {"YES"}}},
		{"subject=Alice+Bob", map[string][]string{"subject": {"Alice Bob"}}},
		{"subject=&include_members=", map[string][]string{}},
		{"subject=first&subject=second", map[string][]string{"subject": {"first", "second"}}},
		{"=x", map[string][]string{"": {"x"}}},
		{"a", map[string][]string{}},
		{"a=1;include_members=1", map[string][]string{"a": {"1;include_members=1"}}},
		{"&&x=1&&", map[string][]string{"x": {"1"}}},
		{"subject=%ZZ", map[string][]string{"subject": {"%ZZ"}}},
		{"include_members=true", map[string][]string{"include_members": {"true"}}},
		{"subject=S%C3%A3o", map[string][]string{"subject": {"São"}}},
		{"subject=%FF", map[string][]string{"subject": {"\uFFFD"}}},
	}
	for _, tc := range cases {
		got := parseQuery(tc.raw)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseQuery(%q) = %#v, want %#v", tc.raw, got, tc.want)
		}
	}
}

func TestReadBodyShortContentLength(t *testing.T) {
	// Python's rfile.read(n) returns the bytes available at EOF; Go's
	// httptest body returns ErrUnexpectedEOF for a short body. The handler
	// still parses the bytes that arrived, so a valid JSON prefix with a
	// larger Content-Length behaves like Python.
	h := newHandler(okRunner(), token)
	r := httptest.NewRequest(http.MethodPost, "/v1/projects/demo/delete", strings.NewReader(`{"confirm_slug":"demo"}`))
	r.ContentLength = 200
	// httptest.NewRequest already consumed the reader into Body and set
	// ContentLength from the body; overriding is enough for the handler.
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	expectOK(t, w, http.StatusOK)

	// Ensure unread bodies are not consumed for oversized requests.
	pr, pw := io.Pipe()
	defer pr.Close()
	r2 := httptest.NewRequest(http.MethodPost, "/v1/projects/demo/reconcile", nil)
	r2.Body = pr
	r2.ContentLength = ReconcileMaxBody + 1
	r2.Header.Set("Authorization", "Bearer "+token)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r2)
	expectError(t, w2, http.StatusRequestEntityTooLarge, "invalid_size")
	pw.Close()
}
