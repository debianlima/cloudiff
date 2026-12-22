// Package golden verifies captured HTTP responses from the production-public
// executor against the frozen contract in CONTRACT.md.
package golden

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Mode selects which implementation produced a capture directory.
const (
	ModePython = "python"
	ModeGo     = "go"
)

// Names are the capture names produced by scripts/golden-capture.sh and
// documented in BLOCKED-HOST.md section 2.
var Names = []string{
	"health",
	"healthz",
	"readyz",
	"metrics",
	"status",
	"status_noauth",
	"status_query",
	"unknown",
	"method",
	"bad_json",
	"extra_key",
	"bad_slug",
	"bad_exec",
	"bad_image",
	"rollback_none",
}

// Capture is one recorded HTTP exchange. The capture script stores the status
// code, response headers and response body in separate files.
type Capture struct {
	Name   string
	Code   int
	Body   []byte
	Header map[string]string
}

// Check is one assertion over a capture.
type Check struct {
	Name   string
	Passed bool
	Detail string
}

// Report is the result of verifying one capture directory.
type Report struct {
	Dir    string
	Mode   string
	Checks []Check
}

// Passed reports whether every check passed.
func (r *Report) Passed() bool {
	for _, c := range r.Checks {
		if !c.Passed {
			return false
		}
	}
	return true
}

// Failures returns the failed checks.
func (r *Report) Failures() []Check {
	var out []Check
	for _, c := range r.Checks {
		if !c.Passed {
			out = append(out, c)
		}
	}
	return out
}

// Load reads a capture directory written by scripts/golden-capture.sh.
func Load(dir, name string) (*Capture, error) {
	codeRaw, err := os.ReadFile(filepath.Join(dir, name+".code"))
	if err != nil {
		return nil, fmt.Errorf("read %s.code: %w", name, err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(codeRaw)))
	if err != nil {
		return nil, fmt.Errorf("parse %s.code %q: %w", name, strings.TrimSpace(string(codeRaw)), err)
	}
	body, err := os.ReadFile(filepath.Join(dir, name+".body"))
	if err != nil {
		return nil, fmt.Errorf("read %s.body: %w", name, err)
	}
	hdrRaw, err := os.ReadFile(filepath.Join(dir, name+".hdr"))
	if err != nil {
		return nil, fmt.Errorf("read %s.hdr: %w", name, err)
	}
	return &Capture{
		Name:   name,
		Code:   code,
		Body:   body,
		Header: parseHeaders(string(hdrRaw)),
	}, nil
}

func parseHeaders(raw string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:idx]))
		val := strings.TrimSpace(line[idx+1:])
		if key == "" {
			continue
		}
		if prev, ok := out[key]; ok {
			out[key] = prev + ", " + val
		} else {
			out[key] = val
		}
	}
	return out
}

// VerifyDir reads every expected capture and verifies it in the selected mode.
// Extra files in the directory are ignored so captures can include notes.
func VerifyDir(dir, mode string) (*Report, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = ModePython
	}
	if mode != ModePython && mode != ModeGo {
		return nil, fmt.Errorf("unknown mode %q (use %s or %s)", mode, ModePython, ModeGo)
	}
	rep := &Report{Dir: dir, Mode: mode}
	for _, name := range Names {
		cap, err := Load(dir, name)
		if err != nil {
			rep.Checks = append(rep.Checks, Check{Name: name + ".file", Passed: false, Detail: err.Error()})
			continue
		}
		rep.Checks = append(rep.Checks, VerifyCapture(cap, mode)...)
	}
	return rep, nil
}

