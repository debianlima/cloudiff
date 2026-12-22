// Package httpapi implements the exact HTTP surface of the Python
// cloudif-taiga-reconciler v0.4.1: four routes, Bearer auth with
// hmac.compare_digest semantics, Content-Length limits, legacy status-code
// mapping and the legacy JSON bodies.
package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"cloudiff.local/agents/taiga-reconciler/internal/py"
	"cloudiff.local/agents/taiga-reconciler/internal/reconciler"
)

// Body size limits from the Python handler (lines 304, 313, 322).
const (
	GrantMaxBody     = 8192
	DeleteMaxBody    = 4096
	ReconcileMaxBody = 200000
)

// Route patterns copied from the Python regexes.
var (
	summaryRe   = regexp.MustCompile(`^/v1/projects/([a-z0-9][a-z0-9-]{0,62})/summary$`)
	grantRe     = regexp.MustCompile(`^/v1/projects/([a-z0-9][a-z0-9-]{0,62})/access/grant$`)
	deleteRe    = regexp.MustCompile(`^/v1/projects/([a-z0-9][a-z0-9-]{0,62})/delete$`)
	reconcileRe = regexp.MustCompile(`^/v1/projects/([a-z0-9][a-z0-9-]{0,62})/reconcile$`)
)

// Service is the reconciler surface the handler depends on.
type Service interface {
	Reconcile(ctx context.Context, slug string, payload any) map[string]any
	GrantAccess(ctx context.Context, slug string, payload any) map[string]any
	DeleteProject(ctx context.Context, slug string) map[string]any
	ProjectSummary(ctx context.Context, slug, subject string, includeMembers bool) map[string]any
}

// Handler serves the legacy contract.
type Handler struct {
	service Service
	token   string
}

// New builds the HTTP handler. An empty token disables authentication for
// every protected route (the Python service refuses to start in that case;
// the handler keeps fail-closed semantics for tests).
func New(service Service, token string) *Handler {
	return &Handler{service: service, token: token}
}

func errorBody(code string) map[string]any {
	return map[string]any{"ok": false, "error": code}
}

// ServeHTTP deliberately does not use http.ServeMux: ServeMux cleans paths
// and redirects, which would diverge from the Python urlparse+regex matching.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()

	switch r.Method {
	case http.MethodGet:
		if path == "/health" {
			h.writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"service": reconciler.ServiceName,
				"version": reconciler.Version,
			})
			return
		}
		if !h.authorized(r) {
			h.writeJSON(w, http.StatusUnauthorized, errorBody("unauthorized"))
			return
		}
		if m := summaryRe.FindStringSubmatch(path); m != nil {
			subject, include := parseSummaryQuery(r.URL.RawQuery)
			res := h.service.ProjectSummary(r.Context(), m[1], subject, include)
			h.writeJSON(w, summaryStatus(res), res)
			return
		}
		h.writeJSON(w, http.StatusNotFound, errorBody("not_found"))

	case http.MethodPost:
		if !h.authorized(r) {
			h.writeJSON(w, http.StatusUnauthorized, errorBody("unauthorized"))
			return
		}
		if m := grantRe.FindStringSubmatch(path); m != nil {
			h.handleGrant(w, r, m[1])
			return
		}
		if m := deleteRe.FindStringSubmatch(path); m != nil {
			h.handleDelete(w, r, m[1])
			return
		}
		if m := reconcileRe.FindStringSubmatch(path); m != nil {
			h.handleReconcile(w, r, m[1])
			return
		}
		h.writeJSON(w, http.StatusNotFound, errorBody("not_found"))

	default:
		// BaseHTTPRequestHandler answers 501 HTML "Unsupported method" for
		// methods without a do_* handler; Go answers 501 with a JSON body.
		h.writeJSON(w, http.StatusNotImplemented, errorBody("not_implemented"))
	}
}

func (h *Handler) authorized(r *http.Request) bool {
	if h.token == "" {
		return false
	}
	got := r.Header.Get("Authorization")
	want := "Bearer " + h.token
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, body any) {
	b, err := py.MarshalCompactNoEscape(body)
	if err != nil {
		b = []byte(`{"ok":false,"error":"internal_error"}`)
		status = http.StatusInternalServerError
	}
	hdr := w.Header()
	hdr.Set("Content-Type", "application/json")
	hdr.Set("Server", reconciler.ServiceName+"/"+reconciler.Version)
	hdr.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// readJSONBody mirrors:
//
//	n = int(self.headers.get('Content-Length','0') or 0)
//	if n<1 or n>max: return 413 invalid_size
//	try: payload = json.loads(self.rfile.read(n))
//	except Exception: return 400 invalid_json
//
// Using ContentLength (instead of reading r.Body blindly) also reproduces
// Python's behavior for chunked requests: there is no Content-Length, so
// n=0 and the response is 413 invalid_size.
func readJSONBody(r *http.Request, max int64) (any, int, string) {
	n := r.ContentLength
	if n < 1 || n > max {
		return nil, http.StatusRequestEntityTooLarge, "invalid_size"
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, n))
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, http.StatusBadRequest, "invalid_json"
	}
	v, err := py.DecodeJSON(body)
	if err != nil {
		return nil, http.StatusBadRequest, "invalid_json"
	}
	return v, 0, ""
}

