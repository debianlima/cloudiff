package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func lookupGroupIDForTest(name string) (int, error) {
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(g.Gid)
}

func fixedNow(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func writeEnvFile(t *testing.T, url string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "remote-gateway.env")
	body := fmt.Sprintf("CLOUDIF_REMOTE_PORTAL_INTERNAL_URL=%s\nCLOUDIF_REMOTE_GATEWAY_TOKEN=test-token\n", url)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func tempStdout(t *testing.T) (*os.File, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stdout")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, p
}

func TestRunOnceSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "denied", 403)
			return
		}
		fmt.Fprint(w, `{"ok":true,"secrets_exposed":false,"leases":[{"gateway_user":"cifremote173","lease_id":"rga_1","project_slug":"cpuhub","ssh_public_key":"ssh-ed25519 AAAA","ssh_fingerprint":"SHA256:x","targets_json":"[]","expires_at":1797820174}]}`)
	}))
	defer srv.Close()
	env := writeEnvFile(t, srv.URL)
	cache := filepath.Join(t.TempDir(), "leases.json")
	out, outPath := tempStdout(t)

	opts := defaultOptions()
	opts.EnvFile, opts.CacheFile, opts.Group, opts.Once = env, cache, "", true
	opts.Now = fixedNow(time.Unix(1797819374, 0))
	opts.Stdout = out
	if code := run(opts); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	got, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"fetched_at":1797819374,"leases":[{"gateway_user":"cifremote173","lease_id":"rga_1","project_slug":"cpuhub","ssh_public_key":"ssh-ed25519 AAAA","ssh_fingerprint":"SHA256:x","targets_json":"[]","expires_at":1797820174}]}` + "\n"
	if string(got) != want {
		t.Fatalf("cache:\n got %s\nwant %s", got, want)
	}
	logged, _ := os.ReadFile(outPath)
	if len(logged) != 0 {
		t.Fatalf("success must be silent, got %q", logged)
	}
}

func TestRunFailureClassAndCachePreserved(t *testing.T) {
	var status int32 = 500
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&status) != 200 {
			http.Error(w, "boom", int(atomic.LoadInt32(&status)))
			return
		}
		fmt.Fprint(w, `{"ok":true,"secrets_exposed":false,"leases":[]}`)
	}))
	defer srv.Close()
	env := writeEnvFile(t, srv.URL)
	dir := t.TempDir()
	cache := filepath.Join(dir, "leases.json")
	if err := os.WriteFile(cache, []byte("previous\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	out, outPath := tempStdout(t)

	opts := defaultOptions()
	opts.EnvFile, opts.CacheFile, opts.Group, opts.Once = env, cache, "", true
	opts.Stdout = out
	if code := run(opts); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	logged, _ := os.ReadFile(outPath)
	if string(logged) != "remote_gateway_sync_failed=HTTPError\n" {
		t.Fatalf("log = %q", logged)
	}
	got, _ := os.ReadFile(cache)
	if string(got) != "previous\n" {
		t.Fatalf("cache modified on failure: %q", got)
	}

	// Recovery: next run writes a fresh cache and logs nothing.
	atomic.StoreInt32(&status, 200)
	out2, outPath2 := tempStdout(t)
	opts.Stdout = out2
	if code := run(opts); code != 0 {
		t.Fatalf("recovery exit = %d, want 0", code)
	}
	logged2, _ := os.ReadFile(outPath2)
	if len(logged2) != 0 {
		t.Fatalf("recovery log = %q", logged2)
	}
	got, _ = os.ReadFile(cache)
	if !strings.Contains(string(got), `"leases":[]`) {
		t.Fatalf("cache after recovery = %q", got)
	}
}

func TestRunMissingTokenKeyError(t *testing.T) {
	env := filepath.Join(t.TempDir(), "gw.env")
	if err := os.WriteFile(env, []byte("CLOUDIF_REMOTE_PORTAL_INTERNAL_URL=http://127.0.0.1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, outPath := tempStdout(t)
	opts := defaultOptions()
	opts.EnvFile, opts.CacheFile, opts.Group, opts.Once = env, filepath.Join(t.TempDir(), "leases.json"), "", true
	opts.Stdout = out
	if code := run(opts); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	logged, _ := os.ReadFile(outPath)
	if string(logged) != "remote_gateway_sync_failed=KeyError\n" {
		t.Fatalf("log = %q", logged)
	}
}

func TestRunMissingEnvFile(t *testing.T) {
	opts := defaultOptions()
	opts.EnvFile = filepath.Join(t.TempDir(), "nope.env")
	opts.CacheFile = filepath.Join(t.TempDir(), "leases.json")
	opts.Group = ""
	opts.Once = true
	if code := run(opts); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
}

func TestRunIterations(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		fmt.Fprint(w, `{"ok":true,"secrets_exposed":false,"leases":[]}`)
	}))
	defer srv.Close()
	env := writeEnvFile(t, srv.URL)
	out, _ := tempStdout(t)
	opts := defaultOptions()
	opts.EnvFile, opts.CacheFile, opts.Group = env, filepath.Join(t.TempDir(), "leases.json"), ""
	opts.Iterations = 3
	opts.Interval = time.Millisecond
	opts.Stdout = out
	if code := run(opts); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Fatalf("hits = %d, want 3", got)
	}
}

func TestRunIterationsFailureExitCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":false,"secrets_exposed":false,"leases":[]}`)
	}))
	defer srv.Close()
	env := writeEnvFile(t, srv.URL)
	out, outPath := tempStdout(t)
	opts := defaultOptions()
	opts.EnvFile, opts.CacheFile, opts.Group = env, filepath.Join(t.TempDir(), "leases.json"), ""
	opts.Iterations = 2
	opts.Interval = time.Millisecond
	opts.Stdout = out
	if code := run(opts); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	logged, _ := os.ReadFile(outPath)
	if string(logged) != "remote_gateway_sync_failed=RuntimeError\nremote_gateway_sync_failed=RuntimeError\n" {
		t.Fatalf("log = %q", logged)
	}
}

func BenchmarkCycle(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"secrets_exposed":false,"leases":[{"gateway_user":"cifremote173","lease_id":"rga_9ad17a45a775475993450afd","project_slug":"cpuhub","ssh_public_key":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleKeyBlobForBenchmarkOnly000000 test","ssh_fingerprint":"SHA256:WPCxJrRkmGNwCmWbrKLyDnU8IKM83kVthizWReKSD2s","targets_json":"[{\"id\":\"forgejo_ssh\",\"label\":\"Forgejo · Git por SSH\",\"connector\":\"direct\",\"gateway_host\":\"10.62.91.2\",\"gateway_port\":2222,\"upstream_host\":\"10.62.91.2\",\"upstream_port\":2222,\"local_port\":12222,\"auth\":\"Chave SSH cadastrada no Forgejo\"}]","expires_at":1797820174}]}`)
	}))
	defer srv.Close()
	dir := b.TempDir()
	envPath := filepath.Join(dir, "gw.env")
	if err := os.WriteFile(envPath, []byte("CLOUDIF_REMOTE_PORTAL_INTERNAL_URL="+srv.URL+"\nCLOUDIF_REMOTE_GATEWAY_TOKEN=t\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	cfg, err := LoadEnv(envPath)
	if err != nil {
		b.Fatal(err)
	}
	opts := defaultOptions()
	opts.CacheFile = filepath.Join(dir, "leases.json")
	opts.Group = ""
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := cycle(cfg, opts); err != nil {
			b.Fatal(err)
		}
	}
}
