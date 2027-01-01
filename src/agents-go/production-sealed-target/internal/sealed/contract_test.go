package sealed

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyOracleSHA256 is the sha256 of the production Python service that this
// module replaces, copied verbatim to testdata/legacy. If the oracle changes,
// the contract changed: update this hash, CONTRACT.md and the tests together.
const legacyOracleSHA256 = "eaa9faec4b3e4f674669f769048e90fde6fe72018da9e8f0a927b51ee90d1c4a"

func TestLegacyOracleIsFrozen(t *testing.T) {
	path := filepath.Join("..", "..", "testdata", "legacy", "cloudif-production-sealed-target.py")
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read legacy oracle: %v", err)
	}

	sum := sha256.Sum256(src)
	if got := hex.EncodeToString(sum[:]); got != legacyOracleSHA256 {
		t.Fatalf("legacy oracle hash = %s, want %s", got, legacyOracleSHA256)
	}

	lines := strings.Split(strings.TrimRight(string(src), "\n"), "\n")
	if len(lines) != 19 {
		t.Fatalf("legacy oracle has %d lines, want 19 (forja-code.md §1 and §2.3)", len(lines))
	}

	// Tokens that define the behaviour replaced by this module.
	for _, token := range []string{
		"PORT=18218",
		"SLUG='atalhos-cloudif-iff1860746'",
		"STATE='/var/lib/cloudif/production-sealed-target/state.json'",
		"'/health'",
		"'/v1/status'",
		"'production_target_sealed'",
		"'effects_not_supported'",
		"'retry_after_seconds'",
		"'secrets_exposed'",
		"no-store",
		"nosniff",
		"activation_allowed",
		"production_effects_enabled",
		"artifact_alias_attached",
		"published_ports",
		"created_at",
	} {
		if !strings.Contains(string(src), token) {
			t.Fatalf("legacy oracle no longer contains %q", token)
		}
	}
}

// TestBodiesAreDerivedFromLegacyLiterals re-derives the canonical payloads from
// the Python source itself, so a typo in a Go constant cannot silently pass a
// hand-written expectation. The transformation is exactly what json.dumps with
// separators=(",", ":") does to these ASCII-only dict literals.
func TestBodiesAreDerivedFromLegacyLiterals(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "legacy", "cloudif-production-sealed-target.py"))
	if err != nil {
		t.Fatalf("read legacy oracle: %v", err)
	}
	text := string(src)

	cases := map[string]string{
		"self.out(200,{": bodyHealth,
		"self.out(503,{": bodySealed,
		"self.out(405,{": bodyEffectsNotSupported,
	}
	for marker, want := range cases {
		dict, err := extractDictLiteral(text, marker)
		if err != nil {
			t.Fatalf("%s: %v", marker, err)
		}
		got := pythonDictToJSON(dict)
		if got != want {
			t.Fatalf("payload drift for %s\n got: %s\nwant: %s", marker, got, want)
		}
	}
}

func extractDictLiteral(text, marker string) (string, error) {
	start := strings.Index(text, marker)
	if start < 0 {
		return "", fmt.Errorf("marker %q not found", marker)
	}
	rest := text[start+len(marker):]
	end := strings.Index(rest, "})")
	if end < 0 {
		return "", fmt.Errorf("unterminated dict after %q", marker)
	}
	return rest[:end], nil
}

func pythonDictToJSON(dict string) string {
	out := strings.ReplaceAll(dict, "'", `"`)
	out = strings.ReplaceAll(out, "True", "true")
	out = strings.ReplaceAll(out, "False", "false")
	out = strings.ReplaceAll(out, "SLUG", `"`+ProjectSlug+`"`)
	out = strings.ReplaceAll(out, " ", "")
	return "{" + out + "}"
}

func TestContractConstantsMatchOracle(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "legacy", "cloudif-production-sealed-target.py"))
	if err != nil {
		t.Fatalf("read legacy oracle: %v", err)
	}
	text := string(src)

	if !strings.Contains(text, "PORT=18218") || DefaultAddr != "10.62.91.2:18218" {
		t.Fatalf("address drift: legacy PORT=18218, Go DefaultAddr=%q", DefaultAddr)
	}
	if !strings.Contains(text, "SLUG='"+ProjectSlug+"'") {
		t.Fatalf("project slug drift: %q", ProjectSlug)
	}
	if !strings.Contains(text, "STATE='"+DefaultStatePath+"'") {
		t.Fatalf("state path drift: %q", DefaultStatePath)
	}
	if ServiceName != "production-sealed-target" {
		t.Fatalf("service name drift: %q", ServiceName)
	}
}
