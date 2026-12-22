package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const feedPath = "/cloudiff/portal/internal/remote-ssh/active-users"

// allowedKeys is the exact projection kept from each portal lease row, in a
// deterministic order (the Python reference builds the dict from a set, so its
// key order is process-random; consumers parse JSON and ignore order).
var allowedKeys = []string{
	"gateway_user",
	"lease_id",
	"project_slug",
	"ssh_public_key",
	"ssh_fingerprint",
	"targets_json",
	"expires_at",
}

// Feed is the cache document written to leases.json.
type Feed struct {
	FetchedAt int64
	Leases    []map[string]any
}

// pyTruthy mirrors Python's bool(value) for JSON-decoded values.
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		if i, err := strconv.ParseInt(string(t), 10, 64); err == nil {
			return i != 0
		}
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil {
			return true
		}
		if math.IsNaN(f) {
			return true
		}
		return f != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	default:
		return true
	}
}

// decodeJSON decodes exactly one JSON value, rejecting trailing data, the way
// json.load() does in Python.
func decodeJSON(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, &FeedError{Class: "JSONDecodeError", Detail: err.Error()}
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, &FeedError{Class: "JSONDecodeError", Detail: "extra data"}
		}
		return nil, &FeedError{Class: "JSONDecodeError", Detail: err.Error()}
	}
	return v, nil
}

// buildFeed validates the portal payload and projects the lease rows.
//
// Python reference rules:
//   - payload must be a dict
//   - d.get('ok') must be truthy
//   - d.get('secrets_exposed') must be literally False
//   - d.get('leases') or [] must be a list of dicts; non-list truthy values
//     raise AttributeError on raw.get
//   - rows without a truthy gateway_user, ssh_public_key or targets_json are
//     dropped; all seven allowed keys are emitted, missing ones as null
func buildFeed(v any) (*Feed, error) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, &FeedError{Class: "RuntimeError", Detail: "invalid_portal_feed"}
	}
	if !pyTruthy(obj["ok"]) {
		return nil, &FeedError{Class: "RuntimeError", Detail: "invalid_portal_feed"}
	}
	se, present := obj["secrets_exposed"]
	if b, isBool := se.(bool); !present || !isBool || b {
		return nil, &FeedError{Class: "RuntimeError", Detail: "invalid_portal_feed"}
	}

	var items []any
	rawLeases := obj["leases"]
	if pyTruthy(rawLeases) {
		arr, isArr := rawLeases.([]any)
		if !isArr {
			return nil, &FeedError{Class: "AttributeError", Detail: "leases is not a list"}
		}
		items = arr
	}

	rows := make([]map[string]any, 0, len(items))
	for _, it := range items {
		raw, isObj := it.(map[string]any)
		if !isObj {
			return nil, &FeedError{Class: "AttributeError", Detail: "lease row is not an object"}
		}
		if !pyTruthy(raw["gateway_user"]) || !pyTruthy(raw["ssh_public_key"]) || !pyTruthy(raw["targets_json"]) {
			continue
		}
		row := make(map[string]any, len(allowedKeys))
		for _, k := range allowedKeys {
			if val, ok := raw[k]; ok {
				row[k] = val
			} else {
				row[k] = nil
			}
		}
		rows = append(rows, row)
	}
	return &Feed{Leases: rows}, nil
}

// Fetch performs one portal request and returns the validated feed (without
// fetched_at, which the caller stamps after the fetch like the Python code).
func Fetch(client *http.Client, baseURL, token string) (*Feed, error) {
	endpoint := strings.TrimRight(baseURL, "/") + feedPath
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, &FeedError{Class: "ValueError", Detail: "invalid portal url"}
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &FeedError{Class: "ValueError", Detail: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cloudif-remote-gateway-sync-go/"+version)

	resp, err := client.Do(req)
	if err != nil {
		class := transportClass(err)
		if strings.Contains(err.Error(), "stopped after") {
			// Python's HTTPRedirectHandler raises HTTPError when the hop limit
			// is exhausted.
			class = "HTTPError"
		}
		return nil, &FeedError{Class: class, Detail: err.Error()}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &FeedError{Class: transportClass(err), Detail: err.Error()}
	}
	if resp.StatusCode >= 400 {
		return nil, &FeedError{Class: "HTTPError", Detail: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	v, err := decodeJSON(body)
	if err != nil {
		return nil, err
	}
	return buildFeed(v)
}

func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout}
}
