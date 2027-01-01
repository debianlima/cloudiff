// Package api implements the read-only HTTP surface of
// cloudif-access-api.py: /health (source allowlist only) and /v1/summary,
// /v1/hosts, /v1/routes (source allowlist + Bearer token + days clamp).
package api

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/access-telemetry-go/internal/config"
	"cloudiff.local/agents/access-telemetry-go/internal/jsonx"
	"cloudiff.local/agents/access-telemetry-go/internal/store"
)

const queryTimeout = 15 * time.Second

// Server is the http.Handler for the access telemetry API.
type Server struct {
	cfg    config.API
	openDB func(string) (*sql.DB, error)
}

// New builds a Server for cfg.
func New(cfg config.API) *Server {
	return &Server{cfg: cfg, openDB: store.OpenAPIRO}
}

// ServeHTTP mirrors do_GET in the Python implementation, including the order
// of checks (method, path, source, auth, days) and the exact JSON bodies.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeUnsupportedMethod(w, r)
		return
	}
	allowed := s.cfg.IsAllowed(remoteIP(r.RemoteAddr))
	path := rawPath(r)
	if path == "/health" {
		if !allowed {
			writeError(w, http.StatusForbidden, "source_denied")
			return
		}
		s.handleHealth(w, r)
		return
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "source_denied")
		return
	}
	if !authorized(r.Header.Get("Authorization"), s.cfg.Token) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	days, err := parseDaysQuery(r.URL.RawQuery)
	if err != nil {
		// Python raises ValueError and drops the connection here; the Go port
		// returns a documented 400 JSON error instead of a TCP reset.
		writeError(w, http.StatusBadRequest, "invalid_days")
		return
	}
	switch path {
	case "/v1/summary":
		s.handleSummary(w, r, days)
	case "/v1/hosts":
		s.handleHosts(w, r, days)
	case "/v1/routes":
		s.handleRoutes(w, r, days)
	default:
		writeError(w, http.StatusNotFound, "not_found")
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	db, err := s.openDB(s.cfg.DB)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	defer db.Close()
	meta, err := store.Meta(ctx, db)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	lastParsed := "0"
	if raw, ok := meta["last_parsed"]; ok {
		lit, ok := pyIntLiteral(raw)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "db_unavailable")
			return
		}
		lastParsed = lit
	}
	j := jsonx.New()
	j.Byte('{')
	j.Key("ok")
	j.Bool(true)
	j.Byte(',')
	j.Key("service")
	j.String("cloudif-access-telemetry")
	j.Byte(',')
	j.Key("last_run")
	if v, ok := meta["last_run"]; ok {
		j.String(v)
	} else {
		j.Null()
	}
	j.Byte(',')
	j.Key("last_parsed")
	j.Number(lastParsed)
	j.Byte('}')
	writeJSON(w, http.StatusOK, j.Bytes())
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request, days int) {
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	db, err := s.openDB(s.cfg.DB)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	defer db.Close()
	sum, err := store.QuerySummary(ctx, db, days)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	j := jsonx.New()
	j.Byte('{')
	j.Key("ok")
	j.Bool(true)
	j.Byte(',')
	j.Key("days")
	j.Int64(int64(days))
	j.Byte(',')
	j.Key("summary")
	j.Byte('{')
	j.Key("requests")
	j.Int64(sum.Requests)
	j.Byte(',')
	j.Key("unique_visitors")
	j.Int64(sum.UniqueVisitors)
	j.Byte(',')
	j.Key("bytes")
	j.Int64(sum.Bytes)
	j.Byte(',')
	j.Key("hosts")
	j.Int64(sum.Hosts)
	j.Byte(',')
	j.Key("public_requests")
	writeNullInt(j, sum.PublicRequests)
	j.Byte(',')
	j.Key("internal_requests")
	writeNullInt(j, sum.InternalRequests)
	j.Byte('}')
	j.Byte('}')
	writeJSON(w, http.StatusOK, j.Bytes())
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request, days int) {
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	db, err := s.openDB(s.cfg.DB)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	defer db.Close()
	rows, err := store.QueryHosts(ctx, db, days)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	j := jsonx.New()
	j.Byte('{')
	j.Key("ok")
	j.Bool(true)
	j.Byte(',')
	j.Key("days")
	j.Int64(int64(days))
	j.Byte(',')
	j.Key("hosts")
	j.Byte('[')
	for i, row := range rows {
		if i > 0 {
			j.Byte(',')
		}
		j.Byte('{')
		j.Key("host")
		writeNullString(j, row.Host)
		j.Byte(',')
		j.Key("requests")
		writeNullInt(j, row.Requests)
		j.Byte(',')
		j.Key("unique_visitors")
		writeNullInt(j, row.UniqueVisitors)
		j.Byte(',')
		j.Key("bytes")
		writeNullInt(j, row.Bytes)
		j.Byte(',')
		j.Key("errors")
		writeNullInt(j, row.Errors)
		j.Byte(',')
		j.Key("public_requests")
		writeNullInt(j, row.PublicRequests)
		j.Byte(',')
		j.Key("internal_requests")
		writeNullInt(j, row.InternalRequests)
		j.Byte(',')
		j.Key("public_errors")
		writeNullInt(j, row.PublicErrors)
		j.Byte(',')
		j.Key("internal_errors")
		writeNullInt(j, row.InternalErrors)
		j.Byte(',')
		j.Key("public_unique_visitors")
		writeNullInt(j, row.PublicUniqueVisitors)
		j.Byte(',')
		j.Key("internal_unique_visitors")
		writeNullInt(j, row.InternalUniqueVisitors)
		j.Byte(',')
		j.Key("last_seen")
		writeNullString(j, row.LastSeen)
		j.Byte('}')
	}
	j.Byte(']')
	j.Byte('}')
	writeJSON(w, http.StatusOK, j.Bytes())
}

