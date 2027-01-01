package mcpserver

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/config"
	"cloudiff.local/agents/mcp-shell-go/internal/logging"
	"cloudiff.local/agents/mcp-shell-go/internal/oauth"
	"cloudiff.local/agents/mcp-shell-go/internal/openbao"
)

func findShell(t testing.TB) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		for _, c := range []string{`C:/Program Files/Git/bin/bash.exe`, `C:/Program Files/Git/usr/bin/bash.exe`} {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
	}
	for _, c := range []string{"/bin/bash", "/usr/bin/bash"} {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return ""
}

func testCfg(t testing.TB, extra map[string]any) config.Config {
	t.Helper()
	shell := findShell(t)
	if shell == "" {
		shell = "/bin/bash"
	}
	cfg := config.Config{
		"bind":             "127.0.0.1",
		"port":             json.Number("9443"),
		"openbao_addr":     "http://127.0.0.1:9",
		"local_jwt_secret": "test-secret",
		"public_base":      "https://mcp.example",
		"oauth_scopes":     []any{"openid", "profile", "email", "mcp", "offline_access"},
		"required_policy":  "mcp-shell",
		"root_policy":      "mcp-shell-root",
		"timeout":          json.Number("10"),
		"max_output":       json.Number("65536"),
		"shell":            shell,
		"workdir":          t.TempDir(),
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return cfg
}

func newTestServer(t *testing.T, extra map[string]any) (*Server, config.Config) {
	t.Helper()
	return newTestServerTB(t, extra)
}

func newTestServerTB(t testing.TB, extra map[string]any) (*Server, config.Config) {
	t.Helper()
	cfg := testCfg(t, extra)
	log := logging.New(nil, nil)
	s := New(cfg, log, oauth.New(log), openbao.New(cfg.StrGet("openbao_addr", ""), "jwt", "mcp-user", log))
	return s, cfg
}

func localToken(t *testing.T, cfg config.Config, sub string, policies, groups []string) string {
	t.Helper()
	tok, err := oauth.Sign(cfg.Lookup, sub, sub+"@example.test", 3600, policies, groups, time.Now())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func localTokenTB(t testing.TB, cfg config.Config, sub string, policies, groups []string) string {
	t.Helper()
	tok, err := oauth.Sign(cfg.Lookup, sub, sub+"@example.test", 3600, policies, groups, time.Now())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func do(t *testing.T, s *Server, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func rpcCall(t *testing.T, s *Server, token string, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Content-Type": "application/json", "Accept": "application/json"}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return do(t, s, "POST", "/mcp", string(body), headers)
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("response is not JSON: %v (%q)", err, rec.Body.String())
	}
	return doc
}

func TestHealth(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "GET", "/health", "", nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q", got)
	}
	if got := rec.Header().Get("Server"); got != "mcp-shell/1.0" {
		t.Errorf("server header = %q", got)
	}
	doc := decodeJSON(t, rec)
	if doc["ok"] != true || doc["server"] != "mcp-shell" {
		t.Errorf("health doc = %v", doc)
	}
	if _, ok := doc["host"].(string); !ok {
		t.Errorf("host = %v", doc["host"])
	}
	if len(doc) != 3 {
		t.Errorf("health keys = %v", doc)
	}
	// Query string breaks the exact /health match, like Python self.path.
	if rec := do(t, s, "GET", "/health?x=1", "", nil); rec.Code != 405 {
		t.Errorf("/health?x=1 status = %d", rec.Code)
	}
}

func TestUnknownGET405AndPOST404(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "GET", "/nope", "", nil)
	if rec.Code != 405 {
		t.Fatalf("GET /nope status = %d", rec.Code)
	}
	if doc := decodeJSON(t, rec); doc["error"] != "method_not_allowed" {
		t.Errorf("GET /nope body = %v", doc)
	}
	rec = do(t, s, "POST", "/nope", "{}", nil)
	if rec.Code != 404 {
		t.Fatalf("POST /nope status = %d", rec.Code)
	}
	if doc := decodeJSON(t, rec); doc["error"] != "not_found" {
		t.Errorf("POST /nope body = %v", doc)
	}
	// Trailing slash on /mcp is accepted (rstrip("/")).
	rec = do(t, s, "POST", "/mcp/", "", nil)
	if rec.Code != 401 {
		t.Errorf("POST /mcp/ status = %d, want 401 (empty body)", rec.Code)
	}
}

func TestUnsupportedMethods501(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "HEAD", "/health", "", nil)
	if rec.Code != 501 {
		t.Errorf("HEAD status = %d, want 501", rec.Code)
	}
	rec = do(t, s, "PUT", "/mcp", "{}", nil)
	if rec.Code != 501 {
		t.Errorf("PUT status = %d, want 501", rec.Code)
	}
}

