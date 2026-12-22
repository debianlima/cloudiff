// Package forgejo is the HTTP client for the Forgejo REST API used by the
// forja-agent: organisations, repositories, hooks, contents, releases, pull
// requests, branches and collaborators.
//
// The client never holds credentials in code: the token comes from
// configuration and is sent exactly the way the Python agent sends it,
// "Authorization: token <token>". Transport errors and HTTP statuses are
// reported separately so the service layer can map them to the legacy status
// codes (404 for a missing object, 502 for an unreachable upstream).
package forgejo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config configures the client.
type Config struct {
	BaseURL   string
	Token     string
	UserAgent string
	Timeout   time.Duration
	HTTP      *http.Client
}

// Client talks to one Forgejo instance.
type Client struct {
	base      string
	token     string
	userAgent string
	http      *http.Client
}

// New returns a client. A trailing slash on base is ignored.
func New(cfg Config) *Client {
	base := strings.TrimRight(cfg.BaseURL, "/")
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: cfg.Timeout}
	}
	ua := cfg.UserAgent
	if ua == "" {
		ua = "CloudIF-Forja-Agent/4.0"
	}
	return &Client{base: base, token: cfg.Token, userAgent: ua, http: httpClient}
}

// Configured reports whether both URL and token are present. The legacy agent
// answers "FORGEJO_URL vazio." / "FORGEJO_TOKEN vazio." in this situation.
func (c *Client) Configured() bool { return c != nil && c.base != "" && c.token != "" }

// Base exposes the API root (without /api/v1).
func (c *Client) Base() string { return c.base }

// Response is a decoded Forgejo response.
type Response struct {
	Status int
	Body   any
}

// Do performs one API call. path is relative to /api/v1 and must start with a
// slash. A transport failure returns Status 0 and a non-nil error, matching
// the {"ok": false, "status": 0, "error": ...} shape of http_json().
//
// GET requests are retried twice on transport errors and on 429/5xx. The
// legacy agent had no retry; ADR-0001 requires one and only the read paths
// are retried, so no side effect can be duplicated.
func (c *Client) Do(ctx context.Context, method, path string, payload any) (Response, error) {
	attempts := 1
	if method == http.MethodGet || method == http.MethodHead {
		attempts = 3
	}
	var resp Response
	var err error
	for attempt := 1; ; attempt++ {
		resp, err = c.once(ctx, method, path, payload)
		if attempt >= attempts {
			return resp, err
		}
		if err == nil && !retryableStatus(resp.Status) {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return resp, ctx.Err()
		case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
		}
	}
}

func retryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (c *Client) once(ctx context.Context, method, path string, payload any) (Response, error) {
	if c.base == "" {
		return Response{Status: 0}, fmt.Errorf("forgejo: FORGEJO_URL empty")
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return Response{Status: 0}, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v1"+path, body)
	if err != nil {
		return Response{Status: 0}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Response{Status: 0}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return Response{Status: resp.StatusCode}, err
	}
	var decoded any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			decoded = map[string]any{"raw": string(raw)}
		}
	} else {
		decoded = map[string]any{}
	}
	return Response{Status: resp.StatusCode, Body: decoded}, nil
}

// Archive opens the tarball for a ref. The caller must close the body. The
// response is returned as-is so the agent can stream it, compute the digest
// and enforce its own size ceiling.
func (c *Client) Archive(ctx context.Context, owner, repo, ref string) (*http.Response, error) {
	if c.base == "" {
		return nil, fmt.Errorf("forgejo: FORGEJO_URL empty")
	}
	target := c.base + "/api/v1/repos/" + escape(owner) + "/" + escape(repo) + "/archive/" + url.PathEscape(ref) + ".tar.gz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/gzip")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "cloudif-forja-agent/archive")
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	return c.http.Do(req)
}

