package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPyTruthy(t *testing.T) {
	cases := []struct {
		in   any
		want bool
	}{
		{nil, false},
		{false, false},
		{true, true},
		{"", false},
		{"x", true},
		{"0", true},
		{json.Number("0"), false},
		{json.Number("0.0"), false},
		{json.Number("-0"), false},
		{json.Number("1"), true},
		{json.Number("12"), true},
		{json.Number("0.5"), true},
		{[]any{}, false},
		{[]any{1}, true},
		{map[string]any{}, false},
		{map[string]any{"a": 1}, true},
	}
	for i, c := range cases {
		if got := pyTruthy(c.in); got != c.want {
			t.Errorf("case %d: pyTruthy(%#v) = %v, want %v", i, c.in, got, c.want)
		}
	}
}

func decodeT(t *testing.T, s string) any {
	t.Helper()
	v, err := decodeJSON([]byte(s))
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return v
}

func TestBuildFeedProjection(t *testing.T) {
	body := `{
	  "ok": true,
	  "secrets_exposed": false,
	  "extra": "ignored",
	  "leases": [
	    {"gateway_user":"cifremote173","lease_id":"rga_1","project_slug":"cpuhub",
	     "ssh_public_key":"ssh-ed25519 AAAA test","ssh_fingerprint":"SHA256:abc",
	     "targets_json":"[{\"gateway_host\":\"10.62.91.2\",\"gateway_port\":2222}]",
	     "expires_at":1797819999,"status":"active","actor":"alice","created_at":1},
	    {"gateway_user":"cifremote002","ssh_public_key":"ssh-ed25519 BBBB","targets_json":"[]"},
	    {"gateway_user":"cifremote003","ssh_public_key":"","targets_json":"[]"},
	    {"gateway_user":"cifremote004","targets_json":"[]"},
	    {"gateway_user":"cifremote005","ssh_public_key":"k"},
	    {"ssh_public_key":"k","targets_json":"[]"},
	    "not-a-dict"
	  ]
	}`
	// Non-dict row must abort the whole cycle (Python AttributeError).
	_, err := buildFeed(decodeT(t, body))
	if classOf(err) != "AttributeError" {
		t.Fatalf("non-dict row: class %s (%v), want AttributeError", classOf(err), err)
	}

	body2 := `{"ok": true, "secrets_exposed": false, "leases": [
	  {"gateway_user":"cifremote173","lease_id":"rga_1","project_slug":"cpuhub",
	   "ssh_public_key":"ssh-ed25519 AAAA test","ssh_fingerprint":"SHA256:abc",
	   "targets_json":"[{\"gateway_host\":\"10.62.91.2\",\"gateway_port\":2222}]",
	   "expires_at":1797819999,"status":"active","actor":"alice","created_at":1},
	  {"gateway_user":"cifremote002","ssh_public_key":"ssh-ed25519 BBBB","targets_json":"[]"}
	]}`
	feed, err := buildFeed(decodeT(t, body2))
	if err != nil {
		t.Fatalf("buildFeed: %v", err)
	}
	if len(feed.Leases) != 2 {
		t.Fatalf("leases = %d, want 2", len(feed.Leases))
	}
	row := feed.Leases[0]
	if len(row) != 7 {
		t.Fatalf("row keys = %d, want 7: %#v", len(row), row)
	}
	for _, k := range allowedKeys {
		if _, ok := row[k]; !ok {
			t.Errorf("missing allowed key %s", k)
		}
	}
	for _, k := range []string{"status", "actor", "created_at"} {
		if _, ok := row[k]; ok {
			t.Errorf("extra key %s leaked into projection", k)
		}
	}
	if row["gateway_user"] != "cifremote173" || row["expires_at"] != json.Number("1797819999") {
		t.Errorf("unexpected values: %#v", row)
	}
	row2 := feed.Leases[1]
	for _, k := range []string{"lease_id", "project_slug", "ssh_fingerprint", "expires_at"} {
		if v, ok := row2[k]; !ok || v != nil {
			t.Errorf("row2[%s] = %#v (present=%v), want null present", k, v, ok)
		}
	}
}

