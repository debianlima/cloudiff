package replay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadRejectsMalformedLinesAndSkipsComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	content := "# comment\n\n" + `{"name":"health","method":"GET","path":"/health","want_status":[200]}` + "\n"
	if err := writeFile(path, content); err != nil {
		t.Fatal(err)
	}
	cases, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 || cases[0].Name != "health" {
		t.Fatalf("cases = %+v", cases)
	}

	bad := filepath.Join(dir, "bad.jsonl")
	if err := writeFile(bad, "{not json}\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil {
		t.Fatal("malformed line must fail")
	}

	missing := filepath.Join(dir, "missing.jsonl")
	if err := writeFile(missing, `{"path":"/health"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(missing); err == nil {
		t.Fatal("case without method must fail")
	}
}

func TestRecordThenReplayMatches(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true,"service":"cloudif-forja-agent-v4","time":"2026-12-13T23:40:07"}`))
		case "/projects":
			if r.Header.Get("X-CloudIF-Token") != "t" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"projects":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runner := Runner{BaseURL: server.URL, Token: "t", Client: &http.Client{Timeout: 5 * time.Second}}
	cases := []Case{
		{Name: "health", Method: "GET", Path: "/health"},
		{Name: "projects", Method: "GET", Path: "/projects", Auth: true},
	}
	recorded := make([]Case, 0, len(cases))
	for _, item := range cases {
		status, body, err := runner.Do(context.Background(), item)
		if err != nil {
			t.Fatal(err)
		}
		recorded = append(recorded, Record(item, status, body))
	}
	if recorded[0].WantStatus[0] != 200 || len(recorded[0].WantKeys) != 3 {
		t.Fatalf("recorded = %+v", recorded[0])
	}
	if recorded[0].WantTypes["ok"] != "boolean" || recorded[0].WantTypes["service"] != "string" {
		t.Fatalf("types = %v", recorded[0].WantTypes)
	}

	// Replaying the recorded transcript against the same server passes.
	for _, item := range recorded {
		status, body, err := runner.Do(context.Background(), item)
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(item, status, body); err != nil {
			t.Fatalf("case %s failed on replay: %v", item.Name, err)
		}
	}
}

func TestCheckDetectsDrift(t *testing.T) {
	item := Case{
		Name: "status", WantStatus: []int{200},
		WantKeys:   []string{"ok", "forgejo", "komodo"},
		WantTypes:  map[string]string{"ok": "boolean", "forgejo": "object"},
		ForbidKeys: []string{"secret"},
	}
	good := map[string]any{"ok": true, "forgejo": map[string]any{}, "komodo": map[string]any{}}
	if err := Check(item, 200, good); err != nil {
		t.Fatalf("good response rejected: %v", err)
	}
	if err := Check(item, 502, good); err == nil {
		t.Fatal("status drift not detected")
	}
	if err := Check(item, 200, map[string]any{"ok": true, "forgejo": map[string]any{}}); err == nil {
		t.Fatal("missing key not detected")
	}
	if err := Check(item, 200, map[string]any{"ok": "true", "forgejo": map[string]any{}, "komodo": map[string]any{}}); err == nil {
		t.Fatal("type drift not detected")
	}
	if err := Check(item, 200, map[string]any{"ok": true, "forgejo": map[string]any{}, "komodo": map[string]any{}, "secret": "x"}); err == nil {
		t.Fatal("forbidden key not detected")
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.jsonl")
	cases := []Case{{Name: "health", Method: "GET", Path: "/health", WantStatus: []int{200}, WantKeys: []string{"ok"}}}
	if err := Save(path, cases); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].Name != "health" {
		t.Fatalf("loaded = %+v", loaded)
	}
	raw, err := json.Marshal(loaded[0])
	if err != nil || len(raw) == 0 {
		t.Fatalf("marshal = %v %v", raw, err)
	}
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}
