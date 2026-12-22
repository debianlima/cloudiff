package forgejo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := New(Config{BaseURL: server.URL + "/", Token: "secret-token", Timeout: 5 * time.Second})
	return client, server
}

func TestRequestsCarryLegacyHeaders(t *testing.T) {
	var gotAuth, gotAccept, gotAgent, gotPath, gotMethod string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotAgent = r.Header.Get("User-Agent")
		gotPath = r.URL.Path
		gotMethod = r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"15.0.0"}`))
	})
	body, status, err := client.Version(context.Background())
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if body["version"] != "15.0.0" {
		t.Fatalf("body = %v", body)
	}
	if gotAuth != "token secret-token" {
		t.Fatalf("authorization = %q (legacy uses 'token <token>')", gotAuth)
	}
	if gotAccept != "application/json" {
		t.Fatalf("accept = %q", gotAccept)
	}
	if gotAgent != "CloudIF-Forja-Agent/4.0" {
		t.Fatalf("user agent = %q", gotAgent)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/version" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
}

func TestRepoAndHookFlow(t *testing.T) {
	var calls []string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/cloudif/cloudif-projeto":
			_, _ = w.Write([]byte(`{"id":1,"name":"cloudif-projeto","full_name":"cloudif/cloudif-projeto","html_url":"https://git/cloudif/cloudif-projeto"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/hooks"):
			var payload map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &payload)
			if payload["type"] != "forgejo" {
				t.Errorf("hook type = %v", payload["type"])
			}
			config, _ := payload["config"].(map[string]any)
			if config["content_type"] != "json" {
				t.Errorf("hook config = %v", config)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":42}`))
		default:
			http.NotFound(w, r)
		}
	})
	repo, status, err := client.Repo(context.Background(), "cloudif", "cloudif-projeto")
	if err != nil || status != http.StatusOK || repo.Name != "cloudif-projeto" {
		t.Fatalf("repo=%+v status=%d err=%v", repo, status, err)
	}
	hook, status, err := client.CreateHook(context.Background(), "cloudif", "cloudif-projeto", HookInput{
		Type: "forgejo", Config: map[string]any{"url": "http://127.0.0.1:18095/webhook/forgejo/projeto", "content_type": "json", "secret": "s"},
		Events: []string{"push"}, Active: true,
	})
	if err != nil || status != http.StatusCreated || hook.ID != 42 {
		t.Fatalf("hook=%+v status=%d err=%v", hook, status, err)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestRepoNotFoundIsNotAnError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	_, status, err := client.Repo(context.Background(), "cloudif", "ausente")
	if err != nil {
		t.Fatalf("404 must not be a transport error: %v", err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("status = %d", status)
	}
}

func TestFileDecodesBase64WithNewlines(t *testing.T) {
	content := base64.StdEncoding.EncodeToString([]byte("linha 1\nlinha 2\n"))
	withNewlines := content[:10] + "\n" + content[10:]
	escaped := strings.ReplaceAll(withNewlines, "\n", `\n`)
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.RawQuery, "ref=main") {
			t.Errorf("query = %q", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"sha":"abc","encoding":"base64","content":"` + escaped + `"}`))
	})
	file, status, err := client.File(context.Background(), "cloudif", "repo", "site/index.html", "main")
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if !file.Exists || file.SHA != "abc" {
		t.Fatalf("file = %+v", file)
	}
	if file.Content != "linha 1\nlinha 2\n" || string(file.Bytes) != file.Content {
		t.Fatalf("content = %q bytes = %q", file.Content, string(file.Bytes))
	}
}

func TestFileNotFound(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	file, status, err := client.File(context.Background(), "cloudif", "repo", "site/x.html", "main")
	if err != nil || status != http.StatusNotFound || file.Exists {
		t.Fatalf("file=%+v status=%d err=%v", file, status, err)
	}
}

func TestListPullsTriStateMergeable(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != "open" || r.URL.Query().Get("limit") != "20" || r.URL.Query().Get("page") != "1" {
			t.Errorf("query = %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`[
			{"number":1,"title":"a","state":"open","mergeable":true,"head":{"ref":"cloudif-proposal-x","label":"o:cloudif-proposal-x","sha":"aaa"},"base":{"ref":"main","sha":"bbb"},"user":{"login":"ana"}},
			{"number":2,"title":"b","state":"open","mergeable":null,"head":{"ref":"outra"},"base":{"ref":"main"}},
			{"number":3,"title":"c","state":"open","mergeable":false,"draft":true,"has_conflicting_files":true}
		]`))
	})
	pulls, status, err := client.ListPulls(context.Background(), "cloudif", "repo", "open", 20)
	if err != nil || status != http.StatusOK || len(pulls) != 3 {
		t.Fatalf("pulls=%d status=%d err=%v", len(pulls), status, err)
	}
	if pulls[0].Mergeable == nil || !*pulls[0].Mergeable {
		t.Fatalf("pull 1 mergeable = %v", pulls[0].Mergeable)
	}
	if pulls[1].Mergeable != nil {
		t.Fatalf("pull 2 mergeable must be null, got %v", *pulls[1].Mergeable)
	}
	if pulls[2].Mergeable == nil || *pulls[2].Mergeable {
		t.Fatalf("pull 3 mergeable = %v", pulls[2].Mergeable)
	}
	if pulls[0].User == nil || pulls[0].User.Login != "ana" {
		t.Fatalf("author = %+v", pulls[0].User)
	}
	if pulls[0].Head.Label != "o:cloudif-proposal-x" || pulls[0].Base.SHA != "bbb" {
		t.Fatalf("refs = %+v %+v", pulls[0].Head, pulls[0].Base)
	}
}

func TestCommitExistsFallsBack(t *testing.T) {
	var paths []string
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.Contains(r.URL.Path, "/git/commits/") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"sha":"abc"}`))
	})
	status, err := client.CommitExists(context.Background(), "cloudif", "repo", "abc1234")
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if len(paths) != 2 || !strings.Contains(paths[1], "/commits/abc1234") {
		t.Fatalf("paths = %v", paths)
	}
}