func (h *Handler) handleGrant(w http.ResponseWriter, r *http.Request, slug string) {
	v, status, code := readJSONBody(r, GrantMaxBody)
	if code != "" {
		h.writeJSON(w, status, errorBody(code))
		return
	}
	res := h.service.GrantAccess(r.Context(), slug, v)
	h.writeJSON(w, grantStatus(res), res)
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request, slug string) {
	v, status, code := readJSONBody(r, DeleteMaxBody)
	if code != "" {
		h.writeJSON(w, status, errorBody(code))
		return
	}
	// Python: str(payload.get('confirm_slug') or '') != slug -> 400. A
	// non-object JSON payload raises AttributeError in Python; Go treats it
	// as missing confirmation (documented divergence).
	confirm := ""
	if obj, ok := v.(map[string]any); ok {
		confirm = py.Str(py.Or(obj["confirm_slug"], ""))
	}
	if confirm != slug {
		h.writeJSON(w, http.StatusBadRequest, errorBody("invalid_confirmation"))
		return
	}
	res := h.service.DeleteProject(r.Context(), slug)
	h.writeJSON(w, deleteStatus(res), res)
}

func (h *Handler) handleReconcile(w http.ResponseWriter, r *http.Request, slug string) {
	v, status, code := readJSONBody(r, ReconcileMaxBody)
	if code != "" {
		h.writeJSON(w, status, errorBody(code))
		return
	}
	// The service receives the raw JSON value and returns invalid_payload
	// for non-objects, where Python crashed on payload['slug'] = slug.
	res := h.service.Reconcile(r.Context(), slug, v)
	h.writeJSON(w, reconcileStatus(res), res)
}

func okValue(res map[string]any) bool {
	return py.Truthy(res["ok"])
}

func errCode(res map[string]any) string {
	s, _ := res["error"].(string)
	return s
}

func summaryStatus(res map[string]any) int {
	if okValue(res) {
		return http.StatusOK
	}
	if errCode(res) == "project_not_found" {
		return http.StatusNotFound
	}
	return http.StatusBadGateway
}

func grantStatus(res map[string]any) int {
	if okValue(res) {
		return http.StatusOK
	}
	switch errCode(res) {
	case "project_not_found":
		return http.StatusNotFound
	case "invalid_slug", "invalid_payload", "invalid_username", "invalid_email", "email_required":
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func deleteStatus(res map[string]any) int {
	if okValue(res) {
		return http.StatusOK
	}
	return http.StatusBadGateway
}

func reconcileStatus(res map[string]any) int {
	if okValue(res) {
		return http.StatusOK
	}
	return http.StatusBadGateway
}

// parseSummaryQuery mirrors:
//
//	q = parse_qs(parsed.query)
//	subject = str((q.get('subject') or [''])[0])
//	include = str((q.get('include_members') or ['0'])[0]).lower() in {'1','true','yes'}
func parseSummaryQuery(raw string) (string, bool) {
	q := parseQuery(raw)
	subject := ""
	if vs := q["subject"]; len(vs) > 0 {
		subject = vs[0]
	}
	includeRaw := "0"
	if vs := q["include_members"]; len(vs) > 0 {
		includeRaw = vs[0]
	}
	switch strings.ToLower(includeRaw) {
	case "1", "true", "yes":
		return subject, true
	}
	return subject, false
}

// parseQuery mirrors urllib.parse.parse_qs with keep_blank_values=False and
// Python 3.10+ separator '&' (semicolons are not separators).
func parseQuery(raw string) map[string][]string {
	out := map[string][]string{}
	if raw == "" {
		return out
	}
	for _, field := range strings.Split(raw, "&") {
		if field == "" {
			continue
		}
		name, value, _ := strings.Cut(field, "=")
		name = percentDecode(name)
		value = percentDecode(value)
		if value == "" {
			continue
		}
		out[name] = append(out[name], value)
	}
	return out
}

// percentDecode mirrors urllib.parse.unquote_plus: '+' becomes a space,
// valid %XX escapes are decoded, invalid escapes stay verbatim and invalid
// UTF-8 sequences become U+FFFD.
func percentDecode(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b.WriteByte(hexVal(s[i+1])<<4 | hexVal(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return strings.ToValidUTF8(b.String(), "\uFFFD")
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}