func TestProtectedResourceFallbackWithoutPublicBase(t *testing.T) {
	s, _ := newTestServer(t, map[string]any{
		"public_base":     "",
		"oauth_scopes":    []any{},
		"auth_server_url": "https://auth.example",
	})
	rec := do(t, s, "GET", "/.well-known/oauth-protected-resource", "", nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	doc := decodeJSON(t, rec)
	if doc["resource"] != "https://127.0.0.1:9443/mcp" {
		t.Errorf("resource = %v", doc["resource"])
	}
	servers := doc["authorization_servers"].([]any)
	if len(servers) != 1 || servers[0] != "https://auth.example" {
		t.Errorf("authorization_servers = %v", doc["authorization_servers"])
	}
	scopes := doc["scopes_supported"].([]any)
	if len(scopes) != 5 || scopes[0] != "openid" {
		t.Errorf("default scopes = %v", doc["scopes_supported"])
	}
	// With public_url and no auth_server_url, openbao_addr is used.
	s2, _ := newTestServer(t, map[string]any{
		"public_base":  "",
		"public_url":   "https://public.example/mcp",
		"openbao_addr": "https://openbao.example",
	})
	rec = do(t, s2, "GET", "/.well-known/oauth-protected-resource/", "", nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	doc = decodeJSON(t, rec)
	if doc["resource"] != "https://public.example/mcp" {
		t.Errorf("resource = %v", doc["resource"])
	}
	servers = doc["authorization_servers"].([]any)
	if len(servers) != 1 || servers[0] != "https://openbao.example" {
		t.Errorf("authorization_servers = %v", doc["authorization_servers"])
	}
}

func TestProtectedResourceHandledByOAuthProvider(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "GET", "/.well-known/oauth-protected-resource", "", nil)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	doc := decodeJSON(t, rec)
	if doc["resource"] != "https://mcp.example/mcp" {
		t.Errorf("resource = %v", doc["resource"])
	}
	servers := doc["authorization_servers"].([]any)
	if len(servers) != 1 || servers[0] != "https://mcp.example" {
		t.Errorf("authorization_servers = %v", doc["authorization_servers"])
	}
}

func TestEmptyBodyChallenge(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "POST", "/mcp", "", map[string]string{"Content-Type": "application/json"})
	if rec.Code != 401 {
		t.Fatalf("status = %d", rec.Code)
	}
	doc := decodeJSON(t, rec)
	if doc["error"] != "missing_token" {
		t.Errorf("body = %v", doc)
	}
	want := `Bearer resource_metadata="https://desktop.example/.well-known/oauth-protected-resource", scope="openid profile email mcp offline_access"`
	if got := rec.Header().Get("WWW-Authenticate"); got != want {
		t.Errorf("WWW-Authenticate = %q", got)
	}

	s2, _ := newTestServer(t, map[string]any{
		"resource_metadata": "https://rm.example/.well-known/oauth-protected-resource",
		"oauth_scopes":      []any{"mcp", "offline_access"},
	})
	rec = do(t, s2, "POST", "/mcp", "", nil)
	want2 := `Bearer resource_metadata="https://rm.example/.well-known/oauth-protected-resource", scope="mcp offline_access"`
	if got := rec.Header().Get("WWW-Authenticate"); got != want2 {
		t.Errorf("custom WWW-Authenticate = %q", got)
	}
}

func TestParseError(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "POST", "/mcp", "{bad", map[string]string{"Content-Type": "application/json"})
	if rec.Code != 400 {
		t.Fatalf("status = %d", rec.Code)
	}
	var doc struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      any            `json:"id"`
		Error   map[string]any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.JSONRPC != "2.0" || doc.ID != nil || doc.Error["code"] != float64(-32700) || doc.Error["message"] != "parse error" {
		t.Errorf("parse error doc = %+v", doc)
	}
	if strings.Contains(rec.Body.String(), `"id":0`) {
		t.Errorf("id must serialize as null")
	}
}