// Repo is the subset of a Forgejo repository the agent uses.
type Repo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	HTMLURL       string `json:"html_url"`
	DefaultBranch string `json:"default_branch"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// User is the subset of a Forgejo user the agent uses.
type User struct {
	Login    string `json:"login"`
	Email    string `json:"email"`
	FullName string `json:"full_name"`
}

// Hook is a repository webhook.
type Hook struct {
	ID     int64          `json:"id"`
	Type   string         `json:"type"`
	Config map[string]any `json:"config"`
}

// ContentEntry is one entry of a directory listing.
type ContentEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

// File is the result of a contents read.
type File struct {
	Exists  bool
	Status  int
	SHA     string
	Content string
	// Bytes is the decoded payload before any UTF-8 replacement, which the
	// release migration bundle hashes and re-encodes.
	Bytes []byte
}

// Release is a Forgejo release.
type Release struct {
	ID      int64  `json:"id"`
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	Draft   bool   `json:"draft"`
}

// Ref is the head or base of a pull request.
type Ref struct {
	Ref   string `json:"ref"`
	Label string `json:"label"`
	SHA   string `json:"sha"`
}

// Pull is a Forgejo pull request. Mergeable is a pointer because the API
// answers null while it is still computing mergeability.
type Pull struct {
	Number              int    `json:"number"`
	Title               string `json:"title"`
	State               string `json:"state"`
	Draft               bool   `json:"draft"`
	Merged              bool   `json:"merged"`
	Mergeable           *bool  `json:"mergeable"`
	HasConflictingFiles bool   `json:"has_conflicting_files"`
	MergedAt            string `json:"merged_at"`
	MergeCommitSHA      string `json:"merge_commit_sha"`
	CreatedAt           string `json:"created_at"`
	UpdatedAt           string `json:"updated_at"`
	HTMLURL             string `json:"html_url"`
	User                *User  `json:"user"`
	Head                Ref    `json:"head"`
	Base                Ref    `json:"base"`
}

// CreateRepoInput is the payload used to create a repository.
type CreateRepoInput struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Private       bool   `json:"private"`
	AutoInit      bool   `json:"auto_init"`
	DefaultBranch string `json:"default_branch"`
}

// HookInput is the payload used to create or update a webhook.
type HookInput struct {
	Type   string         `json:"type"`
	Config map[string]any `json:"config"`
	Events []string       `json:"events"`
	Active bool           `json:"active"`
}

// ReleaseInput is the payload used to create a release.
type ReleaseInput struct {
	TagName         string `json:"tag_name"`
	TargetCommitish string `json:"target_commitish,omitempty"`
	Name            string `json:"name"`
	Body            string `json:"body"`
	Draft           bool   `json:"draft"`
	Prerelease      bool   `json:"prerelease"`
}

// ReleaseUpdate is the payload used to finalize a release.
type ReleaseUpdate struct {
	TagName    string `json:"tag_name"`
	Name       string `json:"name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Body       string `json:"body,omitempty"`
}

// Version probes /version.
func (c *Client) Version(ctx context.Context) (map[string]any, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		return nil, resp.Status, err
	}
	if body, ok := resp.Body.(map[string]any); ok {
		return body, resp.Status, nil
	}
	return map[string]any{"raw": resp.Body}, resp.Status, nil
}

// OrgExists reports whether the organisation exists (200) or not (404).
func (c *Client) OrgExists(ctx context.Context, owner string) (bool, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/orgs/"+escape(owner), nil)
	return resp.Status == http.StatusOK, resp.Status, err
}

// CreateOrg creates an organisation with the legacy fixed metadata.
func (c *Client) CreateOrg(ctx context.Context, owner string) (int, error) {
	resp, err := c.Do(ctx, http.MethodPost, "/orgs", map[string]any{
		"username":    owner,
		"full_name":   "CloudIF",
		"description": "Projetos CloudIF",
		"visibility":  "private",
	})
	return resp.Status, err
}

