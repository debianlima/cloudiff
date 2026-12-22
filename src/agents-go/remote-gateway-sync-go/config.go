package main

import (
	"os"
	"strings"
)

// Config holds the KEY=VALUE pairs read from the gateway env file.
type Config map[string]string

// splitLines mirrors Python's str.splitlines() for the line endings that can
// appear in an env file (LF, CRLF and lone CR), without inventing an extra
// trailing empty line.
func splitLines(data string) []string {
	data = strings.ReplaceAll(data, "\r\n", "\n")
	data = strings.ReplaceAll(data, "\r", "\n")
	lines := strings.Split(data, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// ParseEnv reproduces the reference Python parser:
//
//	for line in ENV.read_text().splitlines():
//	    if not line or line.lstrip().startswith('#') or '=' not in line: continue
//	    k,v=line.split('=',1); out[k.strip()]=v.strip()
//
// Values are not unquoted; duplicate keys keep the last value.
func ParseEnv(data string) Config {
	out := Config{}
	for _, line := range splitLines(data) {
		if line == "" || strings.HasPrefix(strings.TrimLeft(line, " \t\r\n\v\f"), "#") || !strings.Contains(line, "=") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

// LoadEnv reads and parses the env file. On error the returned error is an
// *FeedError whose Class mirrors the Python exception name.
func LoadEnv(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, &FeedError{Class: fileErrorClass(err), Detail: err.Error()}
	}
	return ParseEnv(string(b)), nil
}
