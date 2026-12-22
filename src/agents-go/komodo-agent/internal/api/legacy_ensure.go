package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// This file ports ensure_project (550) and its aliases:
//
//	POST /komodo/project/ensure
//	POST /project/ensure
//	POST /komodo/ensure
//
// The legacy flow is preserved step by step: Komodo auth check, Forgejo repo
// normalization, repo/stack upsert with git_account injection, local clone
// origin reconcile, ACL helper, integration upsert, PROJECT_STATE snapshot and
// audit row. Every external effect goes through the Komodo client or hostcmd.

const (
	legacyForgejoBase       = "https://cloudiff.duckdns.org/git"
	legacyForgejoProvider   = "cloudiff.duckdns.org/git"
	legacyDefaultOwner      = "cloudif"
	legacyDefaultBranch     = "main"
	legacyAuthzStateDir     = "/var/lib/cloudif/komodo-project-authz"
	legacyProjectStateDir   = "/var/lib/cloudif/komodo-agent/projects"
	legacyDefaultGitAccount = "cloudif-bot"
)

type legacyRepoInfo struct {
	Owner       string
	RepoName    string
	RepoPath    string
	RepoURL     string
	Branch      string
	GitProvider string
}

func legacyGitAccount() string {
	if v := strings.TrimSpace(os.Getenv("KOMODO_GIT_ACCOUNT")); v != "" {
		return v
	}
	return legacyDefaultGitAccount
}

func legacyGitProvider() string {
	if v := strings.TrimSpace(os.Getenv("KOMODO_GIT_PROVIDER")); v != "" {
		return v
	}
	return legacyForgejoProvider
}

func parseLegacyRepo(repoURL, project string) legacyRepoInfo {
	slug := state.NormalizeProject(project)
	repoName := slug
	if !strings.HasPrefix(slug, "cloudif-") {
		repoName = "cloudif-" + slug
	}
	owner := legacyDefaultOwner
	branch := legacyDefaultBranch
	if clean := strings.TrimSpace(repoURL); clean != "" {
		clean = strings.TrimRight(clean, "/")
		cleanNoGit := strings.TrimSuffix(clean, ".git")
		parts := strings.Split(cleanNoGit, "/")
		if len(parts) >= 2 {
			repoName = parts[len(parts)-1]
			owner = parts[len(parts)-2]
		}
	}
	path := owner + "/" + repoName
	return legacyRepoInfo{
		Owner:       owner,
		RepoName:    repoName,
		RepoPath:    path,
		RepoURL:     legacyForgejoBase + "/" + path + ".git",
		Branch:      branch,
		GitProvider: legacyForgejoProvider,
	}
}

func (i legacyRepoInfo) mapValue() map[string]any {
	return map[string]any{
		"owner": i.Owner, "repo_name": i.RepoName, "repo_path": i.RepoPath,
		"repo_url": i.RepoURL, "branch": i.Branch, "git_provider": i.GitProvider,
	}
}

func repoItemPath(item map[string]any) string {
	repo := ""
	if cfg := mapField(item, "config"); cfg != nil {
		repo = strVal(cfg["repo"])
	}
	if repo == "" {
		if info := mapField(item, "info"); info != nil {
			repo = strVal(info["repo"])
		}
	}
	return strings.TrimSuffix(strings.TrimSpace(repo), ".git")
}

