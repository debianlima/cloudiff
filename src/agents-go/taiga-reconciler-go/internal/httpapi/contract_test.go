package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloudiff.local/agents/taiga-reconciler/internal/django"
	"cloudiff.local/agents/taiga-reconciler/internal/py"
	"cloudiff.local/agents/taiga-reconciler/internal/reconciler"
)

func buildStubBinary(t *testing.T) string {
	t.Helper()
	name := "dockerstub"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", out, "../../tools/dockerstub")
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build dockerstub: %v\n%s", err, combined)
	}
	return out
}

func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := py.MarshalCompactNoEscape(v)
	if err != nil {
		t.Fatalf("normalize marshal: %v", err)
	}
	out, err := py.DecodeJSON(b)
	if err != nil {
		t.Fatalf("normalize decode: %v", err)
	}
	return out
}

// TestContractGoldenReplay replays every HTTP request recorded from the
// Python baseline (scripts/generate_contract_golden.py) against the Go
// handler + reconciler + DockerRunner + dockerstub chain.
func TestContractGoldenReplay(t *testing.T) {
	raw, err := os.ReadFile("testdata/contract-golden.json")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	decoded, err := py.DecodeJSON(raw)
	if err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	doc := decoded.(map[string]any)
	token := doc["token"].(string)
	container := doc["container"].(string)
	cases := doc["cases"].([]any)
	if len(cases) != 40 {
		t.Fatalf("golden has %d cases, want 40", len(cases))
	}

	stub := buildStubBinary(t)
	t.Setenv("DOCKER_STUB_MODE", "ok")
	svc := reconciler.New(&django.DockerRunner{Binary: stub, Container: container}, reconciler.DefaultTimeouts())
	srv := httptest.NewServer(New(svc, token))
	defer srv.Close()
	client := &http.Client{Timeout: 130 * time.Second}

	for _, rawCase := range cases {
		c := rawCase.(map[string]any)
		name := c["name"].(string)
		t.Run(name, func(t *testing.T) {
			var body io.Reader
			if s, ok := c["body"].(string); ok {
				body = strings.NewReader(s)
			}
			req, err := http.NewRequest(c["method"].(string), srv.URL+c["path"].(string), body)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			if auth, ok := c["authorization"].(string); ok {
				req.Header.Set("Authorization", auth)
			}
			req.Header.Set("Connection", "close")

			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			rawResp, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read body: %v", err)
			}

			wantStatus, err := strconv.Atoi(string(c["status"].(json.Number)))
			if err != nil {
				t.Fatalf("golden status: %v", err)
			}
			if resp.StatusCode != wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", resp.StatusCode, wantStatus, rawResp)
			}

			wantResp, hasResp := c["response"]
			if !hasResp || wantResp == nil {
				// Non-JSON legacy response (501 HTML for unsupported methods):
				// only the status code is part of the parity contract here.
				return
			}
			got, err := py.DecodeJSON(rawResp)
			if err != nil {
				t.Fatalf("go response is not json: %v (body=%q)", err, rawResp)
			}
			if !reflect.DeepEqual(normalizeJSON(t, got), normalizeJSON(t, wantResp)) {
				t.Fatalf("response mismatch\n got: %s\nwant: %v", rawResp, wantResp)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
		})
	}
}