func (s *Server) handleRoutes(w http.ResponseWriter, r *http.Request, days int) {
	ctx, cancel := context.WithTimeout(r.Context(), queryTimeout)
	defer cancel()
	db, err := s.openDB(s.cfg.DB)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	defer db.Close()
	host, _ := queryFirstNonBlank(r.URL.RawQuery, "host")
	rows, err := store.QueryRoutes(ctx, db, days, host)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable")
		return
	}
	j := jsonx.New()
	j.Byte('{')
	j.Key("ok")
	j.Bool(true)
	j.Byte(',')
	j.Key("days")
	j.Int64(int64(days))
	j.Byte(',')
	j.Key("routes")
	j.Byte('[')
	for i, row := range rows {
		if i > 0 {
			j.Byte(',')
		}
		j.Byte('{')
		j.Key("host")
		writeNullString(j, row.Host)
		j.Byte(',')
		j.Key("route")
		writeNullString(j, row.Route)
		j.Byte(',')
		j.Key("requests")
		writeNullInt(j, row.Requests)
		j.Byte(',')
		j.Key("unique_visitors")
		writeNullInt(j, row.UniqueVisitors)
		j.Byte(',')
		j.Key("bytes")
		writeNullInt(j, row.Bytes)
		j.Byte(',')
		j.Key("public_requests")
		writeNullInt(j, row.PublicRequests)
		j.Byte(',')
		j.Key("internal_requests")
		writeNullInt(j, row.InternalRequests)
		j.Byte(',')
		j.Key("public_errors")
		writeNullInt(j, row.PublicErrors)
		j.Byte(',')
		j.Key("internal_errors")
		writeNullInt(j, row.InternalErrors)
		j.Byte(',')
		j.Key("public_unique_visitors")
		writeNullInt(j, row.PublicUniqueVisitors)
		j.Byte(',')
		j.Key("last_seen")
		writeNullString(j, row.LastSeen)
		j.Byte('}')
	}
	j.Byte(']')
	j.Byte('}')
	writeJSON(w, http.StatusOK, j.Bytes())
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, code string) {
	j := jsonx.New()
	j.Raw(`{"ok":false,"error":`)
	j.String(code)
	j.Byte('}')
	writeJSON(w, status, j.Bytes())
}

func writeNullInt(j *jsonx.Writer, v sql.NullInt64) {
	if v.Valid {
		j.Int64(v.Int64)
	} else {
		j.Null()
	}
}

func writeNullString(j *jsonx.Writer, v sql.NullString) {
	if v.Valid {
		j.String(v.String)
	} else {
		j.Null()
	}
}

func writeUnsupportedMethod(w http.ResponseWriter, r *http.Request) {
	msg := "Unsupported method ('" + escapeHTMLText(r.Method) + "')"
	body := fmt.Sprintf(`<!DOCTYPE HTML>
<html lang="en">
    <head>
        <meta charset="utf-8">
        <title>Error response</title>
    </head>
    <body>
        <h1>Error response</h1>
        <p>Error code: 501</p>
        <p>Message: %s.</p>
        <p>Error code explanation: 501 - Server does not support this operation.</p>
    </body>
</html>
`, msg)
	h := w.Header()
	h.Set("Content-Type", "text/html;charset=utf-8")
	h.Set("Connection", "close")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusNotImplemented)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

func escapeHTMLText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func remoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

// rawPath uses the unmodified request target, like Python's
// urlparse(self.path).path: percent-encoding is not decoded for routing.
func rawPath(r *http.Request) string {
	raw := r.RequestURI
	if raw == "" {
		return r.URL.Path
	}
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil {
			return u.EscapedPath()
		}
	}
	return raw
}

func authorized(header, token string) bool {
	expected := []byte("Bearer " + token)
	got := []byte(header)
	if len(got) != len(expected) {
		return false
	}
	var diff byte
	for i := range got {
		diff |= got[i] ^ expected[i]
	}
	return diff == 0
}

// queryFirstNonBlank reproduces urllib.parse.parse_qs(keep_blank_values=False):
// split on '&', '+' as space, percent-decode; pairs with an empty value are
// dropped, and the first remaining value wins.
func queryFirstNonBlank(rawQuery, key string) (string, bool) {
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		ku, err := url.QueryUnescape(k)
		if err != nil {
			ku = k
		}
		if ku != key {
			continue
		}
		vu, err := url.QueryUnescape(v)
		if err != nil {
			vu = v
		}
		if vu == "" {
			continue
		}
		return vu, true
	}
	return "", false
}

func parseDaysQuery(rawQuery string) (int, error) {
	raw, ok := queryFirstNonBlank(rawQuery, "days")
	if !ok {
		raw = "7"
	}
	return config.ParseDays(raw)
}

// pyIntLiteral mirrors Python int(str) for collector_meta.last_parsed without
// clamping, returning the canonical decimal literal for JSON.
func pyIntLiteral(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	cleaned := strings.ReplaceAll(s, "_", "")
	if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return "", false
	}
	n, ok := new(big.Int).SetString(cleaned, 10)
	if !ok {
		return "", false
	}
	return n.String(), true
}
