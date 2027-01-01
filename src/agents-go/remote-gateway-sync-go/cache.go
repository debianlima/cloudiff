package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// tmpPathFor mirrors pathlib.Path.with_suffix('.tmp'): the last suffix is
// replaced, or '.tmp' is appended when the name has no suffix.
func tmpPathFor(cachePath string) string {
	dir, base := filepath.Split(cachePath)
	ext := filepath.Ext(base)
	// A leading dot alone (".leases") is not a suffix for pathlib.
	if ext == base {
		ext = ""
	}
	stem := strings.TrimSuffix(base, ext)
	return filepath.Join(dir, stem+".tmp")
}

// pyJSONString encodes a string like Python's json.dumps(..., ensure_ascii=True,
// separators=(',', ':')): no HTML escaping, non-ASCII as \uXXXX (surrogate
// pairs above the BMP), control characters escaped.
func pyJSONString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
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
				fmt.Fprintf(&b, `\u%04x`, r)
			case r > 0x7e:
				if r <= 0xffff {
					fmt.Fprintf(&b, `\u%04x`, r)
				} else {
					u := r - 0x10000
					fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(u>>10), 0xdc00+(u&0x3ff))
				}
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func writePyJSON(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		b.WriteString(pyJSONString(t))
	case json.Number:
		if _, err := strconv.ParseInt(string(t), 10, 64); err == nil {
			b.WriteString(string(t))
			return
		}
		if f, err := strconv.ParseFloat(string(t), 64); err == nil {
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
			return
		}
		b.WriteString(string(t))
	case []any:
		b.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writePyJSON(b, item)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(pyJSONString(k))
			b.WriteByte(':')
			writePyJSON(b, t[k])
		}
		b.WriteByte('}')
	default:
		b.WriteString(pyJSONString(fmt.Sprint(v)))
	}
}

// MarshalFeed renders the cache document in the same compact shape as the
// Python reference: {"fetched_at":N,"leases":[...]}\n
func MarshalFeed(f *Feed) []byte {
	var b strings.Builder
	b.Grow(64 + len(f.Leases)*160)
	b.WriteString(`{"fetched_at":`)
	b.WriteString(strconv.FormatInt(f.FetchedAt, 10))
	b.WriteString(`,"leases":[`)
	for i, row := range f.Leases {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('{')
		for j, k := range allowedKeys {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(pyJSONString(k))
			b.WriteByte(':')
			writePyJSON(&b, row[k])
		}
		b.WriteByte('}')
	}
	b.WriteString("]}\n")
	return []byte(b.String())
}

// WriteCache atomically replaces cachePath with data using tmpPathFor, with
// mode 0640 and owner root:<group> (when group != ""). Order matches the
// Python reference: mkdir -p, write tmp, chmod, chown, rename.
func WriteCache(cachePath string, data []byte, group string) error {
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return &FeedError{Class: "OSError", Detail: err.Error()}
	}
	tmp := tmpPathFor(cachePath)
	if err := os.WriteFile(tmp, data, 0o666); err != nil {
		return &FeedError{Class: "OSError", Detail: err.Error()}
	}
	if err := os.Chmod(tmp, 0o640); err != nil {
		return &FeedError{Class: "OSError", Detail: err.Error()}
	}
	if group != "" {
		g, err := user.LookupGroup(group)
		if err != nil {
			return &FeedError{Class: "KeyError", Detail: fmt.Sprintf("group %q not found", group)}
		}
		gid, err := strconv.Atoi(g.Gid)
		if err != nil {
			return &FeedError{Class: "OSError", Detail: "invalid gid: " + g.Gid}
		}
		if err := os.Chown(tmp, 0, gid); err != nil {
			return &FeedError{Class: "OSError", Detail: err.Error()}
		}
	}
	if err := os.Rename(tmp, cachePath); err != nil {
		return &FeedError{Class: "OSError", Detail: err.Error()}
	}
	return nil
}
