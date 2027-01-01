package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "projects")
	events := filepath.Join(t.TempDir(), "events")
	store, err := New(dir, events)
	if err != nil {
		t.Fatal(err)
	}
	return store, dir
}

func TestSaveMergesLegacyDocument(t *testing.T) {
	store, dir := newStore(t)
	if _, err := store.Save("projeto-um", Doc{
		"project_slug": "projeto-um",
		"forgejo":      map[string]any{"owner": "cloudif", "repo": "cloudif-projeto-um"},
		"unknown_key":  "preservar",
	}); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Save("projeto-um", Doc{"name": "Projeto Um"})
	if err != nil {
		t.Fatal(err)
	}
	if doc.GetString("name") != "Projeto Um" {
		t.Fatalf("name = %q", doc.GetString("name"))
	}
	if doc.GetString("unknown_key") != "preservar" {
		t.Fatal("unknown legacy keys must be preserved for rollback")
	}
	if doc.GetString("updated_at") == "" {
		t.Fatal("updated_at must be stamped")
	}
	if owner := doc.GetMap("forgejo")["owner"]; owner != "cloudif" {
		t.Fatalf("nested forgejo lost: %v", owner)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "projeto-um.json"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("file is not valid JSON: %v", err)
	}
	if onDisk["name"] != "Projeto Um" {
		t.Fatalf("file content = %v", onDisk)
	}
}

func TestLoadMissingAndInvalidSlug(t *testing.T) {
	store, _ := newStore(t)
	if _, exists, err := store.Load("nao-existe"); err != nil || exists {
		t.Fatalf("expected missing document, got exists=%v err=%v", exists, err)
	}
	if _, _, err := store.Load("../escape"); err == nil {
		t.Fatal("invalid slug must be rejected")
	}
}

func TestCorruptDocumentIsQuarantined(t *testing.T) {
	store, dir := newStore(t)
	path := filepath.Join(dir, "projeto-dois.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Save("projeto-dois", Doc{"name": "novo"})
	if err != nil {
		t.Fatalf("save must recover from a corrupt file: %v", err)
	}
	if doc.GetString("name") != "novo" {
		t.Fatalf("doc = %v", doc)
	}
	entries, _ := os.ReadDir(dir)
	quarantined := false
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			quarantined = true
		}
	}
	if !quarantined {
		t.Fatal("corrupt file must be kept aside")
	}
}

func TestListSortedAndSkipsUnreadable(t *testing.T) {
	store, dir := newStore(t)
	for _, slug := range []string{"projeto-b", "projeto-a"} {
		if _, err := store.Save(slug, Doc{"name": slug}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	docs, err := store.List()
	if err == nil {
		t.Fatal("expected the corrupt entry to be reported")
	}
	if len(docs) != 2 {
		t.Fatalf("expected 2 documents, got %d", len(docs))
	}
	if docs[0].GetString("project_slug") != "projeto-a" {
		t.Fatalf("order = %v", docs[0].GetString("project_slug"))
	}
}

func TestEventPathAndContent(t *testing.T) {
	store, _ := newStore(t)
	path, err := store.Event("release", "projeto-um", map[string]any{"version": "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		t.Fatal("event file is empty")
	}
	if _, err := store.Event("../x", "projeto-um", nil); err == nil {
		t.Fatal("invalid kind must be rejected")
	}
}

func TestReady(t *testing.T) {
	store, dir := newStore(t)
	if err := store.Ready(); err != nil {
		t.Fatalf("ready: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("readiness must not leave files behind: %v", entries)
	}
}
