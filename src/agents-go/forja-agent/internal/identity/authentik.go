package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// REST queries the Authentik core API instead of shelling into the container.
//
// The legacy agent ran a Django ORM query through
// `docker exec authentik-server-1 ak shell -c ...`. That requires the docker
// socket, which conflicts with the hardened unit (ProtectSystem=strict,
// no docker group), so the cutover needs an out-of-process path. Authentik
// exposes the same records under /api/v3/core/{users,groups}/ with a service
// account token:
//
//	GET /api/v3/core/users/?search=<q>&is_active=true&page_size=50
//	GET /api/v3/core/groups/?search=<q>&page_size=50
//
// Field mapping matches the ak shell script exactly:
//
//	principal/username <- username
//	full_name          <- name (fallback username)
//	mail/email         <- email (empty string when unset)
//	groups             <- groups_obj[].name, or a UUID lookup as a fallback
//
// Search semantics are delegated to Authentik's `search` filter, which covers
// username, name, e-mail, uid and attributes. The Django query only covered
// username/name/email, so the REST adapter can return a superset; this is
// recorded as a declared difference in CONTRACT.md and must be confirmed by
// the lab replay before cutover.
type REST struct {
	base      string
	token     string
	userAgent string
	http      *http.Client

	mu       sync.Mutex
	groupAt  time.Time
	groupMap map[string]string
}

// RESTConfig configures the adapter.
type RESTConfig struct {
	BaseURL   string
	Token     string
	UserAgent string
	Timeout   time.Duration
	HTTP      *http.Client
}

// NewREST returns an adapter. A missing URL or token is not a startup error:
// the route answers 502 authentik_lookup_failed, like an unreachable ak shell.
func NewREST(cfg RESTConfig) *REST {
	client := cfg.HTTP
	if client == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 20 * time.Second
		}
		client = &http.Client{Timeout: timeout}
	}
	ua := cfg.UserAgent
	if ua == "" {
		ua = "CloudIF-Forja-Agent/4.0"
	}
	return &REST{base: strings.TrimRight(cfg.BaseURL, "/"), token: cfg.Token, userAgent: ua, http: client}
}

// Lookup implements Directory.
func (r *REST) Lookup(ctx context.Context, query, kind string) (Result, error) {
	kind = NormalizeKind(kind)
	empty := Result{OK: true, Query: query, Type: kind, Items: []Item{}}
	if !ValidQuery(query) {
		return empty, nil
	}
	if r.base == "" || r.token == "" {
		return Result{OK: false, Error: "authentik_lookup_failed", ErrorType: "not_configured"},
			fmt.Errorf("identity: FORJA_AUTHENTIK_URL/FORJA_AUTHENTIK_TOKEN ausentes")
	}
	items := []Item{}
	if kind == "all" || kind == "user" {
		users, err := r.users(ctx, query)
		if err != nil {
			return Result{OK: false, Error: "authentik_lookup_failed", ErrorType: errorType(err)}, err
		}
		items = append(items, users...)
	}
	if kind == "all" || kind == "group" {
		groups, err := r.groups(ctx, query)
		if err != nil {
			return Result{OK: false, Error: "authentik_lookup_failed", ErrorType: errorType(err)}, err
		}
		items = append(items, groups...)
	}
	exposed := false
	return Result{OK: true, Query: query, Type: kind, Items: items, SecretsExposed: &exposed}, nil
}

type restError struct {
	code string
	err  error
}

func (e restError) Error() string { return e.code + ": " + e.err.Error() }
func (e restError) Unwrap() error { return e.err }

func errorType(err error) string {
	if typed, ok := err.(restError); ok {
		return typed.code
	}
	return "transport"
}

func (r *REST) users(ctx context.Context, query string) ([]Item, error) {
	values := url.Values{}
	values.Set("search", query)
	values.Set("is_active", "true")
	values.Set("page_size", "50")
	var page struct {
		Results []map[string]any `json:"results"`
	}
	if err := r.get(ctx, "/api/v3/core/users/?"+values.Encode(), &page); err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(page.Results))
	for _, row := range page.Results {
		username := strings.TrimSpace(stringField(row, "username"))
		if username == "" {
			continue
		}
		name := strings.TrimSpace(stringField(row, "name"))
		if name == "" {
			name = username
		}
		email := strings.TrimSpace(stringField(row, "email"))
		groups := r.groupNames(ctx, row)
		items = append(items, Item{
			Type:      "user",
			Principal: username,
			Username:  username,
			Label:     username,
			FullName:  name,
			Mail:      email,
			Email:     email,
			Groups:    groups,
			Source:    "authentik",
		})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Username < items[j].Username })
	return items, nil
}