func TestInitializeAuthFailures(t *testing.T) {
	s, cfg := newTestServer(t, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	expired := func() string {
		tok, err := oauth.Sign(cfg.Lookup, "alice", "alice@example.test", -10, nil, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}()
	wrongAud, _ := oauth.Sign(func(k string) any {
		if k == "public_base" {
			return "https://other.example"
		}
		return cfg.Lookup(k)
	}, "alice", "alice@example.test", 3600, nil, nil, time.Now())
	wrongSecret, _ := oauth.Sign(func(k string) any {
		if k == "local_jwt_secret" {
			return "other-secret"
		}
		return cfg.Lookup(k)
	}, "alice", "alice@example.test", 3600, nil, nil, time.Now())
	valid := localToken(t, cfg, "alice", []string{"mcp-shell"}, nil)

	cases := []struct {
		name   string
		header string
		status int
		reason string
	}{
		{"no auth", "", 401, "missing_token"},
		{"basic", "Basic abc", 401, "missing_token"},
		{"empty bearer", "Bearer ", 401, "missing_token"},
		{"garbage", "Bearer nope", 401, "invalid_token"},
		{"expired", "Bearer " + expired, 401, "invalid_token"},
		{"wrong aud", "Bearer " + wrongAud, 401, "invalid_token"},
		{"wrong secret", "Bearer " + wrongSecret, 401, "invalid_token"},
		{"valid", "Bearer " + valid, 200, ""},
	}
	for _, c := range cases {
		headers := map[string]string{"Content-Type": "application/json"}
		if c.header != "" {
			headers["Authorization"] = c.header
		}
		rec := do(t, s, "POST", "/mcp", body, headers)
		if rec.Code != c.status {
			t.Errorf("%s: status = %d, want %d (%s)", c.name, rec.Code, c.status, rec.Body.String())
			continue
		}
		if c.status == 401 {
			if doc := decodeJSON(t, rec); doc["error"] != c.reason {
				t.Errorf("%s: error = %v, want %s", c.name, doc["error"], c.reason)
			}
			if rec.Header().Get("WWW-Authenticate") == "" {
				t.Errorf("%s: missing WWW-Authenticate", c.name)
			}
		}
	}
}

func TestInitializeResponse(t *testing.T) {
	s, cfg := newTestServer(t, nil)
	tok := localToken(t, cfg, "alice", []string{"mcp-shell"}, nil)
	rec := rpcCall(t, s, tok, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}},
	})
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	sid := rec.Header().Get("Mcp-Session-Id")
	if len(sid) != 32 || strings.Trim(sid, "0123456789abcdef") != "" {
		t.Errorf("Mcp-Session-Id = %q", sid)
	}
	var doc struct {
		JSONRPC string `json:"jsonrpc"`
		ID      any    `json:"id"`
		Result  struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Capabilities    map[string]any `json:"capabilities"`
			ServerInfo      map[string]any `json:"serverInfo"`
			Instructions    string         `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.JSONRPC != "2.0" || doc.ID != float64(7) {
		t.Errorf("envelope = %+v", doc)
	}
	if doc.Result.ProtocolVersion != "2025-03-26" {
		t.Errorf("protocolVersion = %q", doc.Result.ProtocolVersion)
	}
	tools := doc.Result.Capabilities["tools"].(map[string]any)
	if tools["listChanged"] != false {
		t.Errorf("capabilities = %v", doc.Result.Capabilities)
	}
	if doc.Result.ServerInfo["name"] != "mcp-shell-cloudiff" || doc.Result.ServerInfo["version"] != "1.0.0" {
		t.Errorf("serverInfo = %v", doc.Result.ServerInfo)
	}
	if !strings.Contains(doc.Result.Instructions, "policy mcp-shell") {
		t.Errorf("instructions = %q", doc.Result.Instructions)
	}

	// Missing protocolVersion falls back to 2025-06-18; id strings are echoed.
	rec = rpcCall(t, s, tok, map[string]any{"jsonrpc": "2.0", "id": "abc", "method": "initialize"})
	doc2 := decodeJSON(t, rec)
	res := doc2["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" || doc2["id"] != "abc" {
		t.Errorf("default pv / id echo: %v", doc2)
	}
}

func TestInitializeSSE(t *testing.T) {
	s, cfg := newTestServer(t, nil)
	tok := localToken(t, cfg, "alice", []string{"mcp-shell"}, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`

	// text/event-stream without application/json -> SSE.
	rec := do(t, s, "POST", "/mcp", body, map[string]string{
		"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "text/event-stream",
	})
	if rec.Code != 200 {
		t.Fatalf("SSE status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("content-type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("cache-control = %q", got)
	}
	text := rec.Body.String()
	if !strings.HasPrefix(text, "event: message\ndata: ") || !strings.HasSuffix(text, "\n\n") {
		t.Fatalf("SSE body = %q", text)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(text[len("event: message\ndata: "):len(text)-2]), &doc); err != nil {
		t.Fatalf("SSE data not JSON: %v", err)
	}
	if doc["result"].(map[string]any)["serverInfo"].(map[string]any)["name"] != "mcp-shell-cloudiff" {
		t.Errorf("SSE payload = %v", doc)
	}
	if rec.Header().Get("Mcp-Session-Id") == "" {
		t.Error("SSE response missing Mcp-Session-Id")
	}

	// Both accepted -> JSON.
	rec = do(t, s, "POST", "/mcp", body, map[string]string{
		"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
	})
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("both-accept content-type = %q", got)
	}
}

