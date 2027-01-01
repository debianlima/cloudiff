// Package agent implements the forja-agent use cases: project provisioning,
// webhooks, releases, proposals (pull requests), change sets, identity
// lookups and membership reconciliation.
//
// The package is transport agnostic. Handlers translate HTTP into these calls
// and the calls translate Forgejo/Komodo/Authentik answers into the exact JSON
// documents the legacy Python agent produced.
package agent

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
)

// str mirrors Python's str(value or "") for the JSON values a caller can send.
func str(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		return trimFloat(v)
	case map[string]any, []any:
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func trimFloat(v float64) string {
	// %v already renders whole floats without a decimal point ("3"), which is
	// what Python's str(int) produces for the JSON integers callers send.
	return fmt.Sprintf("%v", v)
}

// mapOf returns a nested object or an empty map.
func mapOf(value any) map[string]any {
	if m, ok := value.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

// sliceOf returns a JSON array or nil.
func sliceOf(value any) []any {
	if s, ok := value.([]any); ok {
		return s
	}
	return nil
}

// getString reads a string field from a document.
func getString(doc map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := doc[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// hasBool is the legacy bool_value(): 1/true/yes/sim/on.
func hasBool(value any, def bool) bool {
	if value == nil {
		return def
	}
	switch v := value.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "sim", "on":
			return true
		default:
			return false
		}
	default:
		return def
	}
}

// randomToken reproduces secrets.token_urlsafe(32): 32 random bytes,
// base64url without padding.
func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// splitRepo separates "owner/repo" when the stored repo carries a slash.
func splitRepo(repo, owner string) (string, string) {
	if strings.Contains(repo, "/") {
		parts := strings.SplitN(repo, "/", 2)
		if owner == "" {
			owner = parts[0]
		}
		return owner, parts[1]
	}
	return owner, repo
}
