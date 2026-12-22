// Package replay implements the contract replay used before a cutover.
//
// A transcript is a JSONL file with one request per line. Recording a
// transcript against the Python agent captures the observable wire contract
// (status + top-level keys + their JSON types) without bodies, which keeps
// tokens and project content out of the fixture. Replaying it against the Go
// agent fails on any status, missing key or type change.
//
// The replay only uses read-only routes: recording is expected to run against
// the live Python agent, so a transcript entry that mutates state would make
// the recording itself a production change.
package replay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// Case is one transcript entry.
type Case struct {
	Name       string            `json:"name"`
	Method     string            `json:"method"`
	Path       string            `json:"path"`
	Auth       bool              `json:"auth"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	WantStatus []int             `json:"want_status,omitempty"`
	WantKeys   []string          `json:"want_keys,omitempty"`
	WantTypes  map[string]string `json:"want_types,omitempty"`
	ForbidKeys []string          `json:"forbid_keys,omitempty"`
}

// Load reads a JSONL transcript. Blank lines and # comments are skipped so the
// file can be annotated.
func Load(path string) ([]Case, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	cases := []Case{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		item := Case{}
		if err := json.Unmarshal([]byte(text), &item); err != nil {
			return nil, fmt.Errorf("replay: line %d: %w", line, err)
		}
		if item.Method == "" || item.Path == "" {
			return nil, fmt.Errorf("replay: line %d: method and path are required", line)
		}
		if item.Name == "" {
			item.Name = item.Method + " " + item.Path
		}
		cases = append(cases, item)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return cases, nil
}

// Save writes a transcript as JSONL.
func Save(path string, cases []Case) error {
	var buffer bytes.Buffer
	for _, item := range cases {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		buffer.Write(raw)
		buffer.WriteByte('\n')
	}
	return os.WriteFile(path, buffer.Bytes(), 0o644)
}

// Runner executes cases against a base URL.
type Runner struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// Do performs the request and decodes a JSON object body when present.
func (r Runner) Do(ctx context.Context, item Case) (int, map[string]any, error) {
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	var body io.Reader
	if item.Body != "" {
		body = strings.NewReader(item.Body)
	}
	req, err := http.NewRequestWithContext(ctx, item.Method, strings.TrimRight(r.BaseURL, "/")+item.Path, body)
	if err != nil {
		return 0, nil, err
	}
	if item.Auth && r.Token != "" {
		req.Header.Set("X-CloudIF-Token", r.Token)
	}
	for key, value := range item.Headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	decoded := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return resp.StatusCode, nil, fmt.Errorf("replay: non-JSON body (%d bytes): %w", len(raw), err)
		}
	}
	return resp.StatusCode, decoded, nil
}

// Check compares an observed response with a case.
func Check(item Case, status int, body map[string]any) error {
	if len(item.WantStatus) > 0 {
		found := false
		for _, want := range item.WantStatus {
			if status == want {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("status %d; want %v", status, item.WantStatus)
		}
	}
	for _, key := range item.WantKeys {
		if _, ok := body[key]; !ok {
			return fmt.Errorf("missing key %q (got %s)", key, strings.Join(sortedKeys(body), ","))
		}
	}
	for key, want := range item.WantTypes {
		value, ok := body[key]
		if !ok {
			return fmt.Errorf("missing key %q for type %s", key, want)
		}
		if got := TypeName(value); got != want {
			return fmt.Errorf("key %q type %s; want %s", key, got, want)
		}
	}
	for _, key := range item.ForbidKeys {
		if _, ok := body[key]; ok {
			return fmt.Errorf("forbidden key %q present", key)
		}
	}
	return nil
}

// Record fills the expectations of a case from an observed response.
func Record(item Case, status int, body map[string]any) Case {
	item.WantStatus = []int{status}
	item.WantKeys = sortedKeys(body)
	item.WantTypes = map[string]string{}
	for key, value := range body {
		item.WantTypes[key] = TypeName(value)
	}
	return item
}

// TypeName is the JSON type of a decoded value.
func TypeName(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64, int, int64, json.Number:
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return "unknown"
	}
}

func sortedKeys(body map[string]any) []string {
	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
