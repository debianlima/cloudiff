package forgejo

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Contents reads one file at a commit:
// GET /api/v1/repos/{owner}/{repo}/contents/{path}?ref={ref}.
//
// It is the read-only call used by /komodo/stack/rollback-filecontents
// (legacy v53c_get_compose_at_commit). The legacy handler allowed 40s per
// attempt; the same bound is kept here. A missing token is reported as
// token_not_configured, matching the branch helpers.
func (c *Client) Contents(ctx context.Context, owner, repo, path, ref string) OpResult {
	p := "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/contents/" + url.PathEscape(path) + "?ref=" + url.QueryEscape(ref)
	return c.callFor(ctx, http.MethodGet, p, nil, 40*time.Second, "contents")
}
