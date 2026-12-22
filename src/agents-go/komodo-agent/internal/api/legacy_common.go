package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

// Shared helpers for the Komodo routes that used to live only in the Python
// sidecar (`cloudif-komodo-agent.py`). Contract shapes and error codes follow
// the effective legacy handlers; host effects go through `hostcmd` with fixed
// argv and bounded timeouts.

var (
	reDeploymentID = regexp.MustCompile(`^dep_[a-f0-9]{24}$`)
	reStageDNumber = regexp.MustCompile(`^d[1-9][0-9]*$`)
	reWGeneration  = regexp.MustCompile(`^W([1-9][0-9]*)$`)
	rePGeneration  = regexp.MustCompile(`^P([1-9][0-9]*)$`)
)

// pyIntStrict reproduces Python int(value) for JSON-decoded scalars. It returns
// false where Python would raise TypeError/ValueError.
func pyIntStrict(v any) (int, bool) {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return int(n), true
		}
		if f, err := t.Float64(); err == nil {
			return int(f), true
		}
		return 0, false
	case float64:
		return int(t), true
	case int:
		return t, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// pyIntOrZero ports the legacy `try: int(payload.get(key) or 0) except: 0`.
func pyIntOrZero(v any) int {
	if !pyTruthy(v) {
		return 0
	}
	n, ok := pyIntStrict(v)
	if !ok {
		return 0
	}
	return n
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func clipRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// dockerInspectFormat runs `docker inspect <name> --format <format>`.
func (s *Server) dockerInspectFormat(ctx context.Context, name, format string, timeout time.Duration) (string, bool) {
	if strings.TrimSpace(name) == "" {
		return "", false
	}
	res := s.hostRun(ctx, "docker", []string{"inspect", name, "--format", format}, "", timeout)
	if !res.OK() {
		return "", false
	}
	return strings.TrimSpace(res.Stdout), true
}

// dockerInspectJSON runs `docker inspect <name>` and decodes the first object.
func (s *Server) dockerInspectJSON(ctx context.Context, name string, timeout time.Duration) (map[string]any, bool) {
	if strings.TrimSpace(name) == "" {
		return nil, false
	}
	res := s.hostRun(ctx, "docker", []string{"inspect", name}, "", timeout)
	if !res.OK() {
		return nil, false
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &rows); err != nil || len(rows) == 0 {
		return nil, false
	}
	return rows[0], true
}

// waitHealth ports _cloudif_wait_health: poll `docker inspect --format` until
// `running|healthy` or a terminal state. The sleep is shortened to the
// remaining deadline so a timeout=1 probe cannot stall longer than asked.
func (s *Server) waitHealth(ctx context.Context, container string, timeoutSeconds int) map[string]any {
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		if out, ok := s.dockerInspectFormat(ctx, container, "{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}", 15*time.Second); ok {
			last = out
		} else {
			last = ""
		}
		if last == "running|healthy" {
			return map[string]any{"ok": true, "state": last}
		}
		if strings.HasPrefix(last, "exited|") || strings.HasPrefix(last, "dead|") {
			break
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		if rem > 2*time.Second {
			rem = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return map[string]any{"ok": false, "state": last}
		case <-time.After(rem):
		}
	}
	return map[string]any{"ok": false, "state": last}
}

// previewCurrentBranch ports _cloudif_preview_current_branch.
func (s *Server) previewCurrentBranch(ctx context.Context, workspace string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return ""
	}
	res := s.hostRun(ctx, "git", []string{"-C", workspace, "rev-parse", "--abbrev-ref", "HEAD"}, "", 8*time.Second)
	name := strings.TrimSpace(res.Stdout)
	if !res.OK() || name == "" || name == "HEAD" {
		return ""
	}
	return name
}

// legacyItemID mirrors item_id(): prefers `id`, then `_id`, collapsing Mongo
// `{$oid}` objects to the hex id string.
func legacyItemID(m map[string]any) string {
	if m == nil {
		return ""
	}
	for _, key := range []string{"id", "_id"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		switch t := raw.(type) {
		case string:
			if t != "" {
				return t
			}
		case map[string]any:
			if v := strVal(t["$oid"]); v != "" {
				return v
			}
		}
	}
	return ""
}

// normalizeResourceIDAny ports normalize_resource_id for decoded JSON values
// (a plain string or a Mongo {$oid}/oid/id object).
func normalizeResourceIDAny(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return normalizeResourceID(t)
	case map[string]any:
		for _, key := range []string{"$oid", "oid", "id"} {
			if s := strings.TrimSpace(strVal(t[key])); s != "" {
				return s
			}
		}
		return ""
	default:
		return normalizeResourceID(strVal(v))
	}
}

// resourceIDOf mirrors the legacy `normalize_resource_id(item.get("_id") or
// item.get("id"))`: a truthy _id wins, otherwise id.
func resourceIDOf(m map[string]any) string {
	if m == nil {
		return ""
	}
	if raw, ok := m["_id"]; ok && pyTruthy(raw) {
		if id := normalizeResourceIDAny(raw); id != "" {
			return id
		}
	}
	if raw, ok := m["id"]; ok && pyTruthy(raw) {
		return normalizeResourceIDAny(raw)
	}
	return ""
}

// komodoResultOperationID extracts the operation id from a Komodo response.
// The real API returns the document directly; accepting a legacy
// {ok,data:{_id}} wrapper keeps the helper tolerant of older fixtures.
func komodoResultOperationID(res any) string {
	raw, err := json.Marshal(res)
	if err != nil {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if id := oidFromMap(m); id != "" {
		return id
	}
	if inner, ok := m["data"].(map[string]any); ok {
		if id := oidFromMap(inner); id != "" {
			return id
		}
		if deeper, ok := inner["data"].(map[string]any); ok {
			return oidFromMap(deeper)
		}
	}
	return ""
}

// komodoResponseText renders a Komodo result for the legacy substring checks
// ("Did not find any Stack matching").
func komodoResponseText(res any) string {
	raw, err := json.Marshal(res)
	if err != nil {
		return ""
	}
	return string(raw)
}

// stateUnavailable writes the typed 503 used when the configured state backend
// cannot serve a runtime-state table (for example the JSONL audit sink).
func (s *Server) stateUnavailable(w http.ResponseWriter, err error, detail string) {
	extra := map[string]any{"mode": s.storeMode()}
	if err != nil {
		extra["class"] = state.Classify(err)
		extra["detail"] = redactError(err)
	} else if detail != "" {
		extra["detail"] = detail
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", extra))
}

func stateErrorResult(s *Server, err error) map[string]any {
	return map[string]any{
		"ok":     false,
		"error":  "state_unavailable",
		"mode":   s.storeMode(),
		"class":  state.Classify(err),
		"detail": redactError(err),
	}
}

// countListField ports the legacy `len(data or []) if isinstance(data, list)
// else None` shape used in the ensure `checks` block.
func countListField(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	if arr, ok := v.([]any); ok {
		return len(arr)
	}
	return nil
}

// marshalIndentNoEscape matches Python json.dumps(..., ensure_ascii=False,
// indent=2) closely enough for the PROJECT_STATE snapshot.
func marshalIndentNoEscape(v any) ([]byte, error) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(buf.String(), "\n")), nil
}