func (s *Server) legacyCreateOrUpdateRepo(ctx context.Context, info legacyRepoInfo, serverID string) (map[string]any, map[string]any) {
	reposRes := s.komodoCall(ctx, komodo.Read, "ListRepos", map[string]any{})
	items := decodeList(reposRes.Data)
	var exact, byName map[string]any
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if exact == nil && repoItemPath(item) == info.RepoPath {
			exact = item
		}
		if byName == nil && strVal(item["name"]) == info.RepoName {
			byName = item
		}
	}
	existing := exact
	if existing == nil {
		existing = byName
	}
	desired := map[string]any{
		"server_id": serverID, "repo": info.RepoPath, "branch": info.Branch,
		"git_provider": info.GitProvider, "git_https": true, "git_account": legacyGitAccount(),
	}
	if existing != nil {
		rid := legacyItemID(existing)
		attempts := []any{}
		for _, params := range []map[string]any{
			{"id": rid, "config": desired},
			{"repo": rid, "config": desired},
			{"id": rid, "name": info.RepoName, "config": desired},
		} {
			res := s.komodoCall(ctx, komodo.Write, "UpdateRepo", params)
			attempts = append(attempts, map[string]any{"params": params, "response": res})
			if res.OK {
				return existing, map[string]any{"updated": true, "attempts": attempts}
			}
		}
		return existing, map[string]any{"updated": false, "exists": true, "attempts": attempts}
	}
	attempts := []any{}
	for _, params := range []map[string]any{
		{"name": info.RepoName, "config": desired},
		{"name": info.RepoName, "server_id": serverID, "repo": info.RepoPath, "branch": info.Branch, "git_provider": info.GitProvider, "git_https": true, "git_account": legacyGitAccount()},
		{"name": info.RepoName, "config": map[string]any{"server_id": serverID, "repo": info.RepoPath, "branch": info.Branch, "git_provider": info.GitProvider, "git_account": legacyGitAccount()}},
		{"name": info.RepoName, "config": map[string]any{"server_id": serverID, "repo": info.RepoURL, "branch": info.Branch, "git_provider": info.GitProvider, "git_account": legacyGitAccount()}},
	} {
		res := s.komodoCall(ctx, komodo.Write, "CreateRepo", params)
		attempts = append(attempts, map[string]any{"params": params, "response": res})
		if res.OK {
			data, _ := decodeMap(res.Data)
			return data, map[string]any{"created": true, "attempts": attempts}
		}
	}
	return nil, map[string]any{"created": false, "attempts": attempts}
}

func (s *Server) legacyCreateOrUpdateStack(ctx context.Context, project string, info legacyRepoInfo, serverID, runtimeLayout string) (map[string]any, map[string]any) {
	stackName := "cloudif-" + state.NormalizeProject(project)
	composeFile := "docker-compose.yml"
	if runtimeLayout == "unified-v1" {
		composeFile = ".cloudif/docker-compose.yml"
	}
	stacksRes := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	var existing map[string]any
	for _, raw := range decodeList(stacksRes.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == stackName {
			existing = item
			break
		}
	}
	desired := map[string]any{
		"server_id": serverID, "repo": info.RepoPath, "branch": info.Branch,
		"git_provider": info.GitProvider, "git_https": true, "git_account": legacyGitAccount(),
		"file_paths": []any{composeFile}, "run_directory": ".", "webhook_enabled": true,
	}
	if existing != nil {
		sid := legacyItemID(existing)
		attempts := []any{}
		for _, params := range []map[string]any{
			{"id": sid, "config": desired},
			{"stack": sid, "config": desired},
			{"id": sid, "name": stackName, "config": desired},
		} {
			res := s.komodoCall(ctx, komodo.Write, "UpdateStack", params)
			attempts = append(attempts, map[string]any{"params": params, "response": res})
			if res.OK {
				return existing, map[string]any{"updated": true, "attempts": attempts}
			}
		}
		return existing, map[string]any{"updated": false, "exists": true, "attempts": attempts}
	}
	attempts := []any{}
	for _, params := range []map[string]any{
		{"name": stackName, "config": desired},
		{"name": stackName, "server_id": serverID, "repo": info.RepoPath, "branch": info.Branch, "git_provider": info.GitProvider, "git_https": true, "git_account": legacyGitAccount(), "file_paths": []any{composeFile}},
		{"name": stackName, "config": map[string]any{"server_id": serverID, "repo": info.RepoPath, "branch": info.Branch, "git_provider": info.GitProvider, "git_https": true, "git_account": legacyGitAccount(), "file_paths": []any{composeFile}, "run_directory": ".", "webhook_enabled": true}},
	} {
		res := s.komodoCall(ctx, komodo.Write, "CreateStack", params)
		attempts = append(attempts, map[string]any{"params": params, "response": res})
		if res.OK {
			data, _ := decodeMap(res.Data)
			return data, map[string]any{"created": true, "attempts": attempts}
		}
	}
	return nil, map[string]any{"created": false, "attempts": attempts}
}

