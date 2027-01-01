package artifact

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSafeExtractStripsRootAndFiltersPrivate(t *testing.T) {
	archive := tarGz(t, map[string]string{
		"repo-main/site/index.html":  "<h1>ok</h1>",
		"repo-main/.env":             "SECRET=1",
		"repo-main/secrets/db.txt":   "x",
		"repo-main/keys/deploy.pem":  "x",
		"repo-main/scripts/build.sh": "#!/bin/sh\necho ok\n",
		"repo-main/assets/logo.svg":  "<svg/>",
	})
	destination := t.TempDir()
	files, err := safeExtract(archive, destination)
	if err != nil {
		t.Fatalf("safeExtract: %v", err)
	}
	if len(files) != 4 {
		t.Fatalf("expected 4 files, got %v", files)
	}
	expected := []string{"assets/logo.svg", "scripts/build.sh", "secrets/db.txt", "site/index.html"}
	for index, name := range expected {
		if files[index] != name {
			t.Fatalf("files[%d]=%q want %q (%v)", index, files[index], name, files)
		}
	}
	info, err := os.Stat(filepath.Join(destination, "scripts", "build.sh"))
	if err != nil {
		t.Fatalf("stat script: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("script must be executable: %v", info.Mode())
	}
	for _, private := range []string{".env", "keys/deploy.pem"} {
		if _, err := os.Stat(filepath.Join(destination, private)); !os.IsNotExist(err) {
			t.Fatalf("private file %s must not be extracted", private)
		}
	}
}

func TestSafeExtractRejectsUnsafeEntries(t *testing.T) {
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(gzipWriter)
	for _, name := range []string{"repo-main/a.txt", "../escape.txt"} {
		header := &tar.Header{Name: name, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		_, _ = writer.Write([]byte("x"))
	}
	_ = writer.Close()
	_ = gzipWriter.Close()

	_, err := safeExtract(buffer.Bytes(), t.TempDir())
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "unsafe_archive_entry" {
		t.Fatalf("expected unsafe_archive_entry, got %v", err)
	}

	var linkBuffer bytes.Buffer
	linkGzip := gzip.NewWriter(&linkBuffer)
	linkWriter := tar.NewWriter(linkGzip)
	linkHeader := &tar.Header{Name: "repo-main/link", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink, Mode: 0o777}
	if err := linkWriter.WriteHeader(linkHeader); err != nil {
		t.Fatal(err)
	}
	_ = linkWriter.Close()
	_ = linkGzip.Close()
	_, err = safeExtract(linkBuffer.Bytes(), t.TempDir())
	if !errors.As(err, &contractErr) || contractErr.Code != "unsafe_archive_entry" {
		t.Fatalf("expected unsafe_archive_entry for symlink, got %v", err)
	}
}

func TestSafeExtractEmptyArchive(t *testing.T) {
	archive := tarGz(t, map[string]string{})
	_, err := safeExtract(archive, t.TempDir())
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "archive_file_limit" {
		t.Fatalf("expected archive_file_limit, got %v", err)
	}
}

func TestHTTPFetcherContract(t *testing.T) {
	archive := tarGz(t, map[string]string{"repo/site/index.html": "ok"})
	digest := sha256Hex(archive)
	var lastQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQuery = r.URL.RawQuery
		if r.Header.Get("Authorization") != "Bearer forja-token" || r.Header.Get("X-CloudIF-Token") != "forja-token" {
			t.Errorf("missing internal token: %v", r.Header)
		}
		if r.Header.Get("Accept") != "application/x-tar" {
			t.Errorf("Accept: %s", r.Header.Get("Accept"))
		}
		w.Header().Set("X-Archive-SHA256", digest)
		_, _ = w.Write(archive)
	}))
	defer server.Close()

	fetcher := &HTTPFetcher{BaseURL: server.URL, Token: "forja-token", Attempts: 1}
	raw, err := fetcher.Fetch(context.Background(), testSlug, "main", digest)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if sha256Hex(raw) != digest {
		t.Fatalf("payload changed")
	}
	if lastQuery != "project_slug="+testSlug+"&ref=main" {
		t.Fatalf("query drifted: %s", lastQuery)
	}

	if _, err := fetcher.Fetch(context.Background(), testSlug, "main", sha256Hex([]byte("other"))); err == nil {
		t.Fatalf("digest mismatch must fail")
	} else {
		var contractErr *Error
		if !errors.As(err, &contractErr) || contractErr.Code != "archive_digest_mismatch" || contractErr.Status != 409 {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}

func TestHTTPFetcherErrors(t *testing.T) {
	missingToken := &HTTPFetcher{BaseURL: "http://127.0.0.1:1"}
	_, err := missingToken.Fetch(context.Background(), testSlug, "main", sha256Hex(nil))
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "forja_token_missing" || contractErr.Status != 503 {
		t.Fatalf("expected forja_token_missing, got %v", err)
	}

	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer notFound.Close()
	_, err = (&HTTPFetcher{BaseURL: notFound.URL, Token: "t", Attempts: 1}).Fetch(context.Background(), testSlug, "main", sha256Hex(nil))
	if !errors.As(err, &contractErr) || contractErr.Code != "archive_fetch_failed" || contractErr.Status != 502 {
		t.Fatalf("expected archive_fetch_failed, got %v", err)
	}

	attempts := 0
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("archive"))
	}))
	defer flaky.Close()
	raw, err := (&HTTPFetcher{BaseURL: flaky.URL, Token: "t", Attempts: 2}).Fetch(context.Background(), testSlug, "main", sha256Hex([]byte("archive")))
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if string(raw) != "archive" || attempts != 2 {
		t.Fatalf("retry did not recover: attempts=%d raw=%q", attempts, raw)
	}
}

func TestHTTPFetcherTooLarge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), 64))
	}))
	defer server.Close()
	_, err := (&HTTPFetcher{BaseURL: server.URL, Token: "t", Attempts: 1, MaxBytes: 32}).Fetch(context.Background(), testSlug, "main", sha256Hex(nil))
	var contractErr *Error
	if !errors.As(err, &contractErr) || contractErr.Code != "archive_too_large" {
		t.Fatalf("expected archive_too_large, got %v", err)
	}
}
