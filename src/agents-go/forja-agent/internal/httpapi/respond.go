package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// writeJSON writes the legacy JSON response shape: indented with two spaces,
// UTF-8 without ASCII escaping, Content-Type application/json; charset=utf-8
// and Cache-Control: no-store. The Python agent does not send
// X-Content-Type-Options on JSON responses; neither does this handler.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(payload); err != nil {
		status = http.StatusInternalServerError
		payload = map[string]any{"ok": false, "error": "encoding_failed"}
		buf.Reset()
		encoder = json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(payload)
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// readJSON decodes a JSON object body. A non-object body is rejected the same
// way the legacy agent rejects invalid JSON (the Python code assumes a dict).
func readJSON(w http.ResponseWriter, r *http.Request, limit int64) (map[string]any, bool) {
	if r.Body == nil {
		return map[string]any{}, true
	}
	reader := io.LimitReader(r.Body, limit+1)
	raw, err := io.ReadAll(reader)
	if err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "detail": err.Error()})
		return nil, false
	}
	if int64(len(raw)) > limit {
		writeJSON(w, r, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "body_too_large"})
		return nil, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, true
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "detail": err.Error()})
		return nil, false
	}
	object, ok := payload.(map[string]any)
	if !ok {
		writeJSON(w, r, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "detail": "body must be a JSON object"})
		return nil, false
	}
	return object, true
}

// readRaw reads a bounded raw body for the artifact staging endpoint.
func readRaw(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errBodyTooLarge
	}
	return raw, nil
}

var errBodyTooLarge = fmt.Errorf("body_too_large")

func errorBody(code string) map[string]any { return map[string]any{"ok": false, "error": code} }

// canonicalRoute collapses dynamic and unknown paths so metrics stay bounded.
// Only documented routes get their own label; anything else shares "other".
func canonicalRoute(method, path string) string {
	switch {
	case strings.HasPrefix(path, "/webhook/forgejo/"):
		return method + " /webhook/forgejo/{slug}"
	case strings.HasPrefix(path, "/webhook/komodo/"):
		return method + " /webhook/komodo/{slug}"
	}
	canonical := path
	switch {
	case path == "/proposals":
		canonical = "/project/proposals"
	case path == "/proposal":
		canonical = "/project/proposal"
	case strings.HasPrefix(path, "/proposal/"):
		canonical = "/project" + path
	case strings.HasPrefix(path, "/release/"):
		canonical = "/project" + path
	}
	if _, known := knownRoutes[canonical]; known {
		return method + " " + canonical
	}
	return method + " other"
}

var knownRoutes = map[string]struct{}{
	"/health": {}, "/healthz": {}, "/readyz": {}, "/metrics": {},
	"/status": {}, "/projects": {}, "/proposals": {}, "/proposal": {},
	"/project/status": {}, "/project/proposals": {}, "/project/proposal": {}, "/project/archive": {},
	"/project/file/history": {}, "/project/file/commit": {}, "/project/file/rollback": {}, "/project/file/debug": {},
	"/project/import-bundle": {},
	"/project/ensure":        {}, "/project/rollback": {}, "/forgejo/ensure-repo": {}, "/forgejo/ensure-webhook": {},
	"/komodo/ensure-webhook": {}, "/komodo/trigger": {},
	"/project/release/prepare": {}, "/project/release/finalize": {},
	"/identity/lookup": {}, "/project/membership/reconcile": {},
	"/project/proposal/create": {}, "/project/proposal/ready-for-review": {},
	"/project/proposal/close": {}, "/project/proposal/delete-branch": {},
	"/project/proposal/action": {}, "/project/proposal/merge": {},
	"/project/proposal/change-set/create": {}, "/project/proposal/artifact/stage": {},
}