func TestBuildFeedFiltering(t *testing.T) {
	body := `{"ok":1,"secrets_exposed":false,"leases":[
	  {"gateway_user":"u1","ssh_public_key":"k1","targets_json":"[]"},
	  {"gateway_user":"cifremote003","ssh_public_key":"","targets_json":"[]"},
	  {"gateway_user":"cifremote004","targets_json":"[]"},
	  {"gateway_user":"cifremote005","ssh_public_key":"k5"},
	  {"ssh_public_key":"k6","targets_json":"[]"},
	  {"gateway_user":false,"ssh_public_key":"k7","targets_json":"[]"}
	]}`
	feed, err := buildFeed(decodeT(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(feed.Leases) != 1 || feed.Leases[0]["gateway_user"] != "u1" {
		t.Fatalf("got %#v", feed.Leases)
	}
}

func TestBuildFeedValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"ok false", `{"ok":false,"secrets_exposed":false,"leases":[]}`, "RuntimeError"},
		{"ok missing", `{"secrets_exposed":false,"leases":[]}`, "RuntimeError"},
		{"ok zero", `{"ok":0,"secrets_exposed":false,"leases":[]}`, "RuntimeError"},
		{"ok empty string", `{"ok":"","secrets_exposed":false,"leases":[]}`, "RuntimeError"},
		{"secrets true", `{"ok":true,"secrets_exposed":true,"leases":[]}`, "RuntimeError"},
		{"secrets missing", `{"ok":true,"leases":[]}`, "RuntimeError"},
		{"secrets zero", `{"ok":true,"secrets_exposed":0,"leases":[]}`, "RuntimeError"},
		{"secrets string", `{"ok":true,"secrets_exposed":"false","leases":[]}`, "RuntimeError"},
		{"top array", `[]`, "RuntimeError"},
		{"top string", `"x"`, "RuntimeError"},
		{"top null", `null`, "RuntimeError"},
		{"leases dict", `{"ok":true,"secrets_exposed":false,"leases":{"a":1}}`, "AttributeError"},
		{"leases string", `{"ok":true,"secrets_exposed":false,"leases":"abc"}`, "AttributeError"},
		{"leases true", `{"ok":true,"secrets_exposed":false,"leases":true}`, "AttributeError"},
		{"leases number", `{"ok":true,"secrets_exposed":false,"leases":5}`, "AttributeError"},
		{"row number", `{"ok":true,"secrets_exposed":false,"leases":[5]}`, "AttributeError"},
		{"row null", `{"ok":true,"secrets_exposed":false,"leases":[null]}`, "AttributeError"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := buildFeed(decodeT(t, c.body))
			if err == nil {
				t.Fatalf("expected error %s", c.want)
			}
			if classOf(err) != c.want {
				t.Fatalf("class = %s, want %s (%v)", classOf(err), c.want, err)
			}
		})
	}

	// Falsy leases values produce an empty list in Python (`d.get('leases') or []`).
	for _, leases := range []string{`null`, `0`, `""`, `{}`, `[]`, `false`} {
		body := fmt.Sprintf(`{"ok":true,"secrets_exposed":false,"leases":%s}`, leases)
		feed, err := buildFeed(decodeT(t, body))
		if err != nil {
			t.Errorf("leases=%s: unexpected err %v", leases, err)
			continue
		}
		if len(feed.Leases) != 0 {
			t.Errorf("leases=%s: got %d rows", leases, len(feed.Leases))
		}
	}
	// Missing leases key is also empty.
	feed, err := buildFeed(decodeT(t, `{"ok":true,"secrets_exposed":false}`))
	if err != nil || len(feed.Leases) != 0 {
		t.Errorf("missing leases: %v %#v", err, feed)
	}
}

func TestDecodeJSONErrors(t *testing.T) {
	for _, body := range []string{"", "not json", `{"ok":true} trailing`, `{"ok":`} {
		_, err := decodeJSON([]byte(body))
		if err == nil || classOf(err) != "JSONDecodeError" {
			t.Errorf("body %q: err=%v class=%s, want JSONDecodeError", body, err, classOf(err))
		}
	}
}

