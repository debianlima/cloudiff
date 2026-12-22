// Package config loads the mcp-shell JSON configuration file and mimics the
// Python service's dict.get / truthiness lookups.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

// Config is the decoded JSON object. It is immutable after Load.
type Config map[string]any

// Load reads and decodes the JSON configuration file.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("config JSON invalido: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return Config(m), nil
}

// Get mirrors dict.get(key) presence: the second result is false when the key
// is absent (present null yields nil, true).
func (c Config) Get(key string) (any, bool) {
	v, ok := c[key]
	return v, ok
}

// Lookup mirrors oauth_provider's cfg(key): missing key -> nil.
func (c Config) Lookup(key string) any {
	return c[key]
}

// StrGet mirrors CONFIG.get(key, default) for string values. A present null
// becomes "", a present non-string is rendered with Python str().
func (c Config) StrGet(key, def string) string {
	v, ok := c[key]
	if !ok {
		return def
	}
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return pyutil.String(v)
}

// StrOr mirrors (cfg(key) or default) as a string.
func (c Config) StrOr(key, def string) string {
	v := pyutil.Truthy(c[key])
	if !v {
		return def
	}
	if s, ok := c[key].(string); ok {
		return s
	}
	return pyutil.String(c[key])
}

// IntGet mirrors int(CONFIG.get(key, default)); invalid values fall back to
// default instead of raising (documented parity gap).
func (c Config) IntGet(key string, def int) int {
	v, ok := c[key]
	if !ok || v == nil {
		return def
	}
	if i, ok := pyutil.Int(v); ok {
		return int(i)
	}
	return def
}

// Bool mirrors Python truthiness of CONFIG.get(key).
func (c Config) Bool(key string) bool {
	return pyutil.Truthy(c[key])
}

// List mirrors (CONFIG.get(key) or []) as a generic slice. A truthy scalar is
// returned as a one-element list, which is the only sane reading of a list
// config key; Python would have iterated strings character by character.
func (c Config) List(key string) []any {
	v := c[key]
	if !pyutil.Truthy(v) {
		return nil
	}
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	default:
		return []any{v}
	}
}

// StrList mirrors [str(x) for x in (CONFIG.get(key) or [])].
func (c Config) StrList(key string) []string {
	items := c.List(key)
	if items == nil {
		return nil
	}
	out := make([]string, len(items))
	for i, v := range items {
		out[i] = pyutil.String(v)
	}
	return out
}

// StrListOr mirrors (CONFIG.get(key) or defaults) where defaults is a list.
func (c Config) StrListOr(key string, defaults []string) []string {
	v := c[key]
	if !pyutil.Truthy(v) {
		out := make([]string, len(defaults))
		copy(out, defaults)
		return out
	}
	return c.StrList(key)
}

// Missing returns the keys from required that are absent from the config.
func (c Config) Missing(required ...string) []string {
	var missing []string
	for _, k := range required {
		if _, ok := c[k]; !ok {
			missing = append(missing, k)
		}
	}
	return missing
}
