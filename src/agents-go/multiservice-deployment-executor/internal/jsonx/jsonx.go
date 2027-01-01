// Package jsonx provides order-preserving JSON objects and a compact encoder
// that matches the reference implementation's json.dumps(...,
// ensure_ascii=False, separators=(',',':')): no whitespace, no HTML escaping,
// UTF-8 kept as is.
package jsonx

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Field is one key/value pair in an ordered object.
type Field struct {
	Key   string
	Value any
}

// Object is an ordered JSON object. Success bodies are compared by key order in
// wire-golden tests, so insertion order is part of the contract.
type Object []Field

// O builds an Object from alternating key/value arguments.
func O(pairs ...any) Object {
	if len(pairs)%2 != 0 {
		panic("jsonx.O requires an even number of arguments")
	}
	object := make(Object, 0, len(pairs)/2)
	for index := 0; index < len(pairs); index += 2 {
		key, ok := pairs[index].(string)
		if !ok {
			panic("jsonx.O keys must be strings")
		}
		object = append(object, Field{Key: key, Value: pairs[index+1]})
	}
	return object
}

// Set replaces an existing key or appends a new one.
func (o Object) Set(key string, value any) Object {
	for index := range o {
		if o[index].Key == key {
			o[index].Value = value
			return o
		}
	}
	return append(o, Field{Key: key, Value: value})
}

// Get reads a key from an object literal.
func (o Object) Get(key string) (any, bool) {
	for index := range o {
		if o[index].Key == key {
			return o[index].Value, true
		}
	}
	return nil, false
}

// MarshalJSON preserves field order.
func (o Object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for index, field := range o {
		if index > 0 {
			buf.WriteByte(',')
		}
		key, err := Marshal(field.Key)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		value, err := Marshal(field.Value)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", field.Key, err)
		}
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// Marshal encodes without HTML escaping and without a trailing newline.
func Marshal(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	raw := buf.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	// encoding/json escapes U+2028/U+2029 even with SetEscapeHTML(false);
	// Python does not. Restore them so digests and bodies stay byte-identical.
	raw = bytes.ReplaceAll(raw, []byte(`\u2028`), []byte("\u2028"))
	raw = bytes.ReplaceAll(raw, []byte(`\u2029`), []byte("\u2029"))
	return raw, nil
}