func TestFetchRequestShape(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotAuth, gotAccept = r.Header.Get("Authorization"), r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"secrets_exposed":false,"leases":[]}`)
	}))
	defer srv.Close()

	feed, err := Fetch(newHTTPClient(5*time.Second), srv.URL+"/", "tok-123")
	if err != nil {
		t.Fatal(err)
	}
	if len(feed.Leases) != 0 {
		t.Fatalf("leases = %d", len(feed.Leases))
	}
	if gotMethod != "GET" || gotPath != "/cloudiff/portal/internal/remote-ssh/active-users" {
		t.Fatalf("method=%s path=%s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer tok-123" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotAccept != "application/json" {
		t.Fatalf("Accept = %q", gotAccept)
	}
}

func TestFetchErrors(t *testing.T) {
	t.Run("http 403", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"ok":false,"error":"internal_denied"}`, http.StatusForbidden)
		}))
		defer srv.Close()
		_, err := Fetch(newHTTPClient(time.Second), srv.URL, "x")
		if classOf(err) != "HTTPError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("http 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		_, err := Fetch(newHTTPClient(time.Second), srv.URL, "x")
		if classOf(err) != "HTTPError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("bad json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "<html>oops</html>")
		}))
		defer srv.Close()
		_, err := Fetch(newHTTPClient(time.Second), srv.URL, "x")
		if classOf(err) != "JSONDecodeError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("invalid feed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"ok":true,"secrets_exposed":true,"leases":[]}`)
		}))
		defer srv.Close()
		_, err := Fetch(newHTTPClient(time.Second), srv.URL, "x")
		if classOf(err) != "RuntimeError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
		}))
		defer func() { close(release); srv.Close() }()
		_, err := Fetch(newHTTPClient(100*time.Millisecond), srv.URL, "x")
		if classOf(err) != "TimeoutError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()
		_, err := Fetch(newHTTPClient(500*time.Millisecond), url, "x")
		if classOf(err) != "URLError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("empty url value", func(t *testing.T) {
		_, err := Fetch(newHTTPClient(time.Second), "", "x")
		if classOf(err) != "ValueError" {
			t.Fatalf("class=%s err=%v", classOf(err), err)
		}
	})
	t.Run("redirect followed", func(t *testing.T) {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if atomic.AddInt32(&hits, 1) == 1 {
				http.Redirect(w, r, "/cloudiff/portal/internal/remote-ssh/active-users", http.StatusFound)
				return
			}
			fmt.Fprint(w, `{"ok":true,"secrets_exposed":false,"leases":[]}`)
		}))
		defer srv.Close()
		if _, err := Fetch(newHTTPClient(time.Second), srv.URL, "x"); err != nil {
			t.Fatalf("redirect failed: %v", err)
		}
		if atomic.LoadInt32(&hits) != 2 {
			t.Fatalf("hits = %d, want 2", hits)
		}
	})
}

func TestMarshalFeedGolden(t *testing.T) {
	feed := &Feed{
		FetchedAt: 1797819374,
		Leases: []map[string]any{
			{
				"gateway_user":    "cifremote173",
				"lease_id":        "rga_abc",
				"project_slug":    "cpuhub",
				"ssh_public_key":  "ssh-ed25519 AAAAC3Nza test",
				"ssh_fingerprint": "SHA256:WPCxJrRkmGNwCmWbrKLyDnU8IKM83kVthizWReKSD2s",
				"targets_json":    `[{"id":"forgejo_ssh","label":"Forgejo · Git por SSH","gateway_host":"10.62.91.2","gateway_port":2222}]`,
				"expires_at":      json.Number("1797820174"),
			},
			{
				"gateway_user":    "cifremote002",
				"lease_id":        nil,
				"project_slug":    nil,
				"ssh_public_key":  "ssh-ed25519 BBBB",
				"ssh_fingerprint": nil,
				"targets_json":    "[]",
				"expires_at":      nil,
			},
		},
	}
	got := string(MarshalFeed(feed))
	want := `{"fetched_at":1797819374,"leases":[` +
		`{"gateway_user":"cifremote173","lease_id":"rga_abc","project_slug":"cpuhub",` +
		`"ssh_public_key":"ssh-ed25519 AAAAC3Nza test",` +
		`"ssh_fingerprint":"SHA256:WPCxJrRkmGNwCmWbrKLyDnU8IKM83kVthizWReKSD2s",` +
		`"targets_json":"[{\"id\":\"forgejo_ssh\",\"label\":\"Forgejo \u00b7 Git por SSH\",\"gateway_host\":\"10.62.91.2\",\"gateway_port\":2222}]",` +
		`"expires_at":1797820174},` +
		`{"gateway_user":"cifremote002","lease_id":null,"project_slug":null,` +
		`"ssh_public_key":"ssh-ed25519 BBBB","ssh_fingerprint":null,` +
		`"targets_json":"[]","expires_at":null}` +
		`]}` + "\n"
	if got != want {
		t.Fatalf("marshal mismatch:\n got: %s\nwant: %s", got, want)
	}
	// Empty leases golden.
	if got, want := string(MarshalFeed(&Feed{FetchedAt: 123})), "{\"fetched_at\":123,\"leases\":[]}\n"; got != want {
		t.Fatalf("empty = %q, want %q", got, want)
	}
	// The output must round-trip through encoding/json.
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
}