func TestNotificationsInitialized(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rec := do(t, s, "POST", "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if rec.Code != 202 {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Length"); got != "0" {
		t.Errorf("content-length = %q", got)
	}
}

func TestToolsList(t *testing.T) {
	s, cfg := newTestServer(t, nil)
	tok := localToken(t, cfg, "alice", []string{"mcp-shell"}, nil)
	rec := rpcCall(t, s, tok, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	doc := decodeJSON(t, rec)
	tools := doc["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 3 {
		t.Fatalf("tools count = %d", len(tools))
	}
	names := []string{"run_shell", "list_files", "read_file"}
	for i, raw := range tools {
		tool := raw.(map[string]any)
		if tool["name"] != names[i] {
			t.Errorf("tool[%d] = %v", i, tool["name"])
		}
		schema := tool["inputSchema"].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("schema[%d] = %v", i, schema)
		}
		req := schema["required"].([]any)
		if len(req) != 1 {
			t.Errorf("required[%d] = %v", i, req)
		}
		props := schema["properties"].(map[string]any)
		for _, p := range props {
			pm := p.(map[string]any)
			if pm["type"] != "string" || pm["minLength"] != float64(1) {
				t.Errorf("prop[%d] = %v", i, pm)
			}
		}
	}
	if !strings.Contains(tools[0].(map[string]any)["description"].(string), "mcp-shell-root") {
		t.Error("run_shell description mismatch")
	}
}

func TestUnknownMethod(t *testing.T) {
	s, cfg := newTestServer(t, nil)
	tok := localToken(t, cfg, "alice", []string{"mcp-shell"}, nil)
	rec := rpcCall(t, s, tok, map[string]any{"jsonrpc": "2.0", "id": "abc", "method": "foo/bar"})
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	doc := decodeJSON(t, rec)
	if doc["id"] != "abc" {
		t.Errorf("id = %v", doc["id"])
	}
	errObj := doc["error"].(map[string]any)
	if errObj["code"] != float64(-32601) || errObj["message"] != "method not found" {
		t.Errorf("error = %v", errObj)
	}
}

func TestMethodNotAllowedAuthOrder(t *testing.T) {
	// tools/list without auth -> 401 before method dispatch.
	s, _ := newTestServer(t, nil)
	rec := rpcCall(t, s, "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if rec.Code != 401 {
		t.Errorf("tools/list without auth status = %d", rec.Code)
	}
	// initialize with bad token -> 401.
	rec = rpcCall(t, s, "bogus", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	if rec.Code != 401 {
		t.Errorf("initialize with bogus token status = %d", rec.Code)
	}
}

func TestLogsCaptureRequestAndDenied(t *testing.T) {
	var srvLog bytes.Buffer
	cfg := testCfg(t, nil)
	log := logging.New(&srvLog, nil)
	s := New(cfg, log, oauth.New(log), openbao.New(cfg.StrGet("openbao_addr", ""), "jwt", "mcp-user", log))
	do(t, s, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		map[string]string{"Content-Type": "application/json", "User-Agent": "probe/1.0"})
	out := srvLog.String()
	for _, want := range []string{`"event":"req"`, `"verb":"POST"`, `"event":"rpc"`, `"event":"denied"`, `"reason":"missing_token"`, `"ua":"probe/1.0"`} {
		if !strings.Contains(out, want) {
			t.Errorf("server log missing %s: %s", want, out)
		}
	}
}