// UserExists fetches a user. A 404 means the login does not exist.
func (c *Client) UserExists(ctx context.Context, login string) (User, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/users/"+escape(login), nil)
	if err != nil || resp.Status != http.StatusOK {
		return User{}, resp.Status, err
	}
	return decodeUser(resp.Body), resp.Status, nil
}

// Repo fetches a repository.
func (c *Client) Repo(ctx context.Context, owner, repo string) (Repo, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo), nil)
	if err != nil || resp.Status != http.StatusOK {
		return Repo{}, resp.Status, err
	}
	return decodeRepo(resp.Body), resp.Status, nil
}

// CreateUserRepo creates a repository in a personal namespace through the
// admin endpoint, as ensure_forgejo_repo does for owner_kind=user.
func (c *Client) CreateUserRepo(ctx context.Context, owner string, in CreateRepoInput) (Repo, int, error) {
	return c.createRepo(ctx, "/admin/users/"+escape(owner)+"/repos", in)
}

// CreateOrgRepo creates a repository in an organisation.
func (c *Client) CreateOrgRepo(ctx context.Context, owner string, in CreateRepoInput) (Repo, int, error) {
	return c.createRepo(ctx, "/orgs/"+escape(owner)+"/repos", in)
}

// CreateOwnRepo creates a repository in the token owner's namespace.
func (c *Client) CreateOwnRepo(ctx context.Context, in CreateRepoInput) (Repo, int, error) {
	return c.createRepo(ctx, "/user/repos", in)
}

func (c *Client) createRepo(ctx context.Context, path string, in CreateRepoInput) (Repo, int, error) {
	resp, err := c.Do(ctx, http.MethodPost, path, in)
	if err != nil {
		return Repo{}, resp.Status, err
	}
	return decodeRepo(resp.Body), resp.Status, nil
}

// RenameRepo renames a repository, used to repair the duplicated prefix.
func (c *Client) RenameRepo(ctx context.Context, owner, repo, newName string) (int, error) {
	resp, err := c.Do(ctx, http.MethodPatch, "/repos/"+escape(owner)+"/"+escape(repo), map[string]any{"name": newName})
	return resp.Status, err
}

// UpdateDefaultBranch points the repository default branch at an existing
// branch. The bundle import uses it to park the old head on a backup branch
// before rewriting the target branch (the Python v122 flow PATCHed the repo
// with {"default_branch": ...} at the same points).
func (c *Client) UpdateDefaultBranch(ctx context.Context, owner, repo, branch string) (int, error) {
	resp, err := c.Do(ctx, http.MethodPatch, "/repos/"+escape(owner)+"/"+escape(repo), map[string]any{"default_branch": branch})
	return resp.Status, err
}

// DeleteRepo removes a repository. The project rollback route uses it to
// reproduce the v117 DELETE.
func (c *Client) DeleteRepo(ctx context.Context, owner, repo string) (int, error) {
	resp, err := c.Do(ctx, http.MethodDelete, "/repos/"+escape(owner)+"/"+escape(repo), nil)
	return resp.Status, err
}

// ListHooks returns the repository hooks.
func (c *Client) ListHooks(ctx context.Context, owner, repo string) ([]Hook, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/hooks", nil)
	if err != nil || resp.Status != http.StatusOK {
		return nil, resp.Status, err
	}
	items, _ := resp.Body.([]any)
	out := make([]Hook, 0, len(items))
	for _, item := range items {
		raw, _ := item.(map[string]any)
		hook := Hook{}
		if v, ok := raw["id"].(float64); ok {
			hook.ID = int64(v)
		}
		hook.Type, _ = raw["type"].(string)
		hook.Config, _ = raw["config"].(map[string]any)
		out = append(out, hook)
	}
	return out, resp.Status, nil
}

// CreateHook creates a webhook.
func (c *Client) CreateHook(ctx context.Context, owner, repo string, in HookInput) (Hook, int, error) {
	return c.hook(ctx, http.MethodPost, "/repos/"+escape(owner)+"/"+escape(repo)+"/hooks", in)
}