// VerifyCapture runs every contract assertion for one named capture.
func VerifyCapture(c *Capture, mode string) []Check {
	var checks []Check
	add := func(name string, ok bool, detail string) {
		checks = append(checks, Check{Name: c.Name + "." + name, Passed: ok, Detail: detail})
	}
	expectCode := func(want int) {
		add("status", c.Code == want, fmt.Sprintf("got %d want %d", c.Code, want))
	}
	expectJSONClaim := func(wantOK bool, code string) {
		var obj map[string]any
		if err := json.Unmarshal(c.Body, &obj); err != nil {
			add("body", false, "not a JSON object: "+err.Error())
			return
		}
		ok, hasOK := obj["ok"].(bool)
		errVal, hasErr := obj["error"].(string)
		if hasErr || code != "" {
			add("error", ok == wantOK && hasOK && (!hasErr || errVal == code),
				fmt.Sprintf("got ok=%v error=%q want ok=%v error=%q", ok, errVal, wantOK, code))
			return
		}
		add("body", ok == wantOK && hasOK, fmt.Sprintf("got ok=%v want %v", ok, wantOK))
	}

	switch c.Name {
	case "health":
		expectCode(200)
		add("body", bytes.Equal(bytes.TrimSpace(c.Body), []byte(`{"ok":true,"service":"production-public-executor"}`)),
			"body="+quote(c.Body))
		checkJSONHeaders(c, mode, add)

	case "healthz", "readyz", "metrics":
		if mode == ModePython {
			add("status", c.Code == 401 || c.Code == 404 || c.Code == 501, fmt.Sprintf("got %d want 401 (auth before routing), 404 or 501 (Python has no additive endpoint)", c.Code))
		} else {
			expectCode(200)
			switch c.Name {
			case "healthz":
				add("body", bytes.Equal(bytes.TrimSpace(c.Body), []byte(`{"ok":true,"service":"production-public-executor"}`)), "body="+quote(c.Body))
			case "readyz":
				var obj map[string]any
				if err := json.Unmarshal(c.Body, &obj); err != nil {
					add("body", false, "not JSON: "+err.Error())
				} else {
					add("body", obj["ok"] == true && obj["ready"] == true && obj["service"] == "production-public-executor",
						"body="+quote(c.Body))
				}
			case "metrics":
				txt := string(c.Body)
				add("body", strings.Contains(txt, "cloudiff_production_public_requests_total") &&
					strings.Contains(txt, "cloudiff_production_public_build_info"),
					"missing expected metric families")
			}
		}
		if mode == ModeGo && (c.Name == "healthz" || c.Name == "readyz") {
			checkJSONHeaders(c, mode, add)
		}

	case "status":
		expectCode(200)
		checkJSONHeaders(c, mode, add)
		verifyStatusBody(c, add)

	case "status_noauth":
		expectCode(401)
		expectJSONClaim(false, "unauthorized")
		checkJSONHeaders(c, mode, add)

	case "status_query", "unknown":
		expectCode(404)
		if mode == ModeGo {
			checkJSONHeaders(c, mode, add)
			expectJSONClaim(false, "not_found")
		} else if c.Name == "status_query" {
			// BLOCKED-HOST only pins the status code for Python; keep the
			// body assertion loose (JSON if present must be an error object).
			if len(bytes.TrimSpace(c.Body)) > 0 && strings.HasPrefix(strings.TrimSpace(string(c.Body)), "{") {
				var obj map[string]any
				if err := json.Unmarshal(c.Body, &obj); err == nil {
					if ok, has := obj["ok"].(bool); has {
						add("body.ok", ok == false, fmt.Sprintf("got ok=%v want false", ok))
					}
				}
			}
		}

	case "method":
		if mode == ModePython {
			add("status", c.Code == 501, fmt.Sprintf("got %d want 501 (Python BaseHTTPRequestHandler)", c.Code))
		} else {
			expectCode(405)
			checkJSONHeaders(c, mode, add)
			expectJSONClaim(false, "method_not_allowed")
		}

	case "bad_json":
		expectCode(400)
		if mode == ModePython {
			add("body", !bytes.Contains(c.Body, []byte(`"invalid_json"`)) && len(bytes.TrimSpace(c.Body)) > 0,
				"Python returns its decoder message, not invalid_json; body="+quote(c.Body))
		} else {
			checkJSONHeaders(c, mode, add)
			expectJSONClaim(false, "invalid_json")
		}

	case "extra_key", "bad_slug":
		expectCode(400)
		checkJSONHeaders(c, mode, add)
		expectJSONClaim(false, "invalid_request")

	case "bad_exec":
		expectCode(400)
		checkJSONHeaders(c, mode, add)
		expectJSONClaim(false, "invalid_execution_id")

	case "bad_image":
		expectCode(400)
		checkJSONHeaders(c, mode, add)
		expectJSONClaim(false, "invalid_image_id")

	case "rollback_none":
		expectCode(400)
		checkJSONHeaders(c, mode, add)
		expectJSONClaim(false, "previous_missing")

	default:
		add("known", false, "no verification rule for this capture name")
	}
	return checks
}

