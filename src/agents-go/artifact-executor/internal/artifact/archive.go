package artifact

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Fetcher retrieves the project archive from the Forja agent.
type Fetcher interface {
	Fetch(ctx context.Context, slug, ref, expectedSHA string) ([]byte, error)
}

// HTTPFetcher talks to the Forja `/project/archive` endpoint with the internal
// bearer token.
type HTTPFetcher struct {
	BaseURL  string
	Token    string
	MaxBytes int64
	Attempts int
	Client   *http.Client
}

func (f *HTTPFetcher) Fetch(ctx context.Context, slug, ref, expectedSHA string) ([]byte, error) {
	if f.Token == "" {
		return nil, artifactError("forja_token_missing", "O executor não possui credencial interna para archive.", "", 503, nil)
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: defaultArchiveTimeout}
	}
	attempts := f.Attempts
	if attempts < 1 {
		attempts = 1
	}
	maxBytes := f.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 64 * 1024 * 1024
	}
	query := url.Values{}
	query.Set("project_slug", slug)
	query.Set("ref", ref)
	target := strings.TrimRight(f.BaseURL, "/") + "/project/archive?" + query.Encode()
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", "Bearer "+f.Token)
		request.Header.Set("X-CloudIF-Token", f.Token)
		request.Header.Set("Accept", "application/x-tar")
		response, err := client.Do(request)
		if err != nil {
			lastErr = err
			continue
		}
		if response.StatusCode >= 500 {
			response.Body.Close()
			lastErr = fmt.Errorf("archive_http_%d", response.StatusCode)
			continue
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, artifactError("archive_fetch_failed", "O archive Forgejo não pôde ser obtido.", "", 502, map[string]any{"httpStatus": response.StatusCode})
		}
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
		headerSHA := strings.ToLower(strings.TrimSpace(response.Header.Get("X-Archive-SHA256")))
		response.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if int64(len(raw)) > maxBytes {
			return nil, artifactError("archive_too_large", "O archive excede 64 MiB.", "", 422, nil)
		}
		actual := sha256Hex(raw)
		if subtle.ConstantTimeCompare([]byte(actual), []byte(expectedSHA)) != 1 ||
			(headerSHA != "" && subtle.ConstantTimeCompare([]byte(headerSHA), []byte(expectedSHA)) != 1) {
			return nil, artifactError("archive_digest_mismatch", "O archive mudou após o plano de build.", "", 409,
				map[string]any{"expected": expectedSHA, "actual": actual})
		}
		return raw, nil
	}
	return nil, artifactError("archive_fetch_failed", "O archive Forgejo não pôde ser obtido.", "", 502,
		map[string]any{"error": fmt.Sprint(lastErr)})
}

func newArchiveReader(raw []byte) (io.Reader, error) {
	switch {
	case len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b:
		return gzip.NewReader(bytes.NewReader(raw))
	case len(raw) >= 3 && raw[0] == 'B' && raw[1] == 'Z' && raw[2] == 'h':
		return bzip2.NewReader(bytes.NewReader(raw)), nil
	default:
		return bytes.NewReader(raw), nil
	}
}

// safeExtract unpacks a tar archive into destination, strips a single leading
// root directory, filters private files and enforces the size/entry limits.
// It returns the sorted list of extracted relative files.
func safeExtract(raw []byte, destination string) ([]string, error) {
	// First pass: count entries and detect a common root.
	first, err := newArchiveReader(raw)
	if err != nil {
		return nil, artifactError("invalid_archive", "O archive não pôde ser lido.", "", 400, nil)
	}
	names := []string{}
	reader := tar.NewReader(first)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, artifactError("invalid_archive", "O archive não pôde ser lido.", "", 400, nil)
		}
		names = append(names, header.Name)
		if len(names) > 25000 {
			return nil, artifactError("archive_file_limit", "O archive está vazio ou excede 25.000 entradas.", "", 422, nil)
		}
	}
	if len(names) == 0 {
		return nil, artifactError("archive_file_limit", "O archive está vazio ou excede 25.000 entradas.", "", 422, nil)
	}
	roots := map[string]struct{}{}
	for _, name := range names {
		trimmed := strings.TrimPrefix(name, "./")
		if trimmed == "" {
			continue
		}
		root := strings.SplitN(trimmed, "/", 2)[0]
		roots[root] = struct{}{}
	}
	stripRoot := len(roots) == 1

	second, err := newArchiveReader(raw)
	if err != nil {
		return nil, artifactError("invalid_archive", "O archive não pôde ser lido.", "", 400, nil)
	}
	reader = tar.NewReader(second)
	files := []string{}
	var total int64
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, artifactError("invalid_archive", "O archive não pôde ser lido.", "", 400, nil)
		}
		parts := strings.Split(strings.Trim(header.Name, "/"), "/")
		if stripRoot && len(parts) > 0 {
			parts = parts[1:]
		}
		if len(parts) == 0 || (len(parts) == 1 && parts[0] == "") {
			continue
		}
		for _, part := range parts {
			if part == "" || part == "." || part == ".." {
				return nil, artifactError("unsafe_archive_entry", "O archive contém caminhos, links ou dispositivos inseguros.", "", 422, nil)
			}
		}
		rel := strings.Join(parts, "/")
		switch header.Typeflag {
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, artifactError("unsafe_archive_entry", "O archive contém caminhos, links ou dispositivos inseguros.", "", 422, nil)
		case tar.TypeDir:
			if err := os.MkdirAll(filepath.Join(destination, filepath.FromSlash(rel)), 0o755); err != nil {
				return nil, err
			}
			continue
		case tar.TypeReg:
		default:
			continue
		}
		if strings.HasPrefix(rel, ".git/") || isPrivatePath(rel) {
			continue
		}
		total += header.Size
		if total > 256*1024*1024 {
			return nil, artifactError("archive_unpacked_limit", "O archive excede 256 MiB descompactado.", "", 422, nil)
		}
		target := filepath.Join(destination, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(rel, ".sh") {
			mode = 0o755
		}
		handle, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(handle, io.LimitReader(reader, header.Size)); err != nil {
			handle.Close()
			return nil, artifactError("archive_read_failed", "Uma entrada do archive não pôde ser lida.", "", 422, nil)
		}
		if err := handle.Close(); err != nil {
			return nil, err
		}
		files = append(files, rel)
	}
	sort.Strings(files)
	return files, nil
}