// UpdateHook patches a webhook.
func (c *Client) UpdateHook(ctx context.Context, owner, repo string, id int64, in HookInput) (Hook, int, error) {
	return c.hook(ctx, http.MethodPatch, "/repos/"+escape(owner)+"/"+escape(repo)+"/hooks/"+strconv.FormatInt(id, 10), in)
}

func (c *Client) hook(ctx context.Context, method, path string, in HookInput) (Hook, int, error) {
	resp, err := c.Do(ctx, method, path, in)
	if err != nil || (resp.Status != http.StatusOK && resp.Status != http.StatusCreated) {
		return Hook{}, resp.Status, err
	}
	raw, _ := resp.Body.(map[string]any)
	hook := Hook{Type: in.Type, Config: in.Config}
	if v, ok := raw["id"].(float64); ok {
		hook.ID = int64(v)
	}
	return hook, resp.Status, nil
}

// CommitExists checks a commit through /git/commits/{ref} with the legacy
// fallback to /commits/{ref}.
func (c *Client) CommitExists(ctx context.Context, owner, repo, ref string) (int, error) {
	path := "/repos/" + escape(owner) + "/" + escape(repo) + "/git/commits/" + escape(ref)
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return resp.Status, err
	}
	if resp.Status == http.StatusOK {
		return resp.Status, nil
	}
	resp, err = c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/commits/"+escape(ref), nil)
	return resp.Status, err
}

// Dir lists a directory under a ref. The legacy code treats a 404 as "no
// migrations directory" and any other status as a failure.
func (c *Client) Dir(ctx context.Context, owner, repo, path, ref string) ([]ContentEntry, int, error) {
	query := url.Values{}
	query.Set("ref", ref)
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/contents/"+escapePath(path)+"?"+query.Encode(), nil)
	if err != nil || resp.Status != http.StatusOK {
		return nil, resp.Status, err
	}
	items, ok := resp.Body.([]any)
	if !ok {
		return nil, resp.Status, fmt.Errorf("forgejo: contents is not a directory listing")
	}
	out := make([]ContentEntry, 0, len(items))
	for _, item := range items {
		raw, _ := item.(map[string]any)
		entry := ContentEntry{}
		entry.Name, _ = raw["name"].(string)
		entry.Path, _ = raw["path"].(string)
		entry.Type, _ = raw["type"].(string)
		entry.URL, _ = raw["url"].(string)
		out = append(out, entry)
	}
	return out, resp.Status, nil
}

// File reads a file's content. A 404 is reported as Exists=false with no
// error; other statuses are reported as Status with no error so the caller can
// decide whether to return 502.
func (c *Client) File(ctx context.Context, owner, repo, path, ref string) (File, int, error) {
	query := url.Values{}
	query.Set("ref", ref)
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/contents/"+escapePath(path)+"?"+query.Encode(), nil)
	if err != nil {
		return File{Status: resp.Status}, resp.Status, err
	}
	switch resp.Status {
	case http.StatusNotFound:
		return File{Exists: false, Status: resp.Status}, resp.Status, nil
	case http.StatusOK:
	default:
		return File{Exists: false, Status: resp.Status}, resp.Status, nil
	}
	raw, ok := resp.Body.(map[string]any)
	if !ok {
		return File{Exists: false, Status: resp.Status}, resp.Status, fmt.Errorf("forgejo: contents is not a file")
	}
	content := ""
	var rawBytes []byte
	if encoding, _ := raw["encoding"].(string); encoding == "" || encoding == "base64" {
		encoded, _ := raw["content"].(string)
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(encoded, "\n", ""))
		if err == nil {
			rawBytes = decoded
			content = string(decoded)
		}
	} else {
		content, _ = raw["content"].(string)
		rawBytes = []byte(content)
	}
	sha, _ := raw["sha"].(string)
	return File{Exists: true, Status: resp.Status, SHA: sha, Content: content, Bytes: rawBytes}, resp.Status, nil
}

