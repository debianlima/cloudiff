package artifact

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"

	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testSyftImage  = "cgr.dev/chainguard/syft@sha256:" + "11" + "11111111111111111111111111111111111111111111111111111111111111"
	testTrivyImage = "cgr.dev/chainguard/trivy@sha256:" + "22" + "22222222222222222222222222222222222222222222222222222222222222"
)

const (
	cleanSBOM   = `{"bomFormat":"CycloneDX","specVersion":"1.5","components":[{"name":"nginx"},{"name":"libc"}]}`
	cleanScan   = `{"Results":[{"Vulnerabilities":[{"Severity":"LOW"}]}]}`
	blockedScan = `{"Results":[{"Vulnerabilities":[{"Severity":"HIGH"},{"Severity":"LOW"}]}]}`
)

func testCatalogPath(t *testing.T) string {
	t.Helper()
	return filepath.Join("testdata", "toolchain-catalog-v1.json")
}

func testOptions(t *testing.T) Options {
	t.Helper()
	root := t.TempDir()
	return Options{
		Bind:             "127.0.0.1",
		Port:             18216,
		Token:            "test-token",
		StaticPolicyBase: StaticPolicyBase,
		Sites:            map[string]string{},
		SyftImage:        testSyftImage,
		TrivyImage:       testTrivyImage,
		ScanEnvFile:      filepath.Join(root, "no-scanner-env"),
		TrivyCache:       filepath.Join(root, "trivy-cache"),
		ArtifactRoot:     filepath.Join(root, "artifacts"),
		MultiserviceRoot: filepath.Join(root, "multiservice"),
		StateRoot:        filepath.Join(root, "state"),
		ToolchainCatalog: testCatalogPath(t),
		SigningKey:       filepath.Join(root, "signing.key"),
		SigningPublicKey: filepath.Join(root, "signing.pub.pem"),
		ForjaURL:         "http://127.0.0.1:18095",
		ForjaToken:       "forja-token",
		TagPrefix:        "cloudif-static",
		MaxServices:      16,
		MaxHooks:         32,
		MaxArchiveBytes:  64 * 1024 * 1024,
		MaxBodyBytes:     1024 * 1024,
		RequestTimeout:   30 * time.Second,
	}
}

func newTestEngine(t *testing.T, deps Dependencies) *Engine {
	t.Helper()
	options := testOptions(t)
	engine, err := NewEngine(options, deps)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return engine
}

func fixedClock() func() time.Time {
	instant := time.Unix(1765000000, 0)
	return func() time.Time { return instant }
}

func noSleep(time.Duration) {}

// fakeRunner records argv and delegates responses.
type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	fn    func(argv []string) (Result, error)
}

func (f *fakeRunner) Run(_ context.Context, argv []string, _ time.Duration) (Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(argv)
	}
	return Result{ExitCode: 0}, nil
}

func (f *fakeRunner) recorded() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func writeOutFile(argv []string, name, content string) error {
	var outDir string
	for index, item := range argv {
		if item == "-v" && index+1 < len(argv) && strings.HasSuffix(argv[index+1], ":/out") {
			outDir = strings.TrimSuffix(argv[index+1], ":/out")
		}
	}
	if outDir == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(outDir, name), []byte(content), 0o644)
}

func dockerRunner(sbom, scan string) *fakeRunner {
	return &fakeRunner{fn: func(argv []string) (Result, error) {
		if len(argv) < 3 || argv[0] != "docker" {
			return Result{ExitCode: 0}, nil
		}
		switch argv[1] {
		case "build":
			return Result{ExitCode: 0}, nil
		case "image":
			if argv[2] == "inspect" {
				return Result{ExitCode: 0, Stdout: []byte("sha256:" + strings.Repeat("a", 64) + "\n")}, nil
			}
		case "inspect":
			if strings.Contains(strings.Join(argv, " "), "{{.State.Running}}") {
				return Result{ExitCode: 0, Stdout: []byte("true\n")}, nil
			}
			return Result{ExitCode: 0, Stdout: []byte("true\n")}, nil
		case "run":
			joined := strings.Join(argv, " ")
			if strings.Contains(joined, "cyclonedx-json=/out/sbom.cdx.json") {
				if err := writeOutFile(argv, "sbom.cdx.json", sbom); err != nil {
					return Result{}, err
				}
			}
			if strings.Contains(joined, "/out/trivy.json") {
				if err := writeOutFile(argv, "trivy.json", scan); err != nil {
					return Result{}, err
				}
			}
			return Result{ExitCode: 0}, nil
		}
		return Result{ExitCode: 0}, nil
	}}
}

type fakeFetcher struct {
	mu   sync.Mutex
	raw  []byte
	err  error
	call int
}

func (f *fakeFetcher) Fetch(_ context.Context, _, _, _ string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call++
	return f.raw, f.err
}

func loadJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var value map[string]any
	if err := decodeJSONBytes(raw, &value); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return value
}

func canonicalString(t *testing.T, value any) string {
	t.Helper()
	raw, err := marshalJSON(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func assertSameJSON(t *testing.T, label string, want, got any) {
	t.Helper()
	wantText := canonicalString(t, want)
	gotText := canonicalString(t, got)
	if wantText != gotText {
		t.Fatalf("%s mismatch\nwant: %s\ngot:  %s", label, wantText, gotText)
	}
}

func writeEphemeralSigningKeys(t *testing.T, privatePath, publicPath string) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatalf("marshal private: %v", err)
	}
	privatePEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(privatePath, privatePEM, 0o600); err != nil {
		t.Fatalf("write private: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		t.Fatalf("marshal public: %v", err)
	}
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	if err := os.WriteFile(publicPath, publicPEM, 0o644); err != nil {
		t.Fatalf("write public: %v", err)
	}
}

// tarGz builds a gzipped tar with the provided entries.
func tarGz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, content := range entries {
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(name, "/") {
			header = &tar.Header{Name: name, Mode: 0o755, Typeflag: tar.TypeDir}
			if err := tarWriter.WriteHeader(header); err != nil {
				t.Fatalf("tar header: %v", err)
			}
			continue
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tarWriter.Write([]byte(content)); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buffer.Bytes()
}

func writeSite(t *testing.T, root, slug string) string {
	t.Helper()
	site := filepath.Join(root, "sites", slug)
	if err := os.MkdirAll(site, 0o755); err != nil {
		t.Fatalf("mkdir site: %v", err)
	}
	if err := os.WriteFile(filepath.Join(site, "index.html"), []byte("<h1>ok</h1>"), 0o644); err != nil {
		t.Fatalf("write site: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(site, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(site, "assets", "app.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatalf("write asset: %v", err)
	}
	return site
}

func findCall(calls [][]string, prefix ...string) []string {
	for _, call := range calls {
		if len(call) < len(prefix) {
			continue
		}
		match := true
		for index, part := range prefix {
			if call[index] != part {
				match = false
				break
			}
		}
		if match {
			return call
		}
	}
	return nil
}

func TestDecodeJSONBytesPreservesNumbers(t *testing.T) {
	var value map[string]any
	if err := decodeJSONBytes([]byte(`{"a":3,"b":1.5}`), &value); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if text := canonicalString(t, value); text != `{"a":3,"b":1.5}` {
		t.Fatalf("canonical: %s", text)
	}
}
