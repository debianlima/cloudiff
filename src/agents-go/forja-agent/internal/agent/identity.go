package agent

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/identity"
	"cloudiff.local/agents/forja-agent/internal/state"
)

// IdentityLookup answers POST /identity/lookup.
func (s *Service) IdentityLookup(ctx context.Context, payload map[string]any) (int, any) {
	query := strings.TrimSpace(str(payload["q"]))
	kind := identity.NormalizeKind(str(payload["type"]))
	if !identity.ValidQuery(query) {
		return http.StatusOK, map[string]any{"ok": true, "query": query, "type": kind, "items": []any{}}
	}
	if s.dir == nil {
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "identity_lookup_unavailable"}
	}
	result, err := s.dir.Lookup(ctx, query, kind)
	if err != nil || !result.OK {
		code := result.Error
		if code == "" {
			code = "authentik_lookup_failed"
		}
		body := map[string]any{"ok": false, "error": code}
		if result.ErrorType != "" {
			body["error_type"] = result.ErrorType
		}
		return http.StatusBadGateway, body
	}
	return http.StatusOK, result
}

// MembershipReconcile answers POST /project/membership/reconcile.
func (s *Service) MembershipReconcile(ctx context.Context, payload map[string]any) (int, any) {
	slug := strings.ToLower(strings.TrimSpace(firstValue(payload, "project", "project_slug", "slug")))
	if !domain.ValidSlug(slug) {
		return http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "invalid_project"}
	}
	doc, _, loadErr := s.store.Load(slug)
	if loadErr != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", loadErr)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	access := mapOf(payload["access"])
	forgejoDoc := mapOf(doc["forgejo"])
	owner := strings.ToLower(firstNonEmpty(
		getString(access, "owner"),
		getString(payload, "owner_user"),
		getString(doc, "owner_user"),
		getString(doc, "forgejo_owner"),
		getString(forgejoDoc, "owner"),
	))
	repo := firstNonEmpty(getString(payload, "repo"), getString(forgejoDoc, "repo"), domain.RepoName(slug, s.cfg.Forgejo.Prefix))
	owner, repo = splitRepo(repo, owner)
	if owner == "" {
		return http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "repo_owner_missing"}
	}

	desired := map[string]struct{}{}
	ignoredGroups := []string{}
	for _, item := range sliceOf(access["acl"]) {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(str(entry["type"])))
		subject := strings.ToLower(strings.TrimSpace(str(entry["subject"])))
		switch {
		case kind == "user" && subject != "" && subject != owner:
			desired[subject] = struct{}{}
		case kind == "group" && subject != "":
			ignoredGroups = append(ignoredGroups, subject)
		}
	}
	previous := map[string]struct{}{}
	for _, item := range sliceOf(doc["managed_collaborators"]) {
		if value := strings.ToLower(strings.TrimSpace(str(item))); value != "" {
			previous[value] = struct{}{}
		}
	}
	if strings.TrimSpace(s.cfg.Forgejo.URL) == "" || strings.TrimSpace(s.cfg.Forgejo.Token) == "" {
		return http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "forgejo_credentials_missing"}
	}

	added := []string{}
	existing := []string{}
	removed := []string{}
	pendingUsers := []any{}
	errorsList := []any{}

	for _, username := range sortedSet(desired) {
		stateResult := s.ensureForgejoUser(ctx, username)
		if stateResult.pending {
			pendingUsers = append(pendingUsers, map[string]any{
				"username": username, "reason": truncate(stateResult.reason, 80),
			})
			continue
		}
		if !stateResult.ok {
			errorsList = append(errorsList, map[string]any{
				"username": username, "operation": "ensure_user", "status": 422,
				"detail": map[string]any{"error": stateResult.errCode},
			})
			continue
		}
		status, err := s.collab.Collaborator(ctx, owner, repo, username)
		if err == nil && (status == http.StatusNoContent || status == http.StatusOK) {
			existing = append(existing, username)
			continue
		}
		status, err = s.collab.AddCollaborator(ctx, owner, repo, username, "write")
		if err == nil && (status == http.StatusNoContent || status == http.StatusOK || status == http.StatusCreated) {
			added = append(added, username)
			continue
		}
		errorsList = append(errorsList, map[string]any{
			"username": username, "operation": "add", "status": status,
			"detail": upstreamDetail(status, nil, err),
		})
	}

	for _, username := range sortedSet(previous) {
		if _, keep := desired[username]; keep {
			continue
		}
		status, err := s.collab.RemoveCollaborator(ctx, owner, repo, username)
		if err == nil && (status == http.StatusNoContent || status == http.StatusOK || status == http.StatusNotFound) {
			removed = append(removed, username)
			continue
		}
		errorsList = append(errorsList, map[string]any{
			"username": username, "operation": "remove", "status": status,
			"detail": upstreamDetail(status, nil, err),
		})
	}

	ok := len(errorsList) == 0
	if ok {
		managed := append(append([]string{}, existing...), added...)
		sort.Strings(managed)
		doc["project_slug"] = slug
		doc["owner_user"] = owner
		doc["forgejo_owner"] = owner
		doc["managed_collaborators"] = toAny(managed)
		doc["membership_reconciled_at"] = domain.Now()
		if _, err := s.store.Save(slug, doc); err != nil {
			s.log.WarnContext(ctx, "save project failed", "project_slug", slug, "error", err)
		}
	}
	result := map[string]any{
		"ok": ok, "pending": len(pendingUsers) > 0, "project": slug, "repo": owner + "/" + repo,
		"owner": owner, "desired_users": toAny(sortedSet(desired)), "added": toAny(added),
		"existing": toAny(existing), "removed": toAny(removed), "pending_users": pendingUsers,
		"ignored_groups": toAny(ignoredGroups), "errors": errorsList,
	}
	if ok {
		return http.StatusOK, result
	}
	return http.StatusUnprocessableEntity, result
}

