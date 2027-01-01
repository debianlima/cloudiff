// Package jsonx writes compact JSON byte-for-byte compatible with Python's
// json.dumps(obj, ensure_ascii=False, separators=(',', ':')).
//
// Go's encoding/json differs from that Python configuration in two ways that
// matter for response parity: it escapes '<', '>', '&' and U+2028/U+2029 even
// with SetEscapeHTML(false), and it sorts map keys. The handlers here need
// SQLite column order inside row objects, so this writer keeps insertion order
// explicitly.
package jsonx

import (
	"strconv"
	"unicode/utf8"
)

const hexDigits = "0123456789abcdef"

// Writer accumulates a JSON document in insertion order.
type Writer struct {
	buf []byte
}

// New returns an empty writer with a small preallocated buffer.
func New() *Writer {
	return &Writer{buf: make([]byte, 0, 512)}
}

// Bytes returns the accumulated document.
func (w *Writer) Bytes() []byte { return w.buf }

// Raw appends already-encoded bytes.
func (w *Writer) Raw(s string) { w.buf = append(w.buf, s...) }

// RawBytes appends already-encoded bytes.
func (w *Writer) RawBytes(b []byte) { w.buf = append(w.buf, b...) }

// Byte appends one structural byte.
func (w *Writer) Byte(c byte) { w.buf = append(w.buf, c) }

// Bool appends true/false.
func (w *Writer) Bool(v bool) {
	if v {
		w.Raw("true")
	} else {
		w.Raw("false")
	}
}

// Int64 appends a base-10 integer.
func (w *Writer) Int64(v int64) {
	w.buf = strconv.AppendInt(w.buf, v, 10)
}

// Uint64 appends a base-10 unsigned integer.
func (w *Writer) Uint64(v uint64) {
	w.buf = strconv.AppendUint(w.buf, v, 10)
}

// Number appends a pre-validated decimal integer literal.
func (w *Writer) Number(literal string) {
	w.Raw(literal)
}

// Null appends null.
func (w *Writer) Null() { w.Raw("null") }

// Key appends a quoted object key followed by ':'.
func (w *Writer) Key(k string) {
	w.String(k)
	w.Byte(':')
}

// String appends a JSON string with Python ensure_ascii=False escaping.
func (w *Writer) String(s string) {
	w.buf = AppendString(w.buf, s)
}

// AppendString encodes s like Python json.dumps(..., ensure_ascii=False):
// quotes, backslashes and control characters below 0x20 are escaped, every
// other valid UTF-8 rune is emitted verbatim. Invalid UTF-8 bytes are replaced
// with U+FFFD, mirroring the collector's UTF-8 errors="replace" decoding.
func AppendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' {
			dst = append(dst, s[start:i]...)
			switch c {
			case '"':
				dst = append(dst, '\\', '"')
			case '\\':
				dst = append(dst, '\\', '\\')
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			}
			i++
			start = i
			continue
		}
		if c < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\uFFFD"...)
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	dst = append(dst, '"')
	return dst
}
