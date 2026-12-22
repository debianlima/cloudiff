package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTmpPathFor(t *testing.T) {
	cases := map[string]string{
		"/run/cloudif-remote/leases.json": "/run/cloudif-remote/leases.tmp",
		"/tmp/x/foo.bar.json":             "/tmp/x/foo.bar.tmp",
		"/tmp/x/leases":                   "/tmp/x/leases.tmp",
		"/tmp/x/.leases":                  "/tmp/x/.leases.tmp",
		"/tmp/x/.leases.json":             "/tmp/x/.leases.tmp",
		"leases.json":                     "leases.tmp",
	}
	for in, want := range cases {
		got := tmpPathFor(filepath.FromSlash(in))
		wantOS := filepath.FromSlash(want)
		if got != wantOS {
			t.Errorf("tmpPathFor(%q) = %q, want %q", in, got, wantOS)
		}
	}
}

func TestPyJSONString(t *testing.T) {
	cases := []struct{ in, want string }{
		{`abc`, `"abc"`},
		{"a\"b", `"a\"b"`},
		{`a\b`, `"a\\b"`},
		{"\b\f\n\r\t", `"\b\f\n\r\t"`},
		{"\x00\x01\x1f", `"\u0000\u0001\u001f"`},
		{"\x7f", `"\u007f"`},
		{"Forgejo · Git", `"Forgejo \u00b7 Git"`},
		{"café", `"caf\u00e9"`},
		{"😀", `"\ud83d\ude00"`},
		{"<&>", `"<&>"`},
	}
	for _, c := range cases {
		if got := pyJSONString(c.in); got != c.want {
			t.Errorf("pyJSONString(%q) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestWriteCacheBasic(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "sub", "leases.json")
	if err := WriteCache(cache, []byte("{\"fetched_at\":1,\"leases\":[]}\n"), ""); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "{\"fetched_at\":1,\"leases\":[]}\n" {
		t.Fatalf("content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "leases.tmp")); !os.IsNotExist(err) {
		t.Fatalf("tmp file should not remain: %v", err)
	}
	// Overwrite with new content.
	if err := WriteCache(cache, []byte("{\"fetched_at\":2,\"leases\":[]}\n"), ""); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(cache)
	if !strings.Contains(string(got), `"fetched_at":2`) {
		t.Fatalf("overwrite failed: %q", got)
	}
}

func TestWriteCacheMissingGroupKeepsOldCache(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "leases.json")
	if err := os.WriteFile(cache, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := WriteCache(cache, []byte("new\n"), "definitely-no-such-group-xyz")
	if classOf(err) != "KeyError" {
		t.Fatalf("class = %s (%v), want KeyError", classOf(err), err)
	}
	got, _ := os.ReadFile(cache)
	if string(got) != "old\n" {
		t.Fatalf("cache was replaced despite chown failure: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "leases.tmp")); err != nil {
		t.Fatalf("tmp should remain after failed chown: %v", err)
	}
}