func TestTransportFailureReportsStatusZero(t *testing.T) {
	client := New(Config{BaseURL: "http://127.0.0.1:1", Token: "t", Timeout: 200 * time.Millisecond})
	_, status, err := client.Version(context.Background())
	if err == nil {
		t.Fatal("expected transport error")
	}
	if status != 0 {
		t.Fatalf("status = %d, want 0", status)
	}
}

func TestSearchUsersDecodesDataEnvelope(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "ana@example.test" || r.URL.Query().Get("limit") != "50" {
			t.Errorf("query = %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":[{"login":"ana","email":"ana@example.test"}]}`))
	})
	users, status, err := client.SearchUsers(context.Background(), "ana@example.test", 50)
	if err != nil || status != http.StatusOK || len(users) != 1 || users[0].Login != "ana" {
		t.Fatalf("users=%+v status=%d err=%v", users, status, err)
	}
}

func TestGetRetriesOnServiceUnavailable(t *testing.T) {
	attempts := 0
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"version":"15.0.0"}`))
	})
	body, status, err := client.Version(context.Background())
	if err != nil || status != http.StatusOK || body["version"] != "15.0.0" {
		t.Fatalf("body=%v status=%d err=%v", body, status, err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d", attempts)
	}
}

func TestPostIsNotRetried(t *testing.T) {
	attempts := 0
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := client.CreateOrg(context.Background(), "cloudif"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("POST must not be retried, attempts = %d", attempts)
	}
}

func TestPathEscaping(t *testing.T) {
	if got := escapePath("site/sub dir/a.html"); got != "site/sub%20dir/a.html" {
		t.Fatalf("escapePath = %q", got)
	}
	if got := escape("owner name"); got != "owner%20name" {
		t.Fatalf("escape = %q", got)
	}
}

func TestCreateFileUsesPostWithoutSHA(t *testing.T) {
	var method, path string
	var payload map[string]any
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"commit":{"sha":"c0ffee"}}`))
	})
	body, status, err := client.CreateFile(context.Background(), "cloudif", "cloudif-projeto", "site/index.html", "main", []byte("hello"), "msg")
	if err != nil || status != http.StatusCreated {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if method != http.MethodPost || path != "/api/v1/repos/cloudif/cloudif-projeto/contents/site/index.html" {
		t.Fatalf("request = %s %s", method, path)
	}
	if payload["branch"] != "main" || payload["message"] != "msg" {
		t.Fatalf("payload = %v", payload)
	}
	if payload["content"] != base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatalf("content = %v", payload["content"])
	}
	if _, hasSHA := payload["sha"]; hasSHA {
		t.Fatalf("create must not send sha: %v", payload)
	}
	if fileCommitSHATest(body) != "c0ffee" {
		t.Fatalf("body = %v", body)
	}
}

func TestUpdateDefaultBranchPatchesRepo(t *testing.T) {
	var method, path string
	var payload map[string]any
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		_, _ = w.Write([]byte(`{"default_branch":"cloudif-import-backup-x"}`))
	})
	status, err := client.UpdateDefaultBranch(context.Background(), "cloudif", "cloudif-projeto", "cloudif-import-backup-x")
	if err != nil || status != http.StatusOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if method != http.MethodPatch || path != "/api/v1/repos/cloudif/cloudif-projeto" {
		t.Fatalf("request = %s %s", method, path)
	}
	if payload["default_branch"] != "cloudif-import-backup-x" {
		t.Fatalf("payload = %v", payload)
	}
}

// fileCommitSHATest reads the commit sha out of a contents write response.
func fileCommitSHATest(body map[string]any) string {
	commit, _ := body["commit"].(map[string]any)
	sha, _ := commit["sha"].(string)
	return sha
}