func (r *REST) groups(ctx context.Context, query string) ([]Item, error) {
	values := url.Values{}
	values.Set("search", query)
	values.Set("page_size", "50")
	var page struct {
		Results []map[string]any `json:"results"`
	}
	if err := r.get(ctx, "/api/v3/core/groups/?"+values.Encode(), &page); err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(page.Results))
	for _, row := range page.Results {
		name := strings.TrimSpace(stringField(row, "name"))
		if name == "" {
			continue
		}
		items = append(items, Item{
			Type: "group", Principal: name, Label: name, FullName: name,
			Mail: "", Email: "", Groups: []string{}, Source: "authentik",
		})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Principal < items[j].Principal })
	return items, nil
}

// groupNames prefers groups_obj (names already embedded by Authentik) and
// falls back to resolving UUID references through a cached group listing.
func (r *REST) groupNames(ctx context.Context, row map[string]any) []string {
	names := []string{}
	seen := map[string]struct{}{}
	if raw, ok := row["groups_obj"].([]any); ok {
		for _, entry := range raw {
			if object, ok := entry.(map[string]any); ok {
				if name := strings.TrimSpace(stringField(object, "name")); name != "" {
					if _, dup := seen[name]; !dup {
						seen[name] = struct{}{}
						names = append(names, name)
					}
				}
			}
		}
	}
	if len(names) == 0 {
		if raw, ok := row["groups"].([]any); ok {
			lookup := r.groupDirectory(ctx)
			for _, entry := range raw {
				var name string
				switch value := entry.(type) {
				case string:
					ref := strings.TrimSpace(value)
					if ref == "" {
						continue
					}
					name = ref
					if resolved, ok := lookup[ref]; ok && resolved != "" {
						name = resolved
					}
				case map[string]any:
					name = strings.TrimSpace(stringField(value, "name"))
				}
				if name == "" {
					continue
				}
				if _, dup := seen[name]; !dup {
					seen[name] = struct{}{}
					names = append(names, name)
				}
			}
		}
	}
	sort.Strings(names)
	return names
}

// groupDirectory maps group UUID to name, cached for a minute. A failure is
// not fatal: group references are then returned as-is, which still matches
// the ak shell output shape.
func (r *REST) groupDirectory(ctx context.Context) map[string]string {
	r.mu.Lock()
	if time.Since(r.groupAt) < time.Minute && r.groupMap != nil {
		cached := r.groupMap
		r.mu.Unlock()
		return cached
	}
	r.mu.Unlock()

	values := url.Values{}
	values.Set("page_size", "200")
	var page struct {
		Results []map[string]any `json:"results"`
	}
	mapping := map[string]string{}
	if err := r.get(ctx, "/api/v3/core/groups/?"+values.Encode(), &page); err == nil {
		for _, row := range page.Results {
			pk := strings.TrimSpace(stringField(row, "pk"))
			name := strings.TrimSpace(stringField(row, "name"))
			if pk != "" && name != "" {
				mapping[pk] = name
			}
		}
	}
	r.mu.Lock()
	r.groupAt = time.Now()
	r.groupMap = mapping
	r.mu.Unlock()
	return mapping
}

func (r *REST) get(ctx context.Context, path string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+path, nil)
	if err != nil {
		return restError{code: "request", err: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", r.userAgent)
	req.Header.Set("Authorization", "Bearer "+r.token)
	resp, err := r.http.Do(req)
	if err != nil {
		return restError{code: "transport", err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return restError{code: "transport", err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return restError{code: "http_" + strconv.Itoa(resp.StatusCode), err: fmt.Errorf("authentik: status %d", resp.StatusCode)}
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return restError{code: "invalid_response", err: err}
	}
	return nil
}

func stringField(row map[string]any, key string) string {
	switch value := row[key].(type) {
	case string:
		return value
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case json.Number:
		return value.String()
	default:
		return ""
	}
}