func (s *Server) reconcileLocalRepoOrigin(ctx context.Context, project string, info legacyRepoInfo) map[string]any {
	base := s.projectStackDir(project)
	if fi, err := os.Stat(filepath.Join(base, ".git")); err != nil || !fi.IsDir() {
		return map[string]any{"ok": true, "changed": false, "reason": "clone_absent"}
	}
	fail := func(detail string) map[string]any {
		return map[string]any{
			"ok": false, "error": "local_repo_origin_reconcile_failed",
			"detail": clipRunes(detail, 500),
		}
	}
	failRun := func(res hostcmd.Result) map[string]any {
		detail := strings.TrimSpace(res.Text())
		if detail == "" && res.Err != nil {
			detail = res.Err.Error()
		}
		return fail(detail)
	}
	get := s.hostRun(ctx, "git", []string{"-C", base, "remote", "get-url", "origin"}, "", 20*time.Second)
	if !get.OK() {
		return failRun(get)
	}
	old := strings.TrimSpace(get.Stdout)
	idx := strings.Index(old, "://")
	if idx < 0 {
		return fail("origin url has no scheme: " + old)
	}
	scheme := old[:idx]
	rest := old[idx+3:]
	host := rest
	if slash := strings.Index(rest, "/"); slash >= 0 {
		host = rest[:slash]
	}
	wantPath := "/git/" + info.RepoPath + ".git"
	newURL := scheme + "://" + host + wantPath
	if old == newURL {
		return map[string]any{"ok": true, "changed": false, "origin_path": wantPath}
	}
	set := s.hostRun(ctx, "git", []string{"-C", base, "remote", "set-url", "origin", newURL}, "", 20*time.Second)
	if !set.OK() {
		return failRun(set)
	}
	fetch := s.hostRun(ctx, "git", []string{"-C", base, "fetch", "--quiet", "origin", "main"}, "", 90*time.Second)
	if !fetch.OK() {
		return failRun(fetch)
	}
	return map[string]any{"ok": true, "changed": true, "origin_path": wantPath}
}

func (s *Server) legacyProjectAccessPayload(payload map[string]any, project string) (string, []any, string) {
	access, accessIsMap := payload["access"].(map[string]any)
	if !accessIsMap {
		access = map[string]any{}
	}
	ownerRaw := access["owner"]
	if !pyTruthy(ownerRaw) {
		ownerRaw = payload["owner_user"]
	}
	if !pyTruthy(ownerRaw) {
		ownerRaw = payload["actor"]
	}
	owner := strings.ToLower(strings.TrimSpace(strVal(ownerRaw)))

	stateObj := map[string]any{}
	if raw, err := os.ReadFile(filepath.Join(s.authzStateDir, state.NormalizeProject(project)+".json")); err == nil {
		if err := json.Unmarshal(raw, &stateObj); err != nil {
			stateObj = map[string]any{}
		}
	}
	request := map[string]any{}
	if req, ok := stateObj["request"].(map[string]any); ok {
		request = req
	}
	previousOwner := strings.ToLower(strings.TrimSpace(strVal(request["owner"])))

	if accessIsMap {
		acl := []any{}
		if list, ok := access["acl"].([]any); ok {
			acl = append(acl, list...)
		}
		if owner == "" {
			owner = previousOwner
		}
		return owner, acl, "access"
	}

	legacyUsers, _ := payload["allow_users"].([]any)
	legacyGroups, _ := payload["allow_groups"].([]any)
	if len(legacyUsers) > 0 || len(legacyGroups) > 0 {
		if previousOwner != "" {
			owner = previousOwner
		}
		acl := []any{}
		seen := map[string]bool{}
		for _, pair := range []struct {
			kind   string
			values []any
		}{{"user", legacyUsers}, {"group", legacyGroups}} {
			for _, raw := range pair.values {
				subject := strings.TrimSpace(strVal(raw))
				if subject == "" {
					continue
				}
				key := pair.kind + "\x00" + strings.ToLower(subject)
				if seen[key] {
					continue
				}
				seen[key] = true
				acl = append(acl, map[string]any{"type": pair.kind, "subject": subject})
			}
		}
		return owner, acl, "legacy-allowlist"
	}

	if desired, ok := request["desired"].([]any); ok && len(desired) > 0 {
		preserved := []any{}
		seen := map[string]bool{}
		if previousOwner == "" {
			previousOwner = owner
		}
		for _, raw := range desired {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			kind := strings.ToLower(strings.TrimSpace(strVal(item["type"])))
			subject := strings.TrimSpace(strVal(item["subject"]))
			if (kind != "user" && kind != "group") || subject == "" {
				continue
			}
			if kind == "user" && previousOwner != "" && strings.EqualFold(subject, previousOwner) {
				continue
			}
			key := kind + "\x00" + strings.ToLower(subject)
			if seen[key] {
				continue
			}
			seen[key] = true
			preserved = append(preserved, map[string]any{"type": kind, "subject": subject})
		}
		outOwner := previousOwner
		if outOwner == "" {
			outOwner = owner
		}
		return outOwner, preserved, "preserved-state"
	}
	return owner, []any{}, "owner-only-initial"
}

