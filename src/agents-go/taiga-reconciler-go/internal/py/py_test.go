package py

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
)

func TestDumpReconcilePayloadMatchesPython(t *testing.T) {
	obj := Object{
		{Key: "slug", Value: "demo"},
		{Key: "name", Value: `Projeto São <x> & "y"`},
		{Key: "description", Value: "linha1\nlinha2\ttab\\"},
		{Key: "owner", Value: ""},
		{Key: "desired_members", Value: []any{
			Object{
				{Key: "username", Value: "alice"},
				{Key: "email", Value: ""},
				{Key: "full_name", Value: "alice"},
				{Key: "is_owner", Value: false},
			},
			Object{
				{Key: "username", Value: "bob"},
				{Key: "email", Value: "bob@example.com"},
				{Key: "full_name", Value: "Bob"},
				{Key: "is_owner", Value: true},
			},
		}},
	}
	got, err := Dump(obj)
	if err != nil {
		t.Fatalf("Dump: %v", err)
	}
	want := `{"slug": "demo", "name": "Projeto S\u00e3o <x> & \"y\"", "description": "linha1\nlinha2\ttab\\", "owner": "", "desired_members": [{"username": "alice", "email": "", "full_name": "alice", "is_owner": false}, {"username": "bob", "email": "bob@example.com", "full_name": "Bob", "is_owner": true}]}`
	if string(got) != want {
		t.Fatalf("Dump mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestDumpSimplePayloadsMatchPython(t *testing.T) {
	cases := []struct {
		name string
		obj  Object
		want string
	}{
		{
			"delete",
			Object{{Key: "slug", Value: "demo"}},
			`{"slug": "demo"}`,
		},
		{
			"grant",
			Object{
				{Key: "slug", Value: "demo"},
				{Key: "username", Value: "alice"},
				{Key: "email", Value: ""},
				{Key: "full_name", Value: "alice"},
			},
			`{"slug": "demo", "username": "alice", "email": "", "full_name": "alice"}`,
		},
		{
			"summary",
			Object{
				{Key: "slug", Value: "demo"},
				{Key: "subject", Value: "alice"},
				{Key: "include_members", Value: true},
			},
			`{"slug": "demo", "subject": "alice", "include_members": true}`,
		},
		{
			"emoji-and-del",
			Object{{Key: "s", Value: "😀\x7f"}},
			`{"s": "\ud83d\ude00\u007f"}`,
		},
		{
			"line-separator",
			Object{{Key: "s", Value: "a\u2028b"}},
			`{"s": "a\u2028b"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Dump(tc.obj)
			if err != nil {
				t.Fatalf("Dump: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestStrMatchesPython(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{nil, "None"},
		{true, "True"},
		{false, "False"},
		{"x", "x"},
		{json.Number("123"), "123"},
		{json.Number("-0"), "0"},
		{json.Number("1.0"), "1.0"},
		{json.Number("1e2"), "100.0"},
		{json.Number("1e16"), "1e+16"},
		{json.Number("1e-5"), "1e-05"},
		{json.Number("1e-4"), "0.0001"},
		{json.Number("1e21"), "1e+21"},
		{json.Number("1234567890123456.0"), "1234567890123456.0"},
		{math.NaN(), "NaN"},
		{math.Inf(1), "Infinity"},
		{math.Inf(-1), "-Infinity"},
		{[]any{"a", true}, "['a', True]"},
		{map[string]any{"b": 1.5, "a": "x"}, "{'a': 'x', 'b': 1.5}"},
	}
	for _, tc := range cases {
		if got := Str(tc.in); got != tc.want {
			t.Errorf("Str(%#v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTruthyMatchesPython(t *testing.T) {
	falsy := []any{
		nil, false, 0, 0.0, "", json.Number("0"), json.Number("0.0"), json.Number("-0"),
		[]any{}, map[string]any{}, Object{},
	}
	for _, v := range falsy {
		if Truthy(v) {
			t.Errorf("Truthy(%#v) = true, want false", v)
		}
	}
	truthy := []any{
		true, 1, -1, 0.5, " ", "false", json.Number("1"), json.Number("1e400"),
		[]any{nil}, map[string]any{"a": nil}, Object{{Key: "a", Value: nil}},
		[]Object{{{Key: "a", Value: nil}}},
	}
	for _, v := range truthy {
		if !Truthy(v) {
			t.Errorf("Truthy(%#v) = false, want true", v)
		}
	}
}

func TestRunesMatchesPythonSlicing(t *testing.T) {
	s := "é😀abc"
	if got := Runes(s, 2); got != "é😀" {
		t.Fatalf("Runes = %q", got)
	}
	if got := Runes(s, 0); got != "" {
		t.Fatalf("Runes 0 = %q", got)
	}
	if got := Runes(s, 100); got != s {
		t.Fatalf("Runes 100 = %q", got)
	}
	if got := RuneLen(s); got != 5 {
		t.Fatalf("RuneLen = %d", got)
	}
	long := ""
	for i := 0; i < 210; i++ {
		long += "é"
	}
	if got := Runes(long, 200); RuneLen(got) != 200 {
		t.Fatalf("RuneLen(trunc) = %d", RuneLen(got))
	}
}

func TestSplitLinesMatchesPython(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", []string{}},
		{"a\nb", []string{"a", "b"}},
		{"a\n", []string{"a"}},
		{"a\r\nb\rc\x0bd\u2028e\u2029f\u0085g\n\n", []string{"a", "b", "c", "d", "e", "f", "g", ""}},
		{"single", []string{"single"}},
	}
	for _, tc := range cases {
		got := SplitLines(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitLines(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestDecodeJSONStrict(t *testing.T) {
	v, err := DecodeJSON([]byte(` {"a": 1, "b": 1.5} `))
	if err != nil {
		t.Fatalf("DecodeJSON: %v", err)
	}
	m := v.(map[string]any)
	if m["a"].(json.Number) != "1" {
		t.Fatalf("number not preserved: %#v", m["a"])
	}
	for _, bad := range [][]byte{
		[]byte(`{"a":1}{"b":2}`),
		[]byte(`{"a":1} trailing`),
		[]byte(`{"a":1}` + "\x00"),
		{0xff, 0xfe},
		[]byte(``),
	} {
		if _, err := DecodeJSON(bad); err == nil {
			t.Errorf("DecodeJSON(%q) succeeded, want error", bad)
		}
	}
}

func TestMarshalCompactNoEscape(t *testing.T) {
	b, err := MarshalCompactNoEscape(map[string]any{"s": "São <x> & y"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	want := `{"s":"São <x> & y"}`
	if string(b) != want {
		t.Fatalf("got %s want %s", b, want)
	}
}
