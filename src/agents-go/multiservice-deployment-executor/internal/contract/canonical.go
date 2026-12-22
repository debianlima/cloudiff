// Package contract contains the pure, dependency-free part of the
// multiservice-deployment-executor wire contract: canonical JSON hashing,
// typed errors, payload validation and the nginx bridge renderer.
//
// The reference implementation is
// components/runtime/current-apps/multiservice-deployment-executor-current/
// cloudif-multiservice-deployment-executor.py (release t074-apponly-v2-20261205).
// Every rule here points back to that file by function name so a reviewer can
// diff behaviour instead of guessing.
package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
)

// Canonical reproduces Python's
// json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(',',':')).
//
// Digests are part of the wire contract (variables_digest, source_digest,
// snapshot_digest, service_digest), so the encoder must not drift: map keys are
// sorted, no whitespace is emitted, HTML characters are never escaped and
// non-ASCII text stays UTF-8.
func Canonical(value any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeCanonical(&buf, value); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CanonicalString is Canonical for callers that hash directly.
func CanonicalString(value any) (string, error) {
	raw, err := Canonical(value)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// SHA256Hex returns the hex digest of Canonical(value).
func SHA256Hex(value any) (string, error) {
	raw, err := Canonical(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func writeCanonical(buf *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if typed {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writeJSONString(buf, typed)
	case json.Number:
		buf.WriteString(string(typed))
	case float64:
		buf.WriteString(formatFloat(typed))
	case float32:
		buf.WriteString(formatFloat(float64(typed)))
	case int:
		buf.WriteString(strconv.FormatInt(int64(typed), 10))
	case int32:
		buf.WriteString(strconv.FormatInt(int64(typed), 10))
	case int64:
		buf.WriteString(strconv.FormatInt(typed, 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(typed, 10))
	case []any:
		buf.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case []string:
		buf.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, item)
		}
		buf.WriteByte(']')
	case []int:
		buf.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(strconv.Itoa(item))
		}
		buf.WriteByte(']')
	case []map[string]any:
		items := make([]any, len(typed))
		for index := range typed {
			items[index] = typed[index]
		}
		return writeCanonical(buf, items)
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, key)
			buf.WriteByte(':')
			if err := writeCanonical(buf, typed[key]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case map[string]string:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, key)
			buf.WriteByte(':')
			writeJSONString(buf, typed[key])
		}
		buf.WriteByte('}')
	case map[string]map[string]string:
		converted := make(map[string]any, len(typed))
		for key, item := range typed {
			converted[key] = item
		}
		return writeCanonical(buf, converted)
	case map[string][]string:
		converted := make(map[string]any, len(typed))
		for key, item := range typed {
			converted[key] = item
		}
		return writeCanonical(buf, converted)
	default:
		// Fallback: normalise through encoding/json so structs and exotic
		// slices still hash deterministically. Numbers are kept verbatim.
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var generic any
		if err := decoder.Decode(&generic); err != nil {
			return err
		}
		return writeCanonical(buf, generic)
	}
	return nil
}

func writeJSONString(buf *bytes.Buffer, value string) {
	buf.WriteByte('"')
	for _, char := range value {
		switch char {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		default:
			if char < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, char)
			} else {
				buf.WriteRune(char)
			}
		}
	}
	buf.WriteByte('"')
}

func formatFloat(value float64) string {
	if value == float64(int64(value)) && value < 1e15 && value > -1e15 {
		// Python prints floats with a trailing ".0"; JSON produced by json.dumps
		// does the same (1.0 -> "1.0"). Keep that shape for reproducibility.
		return strconv.FormatFloat(value, 'f', 1, 64)
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// DecodeObject decodes a JSON body the way the reference implementation sees
// it: an object at the top level, numbers kept verbatim (json.Number) so that
// digests are stable.
func DecodeObject(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, fmt.Errorf("trailing json data")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("json body is not an object")
	}
	return object, nil
}