func (s *Server) syncProjectAuthz(ctx context.Context, project, owner string, acl []any, stackID, repoID string, stackIDs []string, serverID string) map[string]any {
	ids := make([]any, 0, len(stackIDs))
	for _, id := range stackIDs {
		ids = append(ids, id)
	}
	if len(ids) == 0 && stackID != "" {
		ids = append(ids, stackID)
	}
	if acl == nil {
		acl = []any{}
	}
	payload := map[string]any{
		"project":   state.NormalizeProject(project),
		"owner":     strings.ToLower(strings.TrimSpace(owner)),
		"acl":       acl,
		"stack_id":  stackID,
		"stack_ids": ids,
		"repo_id":   repoID,
		"server_id": serverID,
	}
	raw, _ := json.Marshal(payload)
	res := s.hostRun(ctx, s.authzHelper, nil, string(raw), 90*time.Second)
	if res.ExitCode < 0 {
		detail := redactError(res.Err)
		if detail == "" {
			detail = strings.TrimSpace(res.Text())
		}
		return map[string]any{"ok": false, "error": "komodo_authz_sync_failed", "detail": clipRunes(detail, 500)}
	}
	result := map[string]any{}
	if res.Stdout != "" {
		lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
		last := strings.TrimSpace(lines[len(lines)-1])
		if err := json.Unmarshal([]byte(last), &result); err != nil {
			return map[string]any{"ok": false, "error": "komodo_authz_sync_failed", "detail": clipRunes(err.Error(), 500)}
		}
		if result == nil {
			result = map[string]any{}
		}
	}
	if res.ExitCode != 0 && res.ExitCode != 3 {
		okVal, present := result["ok"]
		if !present || okVal != false {
			detail := res.Stderr
			if detail == "" {
				detail = res.Stdout
			}
			if strings.TrimSpace(detail) == "" && res.Err != nil {
				detail = res.Err.Error()
			}
			return map[string]any{"ok": false, "error": "authz_helper_failed", "detail": clipTailRunes(strings.TrimSpace(detail), 500)}
		}
	}
	return result
}

func clipTailRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

func (s *Server) auditEnsure(ctx context.Context, project, tenant, actor, status, message, stackID, stackName, repoID, repoName string, payload, result map[string]any) {
	s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: tenant, Actor: actor, Action: "ensure", Status: status,
		Message: message, StackID: stackID, StackName: stackName, RepoID: repoID, RepoName: repoName,
	}, payload, result)
}