// PutFile creates or updates a file through the contents API.
func (c *Client) PutFile(ctx context.Context, owner, repo, path, branch, content, message, sha string) (map[string]any, int, error) {
	return c.PutFileBytes(ctx, owner, repo, path, branch, []byte(content), message, sha)
}

// CreateFile creates a new file with POST, which is what Forgejo expects for
// a path that does not exist yet. The legacy v120 override learned the same
// distinction: POST without sha creates, PUT with sha updates.
func (c *Client) CreateFile(ctx context.Context, owner, repo, path, branch string, content []byte, message string) (map[string]any, int, error) {
	payload := map[string]any{
		"branch":  branch,
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
	}
	return c.writeFile(ctx, http.MethodPost, owner, repo, path, payload)
}

// PutFileBytes is PutFile for binary payloads.
func (c *Client) PutFileBytes(ctx context.Context, owner, repo, path, branch string, content []byte, message, sha string) (map[string]any, int, error) {
	payload := map[string]any{
		"branch":  branch,
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
	}
	if sha != "" {
		payload["sha"] = sha
	}
	return c.writeFile(ctx, http.MethodPut, owner, repo, path, payload)
}

// DeleteFile removes a file through the contents API.
func (c *Client) DeleteFile(ctx context.Context, owner, repo, path, branch, message, sha string) (map[string]any, int, error) {
	payload := map[string]any{"branch": branch, "message": message, "sha": sha}
	return c.writeFile(ctx, http.MethodDelete, owner, repo, path, payload)
}

func (c *Client) writeFile(ctx context.Context, method, owner, repo, path string, payload map[string]any) (map[string]any, int, error) {
	resp, err := c.Do(ctx, method, "/repos/"+escape(owner)+"/"+escape(repo)+"/contents/"+escapePath(path), payload)
	body, _ := resp.Body.(map[string]any)
	if body == nil {
		body = map[string]any{}
	}
	return body, resp.Status, err
}

// ReleaseByTag fetches a release by tag.
func (c *Client) ReleaseByTag(ctx context.Context, owner, repo, tag string) (Release, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/releases/tags/"+escape(tag), nil)
	if err != nil || resp.Status != http.StatusOK {
		return Release{}, resp.Status, err
	}
	return decodeRelease(resp.Body), resp.Status, nil
}

// CreateRelease creates a draft release.
func (c *Client) CreateRelease(ctx context.Context, owner, repo string, in ReleaseInput) (Release, int, error) {
	resp, err := c.Do(ctx, http.MethodPost, "/repos/"+escape(owner)+"/"+escape(repo)+"/releases", in)
	if err != nil {
		return Release{}, resp.Status, err
	}
	return decodeRelease(resp.Body), resp.Status, nil
}

// UpdateRelease finalizes a release.
func (c *Client) UpdateRelease(ctx context.Context, owner, repo string, id int64, in ReleaseUpdate) (Release, int, error) {
	resp, err := c.Do(ctx, http.MethodPatch, "/repos/"+escape(owner)+"/"+escape(repo)+"/releases/"+strconv.FormatInt(id, 10), in)
	if err != nil {
		return Release{}, resp.Status, err
	}
	return decodeRelease(resp.Body), resp.Status, nil
}

// ListPulls lists pull requests.
func (c *Client) ListPulls(ctx context.Context, owner, repo, state string, limit int) ([]Pull, int, error) {
	query := url.Values{}
	query.Set("state", state)
	query.Set("limit", strconv.Itoa(limit))
	query.Set("page", "1")
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/pulls?"+query.Encode(), nil)
	if err != nil || resp.Status != http.StatusOK {
		return nil, resp.Status, err
	}
	items, _ := resp.Body.([]any)
	out := make([]Pull, 0, len(items))
	for _, item := range items {
		if raw, ok := item.(map[string]any); ok {
			out = append(out, decodePull(raw))
		}
	}
	return out, resp.Status, nil
}

