package django

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestParseResponse(t *testing.T) {
	t.Run("simple", func(t *testing.T) {
		obj, code := ParseResponse([]byte("{\"ok\": true, \"n\": 1}\n"))
		if code != "" {
			t.Fatalf("code = %q", code)
		}
		if !reflect.DeepEqual(obj, map[string]any{"ok": true, "n": json.Number("1")}) {
			t.Fatalf("obj = %#v", obj)
		}
	})

	t.Run("ignores non-brace lines and picks last brace line", func(t *testing.T) {
		stdout := "INFO boot\nhello\n  {\"ok\": false, \"error\": \"first\"}\n{\"ok\": true, \"error\": \"\"}\n"
		obj, code := ParseResponse([]byte(stdout))
		if code != "" {
			t.Fatalf("code = %q", code)
		}
		if obj["ok"] != true || obj["error"] != "" {
			t.Fatalf("obj = %#v", obj)
		}
	})

	t.Run("leading whitespace before brace", func(t *testing.T) {
		obj, code := ParseResponse([]byte("  \t {\"ok\": true}\r\n"))
		if code != "" || obj["ok"] != true {
			t.Fatalf("obj=%#v code=%q", obj, code)
		}
	})

	t.Run("invalid outputs", func(t *testing.T) {
		cases := []struct {
			name   string
			stdout string
			want   string
		}{
			{"empty", "", "invalid_django_response"},
			{"no braces", "INFO boot\nhello\n[1,2]\n", "invalid_django_response"},
			{"bad json", "{\"ok\": true, broken\n", "invalid_json_response"},
			{"trailing garbage", "{\"ok\": true} trailing\n", "invalid_json_response"},
			{"brace prefix only", "{not json}\n", "invalid_json_response"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, code := ParseResponse([]byte(tc.stdout)); code != tc.want {
					t.Errorf("code = %q, want %q", code, tc.want)
				}
			})
		}
	})
}
