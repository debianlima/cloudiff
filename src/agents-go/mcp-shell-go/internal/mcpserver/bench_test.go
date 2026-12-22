package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloudiff.local/agents/mcp-shell-go/internal/config"
)

func newBenchPost(body, token string) *http.Request {
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func newBenchServer(b *testing.B) (*Server, config.Config) {
	b.Helper()
	return newTestServerTB(b, nil)
}

func BenchmarkHealth(b *testing.B) {
	s, _ := newBenchServer(b)
	req := httptest.NewRequest("GET", "/health", nil)
	rec := httptest.NewRecorder()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec.Body.Reset()
		rec.Code = 0
		s.ServeHTTP(rec, req)
	}
}

func BenchmarkHealthParallel(b *testing.B) {
	s, _ := newBenchServer(b)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/health", nil)
		for pb.Next() {
			rec.Body.Reset()
			rec.Code = 0
			s.ServeHTTP(rec, req)
		}
	})
}

func BenchmarkInitializeLocalJWT(b *testing.B) {
	s, cfg := newBenchServer(b)
	tok := localTokenTB(b, cfg, "alice", []string{"mcp-shell"}, nil)
	body := `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, newBenchPost(body, tok))
		if rec.Code != 200 {
			b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkInitializeLocalJWTParallel(b *testing.B) {
	s, cfg := newBenchServer(b)
	tok := localTokenTB(b, cfg, "alice", []string{"mcp-shell"}, nil)
	body := `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, newBenchPost(body, tok))
		}
	})
}

func BenchmarkToolsListLocalJWT(b *testing.B) {
	s, cfg := newBenchServer(b)
	tok := localTokenTB(b, cfg, "alice", []string{"mcp-shell"}, nil)
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, newBenchPost(body, tok))
		if rec.Code != 200 {
			b.Fatalf("status %d", rec.Code)
		}
	}
}

func BenchmarkToolsCallListFiles(b *testing.B) {
	s, cfg := newBenchServer(b)
	tok := localTokenTB(b, cfg, "alice", []string{"mcp-shell"}, nil)
	dir := b.TempDir()
	for i := 0; i < 10; i++ {
		name := filepath.Join(dir, "file"+string(rune('a'+i))+".txt")
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "list_files", "arguments": map[string]any{"path": dir}},
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, newBenchPost(string(payload), tok))
		if rec.Code != 200 {
			b.Fatalf("status %d", rec.Code)
		}
	}
}

func BenchmarkEmptyBody401(b *testing.B) {
	s, _ := newBenchServer(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", nil))
	}
}
