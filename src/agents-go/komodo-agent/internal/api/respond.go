package api

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"cloudiff.local/agents/komodo-agent/internal/obs"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// responseRecorder captures status and size without changing the body.
type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (r *responseRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.status = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *responseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// writeJSON renders the legacy envelope: pretty-printed JSON, UTF-8,
// Cache-Control: no-store. HTML escaping is disabled to match Python's
// json.dumps.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		fallback, _ := json.Marshal(map[string]any{"ok": false, "error": "encode_response_failed"})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(fallback)
		return
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// readJSONObject decodes a bounded JSON object. An empty body yields an empty
// map to match the legacy parse_json behaviour.
func readJSONObject(w http.ResponseWriter, r *http.Request, max int64) (map[string]any, error) {
	if r.Body == nil {
		return map[string]any{}, nil
	}
	body := http.MaxBytesReader(w, r.Body, max)
	raw, err := io.ReadAll(body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, errBodyTooLarge
		}
		return nil, errInvalidJSON
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, errInvalidJSON
	}
	if err := requireEOF(dec); err != nil {
		return nil, errInvalidJSON
	}
	if out == nil {
		return nil, errInvalidJSON
	}
	return out, nil
}

func requireEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}

var (
	errInvalidJSON    = errors.New("invalid_json")
	errBodyTooLarge   = errors.New("request_too_large")
	errInvalidRequest = errors.New("invalid_request")
)

// errorEnvelope is the legacy string-error shape plus optional context.
// It is built as a map at call sites so optional fields can be omitted.
func errorEnvelope(code string, extra map[string]any) map[string]any {
	out := map[string]any{"ok": false, "error": code}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// requestID returns a bounded, caller-supplied id or a fresh random one.
func requestID(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Request-Id")); requestIDPattern.MatchString(v) {
		return v
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req-unknown"
	}
	return hex.EncodeToString(b[:])
}

// strVal stringifies a decoded JSON value without panicking on odd types.
func strVal(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return fmt.Sprintf("%v", t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// redactError returns a short, secret-free error string for clients.
func redactError(err error) string {
	if err == nil {
		return ""
	}
	msg := obs.Redact(err.Error())
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}
