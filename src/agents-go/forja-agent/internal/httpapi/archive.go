package httpapi

import (
	"context"
	"io"
	"net/http"
	"os"
	"strconv"
)

// handleArchive streams GET /project/archive. The service validates, fetches
// and verifies the tarball into a temporary file; this layer only adds the
// headers the Python agent sends and copies the bytes.
func (s *Server) handleArchive(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	archive, status, body := s.svc.ProjectArchive(ctx, r.URL.Query())
	if archive == nil {
		writeJSON(w, r, status, body)
		return
	}
	defer os.Remove(archive.Path)

	file, err := os.Open(archive.Path)
	if err != nil {
		writeJSON(w, r, http.StatusBadGateway, map[string]any{"ok": false, "error": "archive_unavailable"})
		return
	}
	defer file.Close()

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-CloudIF-Project", archive.Project)
	w.Header().Set("X-CloudIF-Ref", archive.Ref)
	w.Header().Set("X-CloudIF-SHA256", archive.SHA256)
	w.Header().Set("Content-Length", strconv.FormatInt(archive.Size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, file); err != nil {
		s.log.WarnContext(ctx, "archive stream interrupted", "project_slug", archive.Project, "error", err)
	}
}
