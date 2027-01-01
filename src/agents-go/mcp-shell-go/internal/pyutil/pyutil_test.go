package pyutil

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestString(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{nil, "None"},
		{"abc", "abc"},
		{true, "True"},
		{false, "False"},
		{json.Number("9443"), "9443"},
		{1.5, "1.5"},
		{[]any{"a", "b"}, "['a', 'b']"},
	}
	for _, c := range cases {
		if got := String(c.in); got != c.want {
			t.Errorf("String(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestTruthy(t *testing.T) {
	if Truthy(nil) || Truthy(false) || Truthy("") || Truthy(json.Number("0")) || Truthy([]any{}) {
		t.Error("expected falsy values")
	}
	if !Truthy(true) || !Truthy("x") || !Truthy(json.Number("1")) || !Truthy([]any{"a"}) {
		t.Error("expected truthy values")
	}
}

func TestTruncRunes(t *testing.T) {
	if got := Trunc("héllo", 2); got != "hé" {
		t.Errorf("Trunc runes = %q", got)
	}
	if got := Trunc("abc", 10); got != "abc" {
		t.Errorf("Trunc short = %q", got)
	}
	if got := Trunc("abc", 0); got != "" {
		t.Errorf("Trunc zero = %q", got)
	}
}

func TestInt(t *testing.T) {
	if v, ok := Int(json.Number("42")); !ok || v != 42 {
		t.Errorf("json.Number: %v %v", v, ok)
	}
	if v, ok := Int("43"); !ok || v != 43 {
		t.Errorf("string: %v %v", v, ok)
	}
	if v, ok := Int(44.9); !ok || v != 44 {
		t.Errorf("float truncation: %v %v", v, ok)
	}
	if _, ok := Int("abc"); ok {
		t.Error("expected failure for non-numeric string")
	}
	if got := IntDefault(nil, 7); got != 0 {
		t.Errorf("IntDefault(nil) = %d, want 0", got)
	}
	if got := IntDefault(json.Number("9"), 7); got != 9 {
		t.Errorf("IntDefault(9) = %d", got)
	}
}

func TestSortedUniqueAndIntersects(t *testing.T) {
	got := SortedUnique([]string{"b", "a", "b", "c"})
	if !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Errorf("SortedUnique = %v", got)
	}
	if !Intersects([]string{"x", "y"}, []string{"y"}) {
		t.Error("expected intersect")
	}
	if Intersects([]string{"x"}, []string{"y"}) {
		t.Error("unexpected intersect")
	}
	if !ContainsString([]string{"a", "b"}, "b") || ContainsString([]string{"a"}, "z") {
		t.Error("ContainsString mismatch")
	}
}
