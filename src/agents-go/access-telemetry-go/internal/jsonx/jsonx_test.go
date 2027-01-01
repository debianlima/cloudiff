package jsonx

import "testing"

func TestAppendStringPythonParity(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"a<b>&\"c\"\\d\x00\x01\x1f\b\f\n\r\t", `"a<b>&\"c\"\\d\u0000\u0001\u001f\b\f\n\r\t"`},
		{"café\u2028x", "\"café\u2028x\""},
		{"http://x/y?a=1&b=2", `"http://x/y?a=1&b=2"`},
		{"plain", `"plain"`},
		{"quote'only", `"quote'only"`},
		{"", `""`},
	}
	for _, tc := range cases {
		got := string(AppendString(nil, tc.in))
		if got != tc.want {
			t.Errorf("AppendString(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestWriter(t *testing.T) {
	w := New()
	w.Byte('{')
	w.Key("ok")
	w.Bool(true)
	w.Byte(',')
	w.Key("n")
	w.Int64(-12)
	w.Byte(',')
	w.Key("u")
	w.Uint64(18446744073709551615)
	w.Byte(',')
	w.Key("x")
	w.Null()
	w.Byte(',')
	w.Key("big")
	w.Number("123456789012345678901234567890")
	w.Byte(',')
	w.Key("s")
	w.String("café<&>")
	w.Byte('}')
	want := `{"ok":true,"n":-12,"u":18446744073709551615,"x":null,"big":123456789012345678901234567890,"s":"café<&>"}`
	if string(w.Bytes()) != want {
		t.Errorf("got %s want %s", w.Bytes(), want)
	}
}