// handleProjectEnsure ports ensure_project (550); the three catalog entries
// (canonical + two aliases) share this handler.
func (s *Server) handleProjectEnsure(w http.ResponseWriter, r *http.Request) {
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	result := s.ensureProject(r.Context(), payload)
	status := http.StatusOK
	if okValue, _ := result["ok"].(bool); !okValue {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, result)
}

func (s *Server) ensureProject(ctx context.Context, payload map[string]any) map[string]any {
	project := state.NormalizeProject(pick(payload, "project", "slug", "name"))
	tenant := state.NormalizeProject(strVal(payload["tenant"]))
	actor := strVal(payload["actor"])
	if actor == "" {
		actor = "unknown"
	}
	repoURL := ""
	if pyTruthy(payload["repo_url"]) {
		repoURL = strVal(payload["repo_url"])
	}
	result := map[string]any{
		"ok": false, "project": project, "tenant": tenant, "actor": actor,
		"repo_url_original": repoURL, "time": legacyNow(), "actions": []any{},
	}

	auth := komodo.AuthResult{OK: false, Method: "none", Message: "KOMODO_API_KEY/KOMODO_API_SECRET ou token não configurados."}
	if s.komodo != nil {
		auth = s.komodo.CheckAuth(ctx)
	}
	result["auth"] = auth
	if !auth.OK {
		result["stage"] = "auth"
		result["message"] = "Falha na autenticação Komodo."
		s.auditEnsure(ctx, project, tenant, actor, "failed", "Falha na autenticação Komodo.", "", "", "", "", payload, result)
		return result
	}

	info := parseLegacyRepo(repoURL, project)
	result["forgejo"] = info.mapValue()

	servers := s.komodoCall(ctx, komodo.Read, "ListServers", map[string]any{})
	repos := s.komodoCall(ctx, komodo.Read, "ListRepos", map[string]any{})
	stacks := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	result["checks"] = map[string]any{
		"servers": map[string]any{"ok": servers.OK, "status": servers.Status, "count": countListField(servers.Data)},
		"repos":   map[string]any{"ok": repos.OK, "status": repos.Status, "count": countListField(repos.Data)},
		"stacks":  map[string]any{"ok": stacks.OK, "status": stacks.Status, "count": countListField(stacks.Data)},
	}

	serverItems := []any{}
	if servers.OK {
		serverItems = decodeList(servers.Data)
	}
	var server map[string]any
	for _, raw := range serverItems {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == "Local" {
			server = item
			break
		}
	}
	if server == nil && len(serverItems) > 0 {
		server, _ = serverItems[0].(map[string]any)
	}
	if len(server) == 0 {
		result["stage"] = "no_server"
		result["message"] = "Komodo API funcional, mas não há Server cadastrado."
		s.auditEnsure(ctx, project, tenant, actor, "failed", "Komodo API funcional, mas não há Server cadastrado.", "", "", "", "", payload, result)
		return result
	}
	serverID := legacyItemID(server)
	serverName := strVal(server["name"])
	if serverName == "" {
		serverName = "Local"
	}
	result["server"] = map[string]any{"id": serverID, "name": serverName, "state": server["state"]}
	result["runtime"] = map[string]any{
		"layout":                pyOrDefault(payload, "runtime_layout", "managed-root-v1"),
		"runtime_template":      pyOrDefault(payload, "runtime_template", "node22"),
		"php_version":           pyOrDefault(payload, "php_version", "8.3"),
		"infrastructure_in_git": false,
	}

	repo, repoAction := s.legacyCreateOrUpdateRepo(ctx, info, serverID)
	result["repo_action"] = repoAction
	origin := s.reconcileLocalRepoOrigin(ctx, project, info)
	result["local_repo_origin"] = origin
	failRepoMsg := "Não foi possível criar/atualizar Repo no Komodo."
	if len(repo) == 0 || !pyTruthy(origin["ok"]) {
		result["stage"] = "repo"
		result["message"] = failRepoMsg
		s.auditEnsure(ctx, project, tenant, actor, "failed", failRepoMsg, "", "", "", info.RepoName, payload, result)
		return result
	}

	runtimeLayout := strings.TrimSpace(strVal(payload["runtime_layout"]))
	if runtimeLayout == "" {
		runtimeLayout = "legacy"
	}
	stack, stackAction := s.legacyCreateOrUpdateStack(ctx, project, info, serverID, runtimeLayout)
	result["stack_action"] = stackAction
	failStackMsg := "Não foi possível criar/atualizar Stack no Komodo."
	if len(stack) == 0 {
		result["stage"] = "stack"
		result["message"] = failStackMsg
		s.auditEnsure(ctx, project, tenant, actor, "failed", failStackMsg, "", "", legacyItemID(repo), info.RepoName, payload, result)
		return result
	}
	stackID := legacyItemID(stack)
	repoID := legacyItemID(repo)
	stackName := strVal(stack["name"])
	if stackName == "" {
		stackName = "cloudif-" + project
	}
	accessOwner, accessACL, accessSource := s.legacyProjectAccessPayload(payload, project)
	tempIntegration := state.Integration{Project: project, StackID: stackID, RepoID: repoID, Tenant: tenant}
	stackIDs := s.relatedStackIDs(ctx, project, tempIntegration)
	owner := accessOwner
	if owner == "" {
		owner = actor
	}
	authz := s.syncProjectAuthz(ctx, project, owner, accessACL, stackID, repoID, stackIDs, serverID)
	result["authz"] = authz
	result["authz_access_source"] = accessSource
	if !pyTruthy(authz["ok"]) {
		failAuthzMsg := "Stack criada, mas as permissões do projeto não foram sincronizadas."
		result["stage"] = "authz"
		result["message"] = failAuthzMsg
		s.auditEnsure(ctx, project, tenant, actor, "failed", failAuthzMsg, stackID, stackName, repoID, info.RepoName, payload, result)
		return result
	}

	result["ok"] = true
	result["stage"] = "ready"
	result["message"] = "Projeto sincronizado no Komodo com Forgejo normalizado."
	result["repo"] = map[string]any{
		"id": repoID, "name": info.RepoName, "owner": info.Owner, "path": info.RepoPath, "url": info.RepoURL,
	}
	result["stack"] = map[string]any{"id": stackID, "name": stackName, "state": stack["state"]}

	writer, supported := s.store.(state.IntegrationBindingWriter)
	writeErr := error(nil)
	if !supported {
		writeErr = state.ErrUnsupported
	} else {
		writeErr = writer.UpsertIntegrationBinding(ctx, state.Integration{
			Project: project, Tenant: tenant, RepoName: info.RepoName, RepoURL: info.RepoURL,
			StackName: stackName, StackID: stackID, RepoID: repoID, ServerID: serverID,
			ServerName: serverName, Status: "ready", Message: "Projeto sincronizado no Komodo com Forgejo normalizado.",
			UpdatedAt: state.Now(),
		})
	}
	if writeErr != nil {
		result["ok"] = false
		result["stage"] = "integration"
		result["message"] = "Não foi possível gravar o vínculo do projeto no estado local."
		result["state_error"] = map[string]any{"mode": s.storeMode(), "class": state.Classify(writeErr), "detail": redactError(writeErr)}
		s.auditEnsure(ctx, project, tenant, actor, "failed", "Não foi possível gravar o vínculo do projeto no estado local.", stackID, stackName, repoID, info.RepoName, payload, result)
		return result
	}

	if s.projectStateDir != "" {
		if raw, err := marshalIndentNoEscape(result); err == nil {
			if err := os.MkdirAll(s.projectStateDir, 0o755); err == nil {
				if err := os.WriteFile(filepath.Join(s.projectStateDir, project+".json"), raw, 0o644); err != nil {
					s.log.Warn("project_state_write_failed", "project", project, "error", redactError(err))
				}
			}
		}
	}
	s.auditEnsure(ctx, project, tenant, actor, "ok", "Projeto sincronizado no Komodo com Forgejo normalizado.", stackID, stackName, repoID, info.RepoName, payload, result)
	return result
}
