package fileops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	store, err := New(filepath.Join(t.TempDir(), "fileops"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestAppendAssignsAscendingIDsAndPersists(t *testing.T) {
	store := newStore(t)
	first, err := store.Append("projeto-a", Event{Path: "site/index.html", Action: "create", Status: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Append("projeto-a", Event{Path: "site/about.html", Action: "create", Status: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != 1 || second.ID != 2 {
		t.Fatalf("ids = %d, %d; want 1, 2", first.ID, second.ID)
	}
	if first.TS == "" || !strings.HasSuffix(first.TS, "Z") {
		t.Fatalf("timestamp = %q; want the legacy UTC form", first.TS)
	}

	// A fresh process must resume from the file, not from memory.
	reopened, err := New(store.Dir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	third, err := reopened.Append("projeto-a", Event{Path: "site/index.html", Action: "update", Status: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	if third.ID != 3 {
		t.Fatalf("id after reopen = %d; want 3", third.ID)
	}
}

func TestHistoryIsNewestFirstAndFiltersByPath(t *testing.T) {
	store := newStore(t)
	for i := 0; i < 3; i++ {
		if _, err := store.Append("projeto-a", Event{Path: "site/index.html", Action: "update", Status: "committed"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Append("projeto-a", Event{Path: "site/other.html", Action: "create", Status: "committed"}); err != nil {
		t.Fatal(err)
	}

	all, err := store.History("projeto-a", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 || all[0].ID != 4 {
		t.Fatalf("history = %+v; want 4 events newest first", all)
	}
	only, err := store.History("projeto-a", "site/index.html", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 2 || only[0].ID != 3 || only[1].ID != 2 {
		t.Fatalf("filtered history = %+v; want ids 3,2", only)
	}
}

func TestContentRoundTripKeepsEmptyAndBinaryPrefixedData(t *testing.T) {
	store := newStore(t)
	binary := []byte{0x00, 0xff, 0xfe, 'a'}
	present64, _ := EncodeContent(binary, true)
	empty64, _ := EncodeContent([]byte{}, true)
	event, err := store.Append("projeto-a", Event{
		Path: "site/index.html", BeforePresent: false,
		AfterPresent: true, AfterContent64: present64,
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, found, err := store.Find("projeto-a", "site/index.html", event.ID)
	if err != nil || !found {
		t.Fatalf("find = %v, %v", found, err)
	}
	if _, present, _ := stored.Before(); present {
		t.Fatal("absent before-image must stay absent")
	}
	after, present, err := stored.After()
	if err != nil || !present || string(after) != string(binary) {
		t.Fatalf("after = %q present=%v err=%v", after, present, err)
	}

	emptyEvent, err := store.Append("projeto-a", Event{Path: "site/empty.txt", AfterPresent: true, AfterContent64: empty64})
	if err != nil {
		t.Fatal(err)
	}
	emptyStored, _, _ := store.Find("projeto-a", "site/empty.txt", emptyEvent.ID)
	if content, present, _ := emptyStored.After(); !present || len(content) != 0 {
		t.Fatalf("empty file must round-trip as present and empty: %q %v", content, present)
	}
}

func TestLatestAndFindRespectStatus(t *testing.T) {
	store := newStore(t)
	if _, err := store.Append("projeto-a", Event{Path: "a.html", Action: "update", Status: "committed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append("projeto-a", Event{Path: "a.html", Action: "update", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	latest, found, err := store.Latest("projeto-a", "a.html", "committed", "rolled_back")
	if err != nil || !found {
		t.Fatalf("latest = %v, %v", found, err)
	}
	if latest.ID != 1 {
		t.Fatalf("latest id = %d; want the committed event 1", latest.ID)
	}
	if _, found, _ := store.Find("projeto-a", "a.html", 2); !found {
		t.Fatal("failed event must still be findable by id")
	}
}

func TestCorruptLineIsSkippedNotRepaired(t *testing.T) {
	store := newStore(t)
	if _, err := store.Append("projeto-a", Event{Path: "a.html", Status: "committed"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.Dir(), "projeto-a.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"id":2,"path":` + "\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()

	events, err := store.History("projeto-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ID != 1 {
		t.Fatalf("events = %+v; want only the readable event", events)
	}
	next, err := store.Append("projeto-a", Event{Path: "b.html", Status: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != 2 {
		t.Fatalf("next id = %d; want 2 (the torn line never got an id)", next.ID)
	}
	// The torn line must still be on disk: the ledger is append-only.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `{"id":2,"path":`) {
		t.Fatal("the corrupt line was rewritten")
	}
}

func TestAppendAfterTornLineWithoutNewlineStartsOnNewLine(t *testing.T) {
	store := newStore(t)
	if _, err := store.Append("projeto-a", Event{Path: "a.html", Status: "committed"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.Dir(), "projeto-a.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// kill -9 during Append can leave a partial line without its trailing newline.
	if _, err := file.WriteString(`{"id":2,"path":`); err != nil {
		t.Fatal(err)
	}
	file.Close()

	next, err := store.Append("projeto-a", Event{Path: "b.html", Status: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != 2 {
		t.Fatalf("next id = %d; want 2", next.ID)
	}
	events, err := store.History("projeto-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].ID != 2 || events[0].Path != "b.html" || events[1].ID != 1 {
		t.Fatalf("events = %+v; new event must be readable after a torn line", events)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `{"id":2,"path":`) {
		t.Fatal("the torn line was rewritten in place")
	}
}

func TestIdempotencyKeyLookup(t *testing.T) {
	store := newStore(t)
	if _, err := store.Append("projeto-a", Event{Path: "a.html", IdempotencyKey: "req-1", RequestDigest: "d1", Status: "committed"}); err != nil {
		t.Fatal(err)
	}
	event, found, err := store.ByIdempotencyKey("projeto-a", "req-1")
	if err != nil || !found || event.RequestDigest != "d1" {
		t.Fatalf("lookup = %+v %v %v", event, found, err)
	}
	if _, found, _ := store.ByIdempotencyKey("projeto-a", "req-2"); found {
		t.Fatal("unknown key must not match")
	}
	if _, found, _ := store.ByIdempotencyKey("projeto-a", ""); found {
		t.Fatal("empty key must never match")
	}
}

func TestHistoryRejectsInvalidSlug(t *testing.T) {
	store := newStore(t)
	if _, err := store.History("../etc", "", 10); err == nil {
		t.Fatal("invalid slug must be rejected")
	}
}

func TestReady(t *testing.T) {
	if err := newStore(t).Ready(); err != nil {
		t.Fatal(err)
	}
}

// TestLegacyImporterFormatIsReadable pins the contract between
// scripts/import-fileops.py and this package: the importer writes one JSON
// object per line with exactly these keys.
func TestLegacyImporterFormatIsReadable(t *testing.T) {
	store := newStore(t)
	line := `{"id":7,"ts":"2026-12-13T10:00:00Z","project_slug":"demo","repo":"cloudif-demo","branch":"main","path":"site/index.html","action":"create","status":"committed","commit_sha":"abc","before_sha256":"","after_sha256":"d1","message":"msg","source":"portal","before_present":false,"before_content_b64":"","after_present":true,"after_content_b64":"aGVsbG8=","raw_response":"{}"}` + "\n"
	if err := os.WriteFile(filepath.Join(store.Dir(), "demo.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	events, err := store.History("demo", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ID != 7 || events[0].AfterSHA256 != "d1" {
		t.Fatalf("events = %+v", events)
	}
	if _, present, _ := events[0].Before(); present {
		t.Fatal("legacy NULL before_content must stay absent")
	}
	after, present, err := events[0].After()
	if err != nil || !present || string(after) != "hello" {
		t.Fatalf("after = %q present=%v err=%v", after, present, err)
	}
	view := events[0].View()
	if _, leaked := view["before_content_b64"]; leaked {
		t.Fatalf("view leaked storage fields: %v", view)
	}
	// The next appended event must continue from the imported id.
	next, err := store.Append("demo", Event{Path: "site/index.html", Status: "committed"})
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != 8 {
		t.Fatalf("next id = %d; want 8", next.ID)
	}
}
