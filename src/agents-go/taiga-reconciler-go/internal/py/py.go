// Package py reproduces the small subset of Python semantics used by
// taiga-reconciler.py when it validates, coerces and serialises JSON values.
// The goal is byte-compatible stdin payloads for the embedded Django scripts
// (json.dumps defaults: ensure_ascii=True, separators=(', ', ': '), insertion
// order) and the same truthiness rules as Python's `x or fallback`.
package py

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Field is one key/value pair of an insertion-ordered JSON object.
type Field struct {
	Key   string
	Value any
}

// Object is a JSON object that keeps Python dict insertion order when dumped.
type Object []Field

// Truthy mirrors Python's bool(value) for values produced by encoding/json
// (with UseNumber) and the helpers in this package.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		return numberTruthy(string(x))
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0 || math.IsNaN(x)
	case []any:
		return len(x) > 0
	case []Object:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case Object:
		return len(x) > 0
	default:
		return true
	}
}

func numberTruthy(lit string) bool {
	if !strings.ContainsAny(lit, ".eE") {
		i, ok := new(big.Int).SetString(lit, 10)
		return ok && i.Sign() != 0
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			// Python json.loads turns 1e400 into inf (truthy) and 1e-400 into 0.0.
			if strings.ContainsAny(lit, "eE") {
				parts := strings.FieldsFunc(lit, func(r rune) bool { return r == 'e' || r == 'E' })
				if len(parts) == 2 {
					exp, eerr := strconv.Atoi(parts[1])
					if eerr == nil && exp > 0 {
						return true
					}
				}
			}
		}
		return false
	}
	return f != 0 || math.IsNaN(f)
}

// Or mirrors Python's `v or fallback`.
func Or(v, fallback any) any {
	if Truthy(v) {
		return v
	}
	return fallback
}

// Strip mirrors str.strip() for the common Unicode whitespace set.
func Strip(s string) string { return strings.TrimSpace(s) }

// Lower mirrors str.lower() for ASCII and simple Unicode mappings. Python's
// full case mapping (e.g. U+0130 -> "i\u0307", Greek final sigma) differs in
// rare code points; see README (Lacunas de paridade).
func Lower(s string) string { return strings.ToLower(s) }

// Runes returns the first n Unicode code points, like Python s[:n].
func Runes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// RuneLen returns the number of Unicode code points, like Python len(str).
func RuneLen(s string) int { return utf8.RuneCountInString(s) }

// Str approximates Python's str(value) for JSON-decoded values.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return numberString(string(x))
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyFloat(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		return reprMap(x)
	case Object:
		parts := make([]string, len(x))
		for i, f := range x {
			parts[i] = pyRepr(f.Key) + ": " + pyRepr(f.Value)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return fmt.Sprint(x)
	}
}

func numberString(lit string) string {
	if !strings.ContainsAny(lit, ".eE") {
		if i, ok := new(big.Int).SetString(lit, 10); ok {
			return i.String()
		}
		return lit
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return lit
	}
	return pyFloat(f)
}

func reprMap(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, pyRepr(k)+": "+pyRepr(m[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func pyRepr(v any) string {
	s, ok := v.(string)
	if !ok {
		return Str(v)
	}
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch r {
		case rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// Dump mirrors Python json.dumps(value) with its default arguments:
// ensure_ascii=True, separators=(", ", ": "), insertion order for Object.
func Dump(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := dump(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func dump(b *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		encodeString(b, x)
	case json.Number:
		b.WriteString(numberString(string(x)))
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(pyFloat(x))
	case Object:
		b.WriteByte('{')
		for i, f := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			encodeString(b, f.Key)
			b.WriteString(": ")
			if err := dump(b, f.Value); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := dump(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			encodeString(b, k)
			b.WriteString(": ")
			if err := dump(b, x[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("py.Dump: unsupported type %T", v)
	}
	return nil
}

// encodeString mirrors Python json encoder with ensure_ascii=True.
func encodeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			switch {
			case r < 0x20:
				fmt.Fprintf(b, `\u%04x`, r)
			case r < 0x7f:
				b.WriteRune(r)
			case r <= 0xffff:
				fmt.Fprintf(b, `\u%04x`, r)
			default:
				r -= 0x10000
				hi := 0xd800 + (r >> 10)
				lo := 0xdc00 + (r & 0x3ff)
				fmt.Fprintf(b, `\u%04x\u%04x`, hi, lo)
			}
		}
	}
	b.WriteByte('"')
}

// pyFloat renders a float like Python repr(float): shortest round-trip
// digits, fixed notation for exponents in [-4, 15], scientific otherwise,
// with a trailing ".0" for integral values in fixed notation.
func pyFloat(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	neg := math.Signbit(f)
	if neg {
		f = -f
	}
	// FormatFloat with 'e' and precision -1 yields the shortest mantissa.
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expPart, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expPart)
	digits := strings.Replace(mant, ".", "", 1)

	var out string
	if exp >= -4 && exp < 16 {
		if exp >= 0 {
			if len(digits) <= exp+1 {
				out = digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
			} else {
				out = digits[:exp+1] + "." + digits[exp+1:]
			}
		} else {
			out = "0." + strings.Repeat("0", -exp-1) + digits
		}
	} else {
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		out = fmt.Sprintf("%se%+03d", m, exp)
	}
	if neg {
		out = "-" + out
	}
	return out
}

// SplitLines mirrors Python str.splitlines(): \n, \r, \r\n, \v, \f, \x1c,
// \x1d, \x1e, \x85, U+2028 and U+2029 are line boundaries and are dropped.
func SplitLines(s string) []string {
	if s == "" {
		return []string{}
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		sep := 0
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
			sep = size
		case '\r':
			sep = size
			if i+size < len(s) && s[i+size] == '\n' {
				sep += 1
			}
		}
		if sep > 0 {
			lines = append(lines, s[start:i])
			i += sep
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// DecodeJSON mirrors json.loads for the cases the service cares about:
// strict UTF-8, one top-level value, no trailing data, numbers preserved.
func DecodeJSON(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("invalid utf-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("extra data")
		}
		return nil, err
	}
	return v, nil
}

// MarshalCompactNoEscape mirrors json.dumps(obj, ensure_ascii=False,
// separators=(",", ":")) for responses: compact, raw UTF-8 and without Go's
// HTML escaping of <, > and &.
func MarshalCompactNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}