// CreatePull opens a pull request.
func (c *Client) CreatePull(ctx context.Context, owner, repo, base, head, title, body string, draft bool) (Pull, int, error) {
	resp, err := c.Do(ctx, http.MethodPost, "/repos/"+escape(owner)+"/"+escape(repo)+"/pulls", map[string]any{
		"base": base, "head": head, "title": title, "body": body, "draft": draft,
	})
	if err != nil {
		return Pull{}, resp.Status, err
	}
	raw, _ := resp.Body.(map[string]any)
	return decodePull(raw), resp.Status, nil
}

// Pull fetches one pull request.
func (c *Client) Pull(ctx context.Context, owner, repo string, number int) (Pull, int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/pulls/"+strconv.Itoa(number), nil)
	if err != nil || resp.Status != http.StatusOK {
		return Pull{}, resp.Status, err
	}
	raw, _ := resp.Body.(map[string]any)
	return decodePull(raw), resp.Status, nil
}

// UpdatePull patches a pull request (title, state).
func (c *Client) UpdatePull(ctx context.Context, owner, repo string, number int, payload map[string]any) (Pull, int, error) {
	resp, err := c.Do(ctx, http.MethodPatch, "/repos/"+escape(owner)+"/"+escape(repo)+"/pulls/"+strconv.Itoa(number), payload)
	if err != nil || resp.Status != http.StatusOK {
		return Pull{}, resp.Status, err
	}
	raw, _ := resp.Body.(map[string]any)
	return decodePull(raw), resp.Status, nil
}

// MergePull merges a pull request.
func (c *Client) MergePull(ctx context.Context, owner, repo string, number int, payload map[string]any) (int, error) {
	resp, err := c.Do(ctx, http.MethodPost, "/repos/"+escape(owner)+"/"+escape(repo)+"/pulls/"+strconv.Itoa(number)+"/merge", payload)
	return resp.Status, err
}

// MergeStatus reports 204 when the pull request is merged.
func (c *Client) MergeStatus(ctx context.Context, owner, repo string, number int) (int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/pulls/"+strconv.Itoa(number)+"/merge", nil)
	return resp.Status, err
}

// Branch reports the status of a branch lookup (404 means absent).
func (c *Client) Branch(ctx context.Context, owner, repo, branch string) (int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/branches/"+escape(branch), nil)
	return resp.Status, err
}

// CreateBranch branches off an existing branch.
func (c *Client) CreateBranch(ctx context.Context, owner, repo, newName, oldName string) (int, error) {
	resp, err := c.Do(ctx, http.MethodPost, "/repos/"+escape(owner)+"/"+escape(repo)+"/branches", map[string]any{
		"new_branch_name": newName,
		"old_branch_name": oldName,
	})
	return resp.Status, err
}

// DeleteBranch removes a branch.
func (c *Client) DeleteBranch(ctx context.Context, owner, repo, branch string) (int, error) {
	resp, err := c.Do(ctx, http.MethodDelete, "/repos/"+escape(owner)+"/"+escape(repo)+"/branches/"+escape(branch), nil)
	return resp.Status, err
}

// Collaborator reports the status of a collaborator lookup.
func (c *Client) Collaborator(ctx context.Context, owner, repo, login string) (int, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/repos/"+escape(owner)+"/"+escape(repo)+"/collaborators/"+escape(login), nil)
	return resp.Status, err
}

// AddCollaborator grants write permission.
func (c *Client) AddCollaborator(ctx context.Context, owner, repo, login, permission string) (int, error) {
	resp, err := c.Do(ctx, http.MethodPut, "/repos/"+escape(owner)+"/"+escape(repo)+"/collaborators/"+escape(login), map[string]any{"permission": permission})
	return resp.Status, err
}

// RemoveCollaborator revokes access.
func (c *Client) RemoveCollaborator(ctx context.Context, owner, repo, login string) (int, error) {
	resp, err := c.Do(ctx, http.MethodDelete, "/repos/"+escape(owner)+"/"+escape(repo)+"/collaborators/"+escape(login), nil)
	return resp.Status, err
}

