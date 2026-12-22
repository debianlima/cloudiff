package contract

import (
	"encoding/json"
	"testing"
)

func TestCanonicalMatchesPythonJSONDumps(t *testing.T) {
	value := map[string]any{
		"b":      json.Number("1"),
		"a":      "é",
		"nested": map[string]any{"z": []any{json.Number("1"), json.Number("2")}, "a": true},
	}
	raw, err := Canonical(value)
	if err != nil {
		t.Fatalf("canonical: %v", err)
	}
	const expected = `{"a":"é","b":1,"nested":{"a":true,"z":[1,2]}}`
	if string(raw) != expected {
		t.Fatalf("canonical mismatch\n got: %s\nwant: %s", raw, expected)
	}
	if digest := DigestOf(value); digest != "fd794be145747e801889c5215c7f62aca5aa6bbdd5385754525aca2568454ab0" {
		t.Fatalf("digest mismatch: %s", digest)
	}
}

func TestCanonicalVariablesDigestMatchesReference(t *testing.T) {
	payload := []byte(`{"web":{"API_URL":"https://x/é","PORT":8080},"":{}}`)
	object, err := DecodeObject(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if digest := DigestOf(object); digest != "1c4b31d4ad0f32c1f32f59dac4ac358295f8207c005fa65cf7e5f818d86c3e9b" {
		t.Fatalf("variables digest mismatch: %s", digest)
	}
}

func TestCanonicalNoHTMLOrUnicodeEscapes(t *testing.T) {
	value := map[string]any{"html": "<a>&</a>", "line": "a\u2028b"}
	raw, err := Canonical(value)
	if err != nil {
		t.Fatalf("canonical: %v", err)
	}
	if string(raw) != "{\"html\":\"<a>&</a>\",\"line\":\"a\u2028b\"}" {
		t.Fatalf("unexpected encoding: %s", raw)
	}
}

func TestDecodeObjectRejectsNonObject(t *testing.T) {
	if _, err := DecodeObject([]byte(`[1,2]`)); err == nil {
		t.Fatal("array must be rejected")
	}
	if _, err := DecodeObject([]byte(`{"a":`)); err == nil {
		t.Fatal("truncated json must be rejected")
	}
	object, err := DecodeObject([]byte(`{"n": 9007199254740993}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if PyStr(object["n"]) != "9007199254740993" {
		t.Fatalf("numbers must keep their literal form: %s", PyStr(object["n"]))
	}
}