func checkJSONHeaders(c *Capture, mode string, add func(string, bool, string)) {
	ct := c.Header["content-type"]
	add("content-type", strings.HasPrefix(strings.ToLower(ct), "application/json"),
		fmt.Sprintf("got %q want application/json", ct))
	cc := strings.ToLower(c.Header["cache-control"])
	add("cache-control", strings.Contains(cc, "no-store"),
		fmt.Sprintf("got %q want no-store", c.Header["cache-control"]))
	if cl, ok := c.Header["content-length"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(cl))
		add("content-length", err == nil && n == len(c.Body), fmt.Sprintf("header=%q body_bytes=%d", cl, len(c.Body)))
	}
	if mode == ModeGo {
		add("x-request-id", strings.TrimSpace(c.Header["x-request-id"]) != "", "missing X-Request-Id header")
	}
}

func verifyStatusBody(c *Capture, add func(string, bool, string)) {
	dec := json.NewDecoder(bytes.NewReader(c.Body))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		add("body", false, "not a JSON object: "+err.Error())
		return
	}
	wantTop := []string{"ok", "project_slug", "current", "history", "public_url", "public_traffic", "secrets_exposed"}
	add("keys", sameKeySet(obj, wantTop), fmt.Sprintf("keys=%v want %v", sortedKeys(obj), wantTop))
	if ok, has := obj["ok"].(bool); !has || !ok {
		add("ok", false, fmt.Sprintf("got ok=%v want true", obj["ok"]))
	}
	if slug, has := obj["project_slug"].(string); !has || slug == "" {
		add("project_slug", false, "missing or empty project_slug")
	}
	if se, has := obj["secrets_exposed"].(bool); !has || se {
		add("secrets_exposed", false, fmt.Sprintf("got %v want false", obj["secrets_exposed"]))
	}
	if hist, ok := obj["history"].([]any); ok {
		if len(hist) > 20 {
			add("history.limit", false, fmt.Sprintf("history has %d entries, max 20", len(hist)))
		}
		for i, raw := range hist {
			entry, ok := raw.(map[string]any)
			if !ok {
				add(fmt.Sprintf("history[%d]", i), false, "entry is not an object")
				continue
			}
			want := []string{"id", "execution_id", "image_id", "container_name", "status", "created_at", "previous_release_id", "body_sha256"}
			if !sameKeySet(entry, want) {
				add(fmt.Sprintf("history[%d].keys", i), false, fmt.Sprintf("keys=%v want %v", sortedKeys(entry), want))
			}
			if _, has := entry["result_json"]; has {
				add(fmt.Sprintf("history[%d].result_json", i), false, "history entries must not include result_json")
			}
		}
	} else {
		add("history", false, "history is not an array")
	}
	switch cur := obj["current"].(type) {
	case nil:
		if pt, _ := obj["public_traffic"].(bool); pt {
			add("public_traffic", false, "current is null but public_traffic is true")
		}
	case map[string]any:
		want := []string{"id", "execution_id", "image_id", "container_name", "status", "created_at", "previous_release_id", "body_sha256", "result_json"}
		add("current.keys", sameKeySet(cur, want), fmt.Sprintf("keys=%v want %v", sortedKeys(cur), want))
	default:
		add("current", false, "current is neither null nor an object")
	}
}

func sameKeySet(obj map[string]any, want []string) bool {
	if len(obj) != len(want) {
		return false
	}
	for _, k := range want {
		if _, ok := obj[k]; !ok {
			return false
		}
	}
	return true
}

func sortedKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	// Insertion sort keeps the package dependency-free and deterministic for
	// the small maps involved.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func quote(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return strconv.Quote(s)
}