type userState struct {
	ok      bool
	pending bool
	reason  string
	errCode string
}

// ensureForgejoUser reproduces ensure_forgejo_user_from_authentik.
func (s *Service) ensureForgejoUser(ctx context.Context, username string) userState {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return userState{errCode: "username_missing"}
	}
	if strings.TrimSpace(s.cfg.Forgejo.URL) == "" || strings.TrimSpace(s.cfg.Forgejo.Token) == "" {
		return userState{errCode: "forgejo_credentials_missing"}
	}
	user, status, err := s.repos.UserExists(ctx, username)
	if err == nil && status == http.StatusOK {
		if strings.ToLower(user.Login) == username {
			return userState{ok: true}
		}
		return userState{ok: true, pending: true, reason: "username_redirect_conflict"}
	}
	if err == nil && status != http.StatusNotFound {
		return userState{errCode: "forgejo_user_lookup_failed"}
	}
	if err != nil {
		return userState{errCode: "forgejo_user_lookup_failed"}
	}

	if s.dir == nil {
		return userState{errCode: "identity_lookup_failed"}
	}
	ident, lookupErr := s.dir.Lookup(ctx, username, "user")
	if lookupErr != nil || !ident.OK {
		return userState{errCode: "identity_lookup_failed"}
	}
	exact := make([]identity.Item, 0, 1)
	for _, item := range ident.Items {
		if strings.ToLower(item.Principal) == username || strings.ToLower(item.Username) == username {
			exact = append(exact, item)
		}
	}
	if len(exact) == 0 {
		return userState{ok: true, pending: true, reason: "identity_not_found"}
	}
	if len(exact) > 1 {
		return userState{ok: true, pending: true, reason: "identity_not_unique"}
	}
	row := exact[0]
	directoryEmail := strings.ToLower(firstNonEmpty(row.Email, row.Mail))
	fullName := strings.TrimSpace(firstNonEmpty(row.FullName, username))
	createEmail := username + "@pending.cloudif.invalid"
	if directoryEmail != "" {
		sameEmail, lookupSameErr := s.sameEmailUsers(ctx, directoryEmail)
		if lookupSameErr != nil || !sameEmail.ok {
			return userState{errCode: "identity_email_lookup_failed"}
		}
		if len(sameEmail.users) == 1 && sameEmail.users[0] == username {
			logins, forgejoErr := s.forgejoEmailLogins(ctx, directoryEmail)
			if forgejoErr != nil || !logins.ok {
				return userState{errCode: "forgejo_email_lookup_failed"}
			}
			for _, login := range logins.logins {
				if login != username {
					return userState{ok: true, pending: true, reason: "forgejo_email_conflict"}
				}
			}
			createEmail = directoryEmail
		} else {
		}
	}

	if s.provisioner == nil {
		return userState{errCode: "forgejo_user_create_unavailable"}
	}
	if createErr := s.provisioner.CreateUser(ctx, username, createEmail, fullName); createErr != nil {
		verify, verifyStatus, verifyErr := s.repos.UserExists(ctx, username)
		if verifyErr == nil && verifyStatus == http.StatusOK {
			if strings.ToLower(verify.Login) != username {
				return userState{ok: true, pending: true, reason: "username_redirect_conflict"}
			}
			return userState{ok: true}
		}
		return userState{errCode: "forgejo_user_create_failed"}
	}
	verify, verifyStatus, verifyErr := s.repos.UserExists(ctx, username)
	if verifyErr == nil && verifyStatus == http.StatusOK && strings.ToLower(verify.Login) != username {
		return userState{ok: true, pending: true, reason: "username_redirect_conflict"}
	}
	if verifyErr != nil || verifyStatus != http.StatusOK {
		return userState{errCode: "forgejo_user_create_failed"}
	}
	return userState{ok: true}
}

type emailUsers struct {
	ok    bool
	users []string
}

func (s *Service) sameEmailUsers(ctx context.Context, email string) (emailUsers, error) {
	if email == "" {
		return emailUsers{ok: true, users: []string{}}, nil
	}
	ident, err := s.dir.Lookup(ctx, email, "user")
	if err != nil || !ident.OK {
		return emailUsers{ok: false}, err
	}
	users := []string{}
	for _, item := range ident.Items {
		candidate := strings.ToLower(firstNonEmpty(item.Email, item.Mail))
		username := strings.ToLower(firstNonEmpty(item.Principal, item.Username))
		if candidate == email && username != "" {
			users = append(users, username)
		}
	}
	sort.Strings(users)
	return emailUsers{ok: true, users: uniqueSorted(users)}, nil
}

type emailLogins struct {
	ok     bool
	logins []string
}

func (s *Service) forgejoEmailLogins(ctx context.Context, email string) (emailLogins, error) {
	if email == "" {
		return emailLogins{ok: true, logins: []string{}}, nil
	}
	users, status, err := s.collab.SearchUsers(ctx, email, 50)
	if err != nil || status != http.StatusOK {
		return emailLogins{ok: false}, err
	}
	logins := []string{}
	for _, user := range users {
		if strings.ToLower(user.Email) == email && user.Login != "" {
			logins = append(logins, strings.ToLower(user.Login))
		}
	}
	sort.Strings(logins)
	return emailLogins{ok: true, logins: uniqueSorted(logins)}, nil
}

func sortedSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func uniqueSorted(values []string) []string {
	out := make([]string, 0, len(values))
	var last string
	for _, value := range values {
		if value == last {
			continue
		}
		out = append(out, value)
		last = value
	}
	return out
}

func toAny(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}