// SearchUsers queries /users/search and returns the raw matches.
func (c *Client) SearchUsers(ctx context.Context, query string, limit int) ([]User, int, error) {
	values := url.Values{}
	values.Set("q", query)
	values.Set("limit", strconv.Itoa(limit))
	resp, err := c.Do(ctx, http.MethodGet, "/users/search?"+values.Encode(), nil)
	if err != nil || resp.Status != http.StatusOK {
		return nil, resp.Status, err
	}
	body, _ := resp.Body.(map[string]any)
	items, _ := body["data"].([]any)
	out := make([]User, 0, len(items))
	for _, item := range items {
		if raw, ok := item.(map[string]any); ok {
			out = append(out, decodeUser(raw))
		}
	}
	return out, resp.Status, nil
}

func decodeRepo(body any) Repo {
	raw, _ := body.(map[string]any)
	out := Repo{}
	if raw == nil {
		return out
	}
	if v, ok := raw["id"].(float64); ok {
		out.ID = int64(v)
	}
	out.Name, _ = raw["name"].(string)
	out.FullName, _ = raw["full_name"].(string)
	out.HTMLURL, _ = raw["html_url"].(string)
	out.DefaultBranch, _ = raw["default_branch"].(string)
	if owner, ok := raw["owner"].(map[string]any); ok {
		out.Owner.Login, _ = owner["login"].(string)
	}
	return out
}

func decodeUser(body any) User {
	raw, _ := body.(map[string]any)
	out := User{}
	if raw == nil {
		return out
	}
	out.Login, _ = raw["login"].(string)
	out.Email, _ = raw["email"].(string)
	out.FullName, _ = raw["full_name"].(string)
	return out
}

func decodeRelease(body any) Release {
	raw, _ := body.(map[string]any)
	out := Release{}
	if raw == nil {
		return out
	}
	if v, ok := raw["id"].(float64); ok {
		out.ID = int64(v)
	}
	out.TagName, _ = raw["tag_name"].(string)
	out.Name, _ = raw["name"].(string)
	out.HTMLURL, _ = raw["html_url"].(string)
	out.Draft, _ = raw["draft"].(bool)
	return out
}

func decodePull(raw map[string]any) Pull {
	out := Pull{}
	if raw == nil {
		return out
	}
	if v, ok := raw["number"].(float64); ok {
		out.Number = int(v)
	}
	out.Title, _ = raw["title"].(string)
	out.State, _ = raw["state"].(string)
	out.Draft, _ = raw["draft"].(bool)
	out.Merged, _ = raw["merged"].(bool)
	if v, ok := raw["mergeable"].(bool); ok {
		out.Mergeable = &v
	}
	out.HasConflictingFiles, _ = raw["has_conflicting_files"].(bool)
	out.MergedAt, _ = raw["merged_at"].(string)
	out.MergeCommitSHA, _ = raw["merge_commit_sha"].(string)
	out.CreatedAt, _ = raw["created_at"].(string)
	out.UpdatedAt, _ = raw["updated_at"].(string)
	out.HTMLURL, _ = raw["html_url"].(string)
	if user, ok := raw["user"].(map[string]any); ok {
		u := decodeUser(user)
		out.User = &u
	}
	if head, ok := raw["head"].(map[string]any); ok {
		out.Head.Ref, _ = head["ref"].(string)
		out.Head.Label, _ = head["label"].(string)
		out.Head.SHA, _ = head["sha"].(string)
	}
	if base, ok := raw["base"].(map[string]any); ok {
		out.Base.Ref, _ = base["ref"].(string)
		out.Base.Label, _ = base["label"].(string)
		out.Base.SHA, _ = base["sha"].(string)
	}
	return out
}

func escape(value string) string { return url.PathEscape(value) }

// escapePath escapes each path segment but keeps the slashes, matching
// urllib.parse.quote(path, safe="/").
func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
