package config

import (
	"strings"
	"testing"
)

func TestStrictPayloadDefaultsToOff(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.StrictPayload {
		t.Fatal("strict payload must be off by default (legacy ignores unknown keys)")
	}
}

func TestStrictPayloadAcceptsOperatorSpellings(t *testing.T) {
	for _, value := range []string{"1", "true", "TRUE", "yes", "on", " on "} {
		cfg, err := Load(env(map[string]string{"CLOUDIF_PREVIEW_STRICT_PAYLOAD": value}))
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", value, err)
		}
		if !cfg.StrictPayload {
			t.Fatalf("%q: strict payload not enabled", value)
		}
		if len(cfg.Warnings) == 0 || !strings.Contains(cfg.Warnings[0], "CLOUDIF_PREVIEW_STRICT_PAYLOAD") {
			t.Fatalf("%q: expected an operator warning, got %v", value, cfg.Warnings)
		}
	}
	for _, value := range []string{"0", "false", "no", "off"} {
		cfg, err := Load(env(map[string]string{"CLOUDIF_PREVIEW_STRICT_PAYLOAD": value}))
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", value, err)
		}
		if cfg.StrictPayload {
			t.Fatalf("%q: strict payload enabled", value)
		}
	}
}

func TestStrictPayloadRejectsGarbage(t *testing.T) {
	if _, err := Load(env(map[string]string{"CLOUDIF_PREVIEW_STRICT_PAYLOAD": "maybe"})); err == nil {
		t.Fatal("expected an error for a non-boolean value")
	}
}
