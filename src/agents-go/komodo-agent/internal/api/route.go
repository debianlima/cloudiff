package api

import (
	"net/http"
	"strings"
	"time"
)

// Route is one entry in the frozen dispatch catalog. The same catalog drives
// routing, authorization, /agent/routes and the STATUS.md coverage test.
type Route struct {
	Name         string
	Method       string
	Path         string
	Prefix       bool
	MatchPath    func(string) bool
	Auth         AuthClass
	DeferredAuth bool
	ReadOnly     bool
	Implemented  bool
	Reason       string
	LegacyRef    string
	Timeout      time.Duration
	Handler      http.HandlerFunc
}

func (r Route) matches(method, path string) bool {
	if r.Method != method {
		return false
	}
	if r.MatchPath != nil {
		return r.MatchPath(path)
	}
	if r.Prefix {
		return strings.HasPrefix(path, r.Path)
	}
	return path == r.Path
}

func prefixMatch(prefix string) func(string) bool {
	return func(path string) bool { return strings.HasPrefix(path, prefix) }
}

// aliasRoute derives a catalog entry from a canonical route. The alias shares
// the canonical handler, auth class, timeout and implementation flag; only its
// identity (name/path/legacy reference) differs. This keeps every legacy alias
// on the same code path as its canonical route by construction.
func aliasRoute(base Route, name, path, legacyRef string) Route {
	base.Name = name
	base.Path = path
	base.LegacyRef = legacyRef
	return base
}

// buildRoutes assembles the full legacy route catalog. Unimplemented entries
// get an explicit 501 handler; they never fall through to a success envelope.
func (s *Server) buildRoutes() []Route {
	// Canonical route definitions; legacy aliases derive from them with
	// aliasRoute so handler, auth class, timeout and implementation flag cannot
	// drift between a route and its aliases.
	ensureRoute := Route{Name: "project_ensure", Method: http.MethodPost, Path: "/komodo/project/ensure", Auth: AuthAgent, Implemented: true,
		Handler: s.handleProjectEnsure, Timeout: 300 * time.Second,
		LegacyRef: "cloudif-komodo-agent.py:550 ensure_project"}
	rollbackRoute := Route{Name: "project_rollback", Method: http.MethodPost, Path: "/komodo/project/rollback", Auth: AuthAgent, Implemented: true,
		Handler: s.handleProjectRollback, Timeout: 30 * time.Second,
		LegacyRef: "cloudif-komodo-agent.py:2367 cloudif_v117_komodo_project_rollback"}
	deployFullRoute := Route{Name: "project_deploy_full", Method: http.MethodPost, Path: "/komodo/project/deploy-full", Auth: AuthAgent, Implemented: true,
		Handler: s.handleDeployFull, Timeout: 1500 * time.Second,
		LegacyRef: "cloudif-komodo-agent.py:3342 cloudif_v132_project_deploy_full"}

	routes := []Route{
		// Liveness / observability.
		{Name: "root", Method: http.MethodGet, Path: "/", Auth: AuthPublic, ReadOnly: true, Implemented: true, Handler: s.handleHealthLegacy, Timeout: 5 * time.Second},
		{Name: "health_legacy", Method: http.MethodGet, Path: "/health", Auth: AuthPublic, ReadOnly: true, Implemented: true, Handler: s.handleHealthLegacy, Timeout: 5 * time.Second},
		{Name: "healthz", Method: http.MethodGet, Path: "/healthz", Auth: AuthPublic, ReadOnly: true, Implemented: true, Handler: s.handleHealthz, Timeout: 5 * time.Second},
		{Name: "readyz", Method: http.MethodGet, Path: "/readyz", Auth: AuthPublic, ReadOnly: true, Implemented: true, Handler: s.handleReadyz, Timeout: 10 * time.Second},
		{Name: "metrics", Method: http.MethodGet, Path: "/metrics", Auth: AuthPublic, ReadOnly: true, Implemented: true, Handler: s.handleMetrics, Timeout: 5 * time.Second},
		{Name: "agent_routes", Method: http.MethodGet, Path: "/agent/routes", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleAgentRoutes, Timeout: 5 * time.Second},

		// Komodo diagnostics.
		{Name: "auth_test", Method: http.MethodGet, Path: "/auth/test", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleAuthTest, Timeout: 20 * time.Second},
		{Name: "status", Method: http.MethodGet, Path: "/status", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleStatus, Timeout: 150 * time.Second},

		// Project status (v132 read-only shape).
		{Name: "project_status_get", Method: http.MethodGet, Path: "/komodo/project/status", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleProjectStatus, Timeout: 180 * time.Second},
		{Name: "project_status_post", Method: http.MethodPost, Path: "/komodo/project/status", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleProjectStatus, Timeout: 180 * time.Second},
		{Name: "komodo_status_get", Method: http.MethodGet, Path: "/komodo/status", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleProjectStatus, Timeout: 180 * time.Second},
		{Name: "komodo_status_post", Method: http.MethodPost, Path: "/komodo/status", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleProjectStatus, Timeout: 180 * time.Second},

		// Audit read and Git metadata.
		{Name: "deployments", Method: http.MethodGet, Path: "/komodo/deployments", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleDeployments, Timeout: 15 * time.Second},
		{Name: "project_commits", Method: http.MethodGet, Path: "/komodo/project/commits", Auth: AuthAgent, ReadOnly: true, Implemented: true, Handler: s.handleCommits, Timeout: 40 * time.Second},

		// Executor gateway: fully implemented, exact legacy allowlist.
		{Name: "executor_proxy_get", Method: http.MethodGet, Path: "/cloudif/executor/", Prefix: true, Auth: AuthExecutor, DeferredAuth: true, ReadOnly: true, Implemented: true, Timeout: -1, Handler: s.handleExecutorProxy},
		{Name: "executor_proxy_post", Method: http.MethodPost, Path: "/cloudif/executor/", Prefix: true, Auth: AuthExecutor, DeferredAuth: true, Implemented: true, Timeout: -1, Handler: s.handleExecutorProxy},
		{Name: "executor_proxy_delete", Method: http.MethodDelete, Path: "/cloudif/executor/", Prefix: true, Auth: AuthExecutor, DeferredAuth: true, Implemented: true, Timeout: -1, Handler: s.handleExecutorProxy},

		// Read-only route whose formatting is Docker-CLI specific.
		{Name: "containers_telemetry", Method: http.MethodGet, Path: "/komodo/containers/telemetry", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleContainerTelemetry, Timeout: 180 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:4853 cloudif_container_telemetry"},

		// Project lifecycle.
		ensureRoute,
		aliasRoute(ensureRoute, "project_ensure_alias", "/project/ensure", "cloudif-komodo-agent.py:5184 alias"),
		aliasRoute(ensureRoute, "komodo_ensure_alias", "/komodo/ensure", "cloudif-komodo-agent.py:5184 alias"),
		deployFullRoute,
		aliasRoute(deployFullRoute, "project_deploy_full_alias", "/komodo/project/deploy_full", "cloudif-komodo-agent.py:3342 alias"),
		aliasRoute(deployFullRoute, "komodo_deploy_full_alias", "/komodo/deploy-full", "cloudif-komodo-agent.py:3342 alias"),
		rollbackRoute,
		aliasRoute(rollbackRoute, "project_rollback_alias", "/project/rollback", "cloudif-komodo-agent.py:2367 alias"),
		aliasRoute(rollbackRoute, "komodo_rollback_alias", "/komodo/rollback", "cloudif-komodo-agent.py:2367 alias"),

		// Stack operations.
		{Name: "stack_pull", Method: http.MethodPost, Path: "/komodo/stack/pull", Auth: AuthAgent, Implemented: true,
			Handler: func(w http.ResponseWriter, r *http.Request) { s.handleStackActionV131(w, r, "pull") }, Timeout: 90 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3007 cloudif_v131_stack_action"},
		{Name: "stack_deploy", Method: http.MethodPost, Path: "/komodo/stack/deploy", Auth: AuthAgent, Implemented: true,
			Handler: func(w http.ResponseWriter, r *http.Request) { s.handleStackActionV131(w, r, "deploy") }, Timeout: 90 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3007 cloudif_v131_stack_action"},
		{Name: "stack_deploy_if_changed", Method: http.MethodPost, Path: "/komodo/stack/deploy-if-changed", Auth: AuthAgent, Implemented: true,
			Handler: s.handleStackAction("deploy-if-changed"), Timeout: 210 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:946 stack_action"},
		{Name: "stack_start", Method: http.MethodPost, Path: "/komodo/stack/start", Auth: AuthAgent, Implemented: true,
			Handler: s.handleStackAction("start"), Timeout: 210 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:946 stack_action"},
		{Name: "stack_stop", Method: http.MethodPost, Path: "/komodo/stack/stop", Auth: AuthAgent, Implemented: true,
			Handler: s.handleStackAction("stop"), Timeout: 210 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:946 stack_action"},
		{Name: "stack_restart", Method: http.MethodPost, Path: "/komodo/stack/restart", Auth: AuthAgent, Implemented: true,
			Handler: s.handleStackAction("restart"), Timeout: 210 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:946 stack_action"},
		{Name: "stack_destroy", Method: http.MethodPost, Path: "/komodo/stack/destroy", Auth: AuthAgent, Implemented: true,
			Handler: s.handleStackDestroy, Timeout: 600 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:946 stack_action destroy"},
		{Name: "stack_rollback", Method: http.MethodPost, Path: "/komodo/stack/rollback", Auth: AuthAgent, Implemented: true,
			Handler: s.handleStackAction("rollback"), Timeout: 30 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:946 stack_action rollback"},
		{Name: "stack_http_smoke", Method: http.MethodPost, Path: "/komodo/stack/http-smoke", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleStackHTTPSmoke, Timeout: 15 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3519 cloudif_stack_http_smoke"},
		{Name: "stack_rollback_commit", Method: http.MethodPost, Path: "/komodo/stack/rollback-commit", Prefix: true, Auth: AuthAgent, Implemented: true,
			Handler: s.handleRollbackCommit, Timeout: 300 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:1499 v51_handle_rollback_commit"},
		{Name: "stack_rollback_branch", Method: http.MethodPost, Path: "/komodo/stack/rollback-branch", Prefix: true, Auth: AuthAgent, Implemented: true,
			Handler: s.handleRollbackBranch, Timeout: 420 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:1840 v52_handle_rollback_branch"},
		{Name: "stack_rollback_filecontents", Method: http.MethodPost, Path: "/komodo/stack/rollback-filecontents", Prefix: true, Auth: AuthAgent, Implemented: true,
			Handler: s.handleRollbackFileContents, Timeout: 420 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:2059 v53c_handle_rollback_filecontents"},
		{Name: "stack_return_main", Method: http.MethodPost, Path: "/komodo/stack/return-main", Prefix: true, Auth: AuthAgent, Implemented: true,
			Handler: s.handleReturnMain, Timeout: 300 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:1867 v52_handle_return_main"},
		{Name: "stack_return_git_main", Method: http.MethodPost, Path: "/komodo/stack/return-git-main", Prefix: true, Auth: AuthAgent, Implemented: true,
			Handler: s.handleReturnGitMain, Timeout: 300 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:2177 v53c_handle_return_git_main"},

		// Project inspection (read-only but host/Docker specific).
		{Name: "project_runtime_inspect", Method: http.MethodPost, Path: "/komodo/project/runtime-inspect", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleProjectRuntimeInspect, Timeout: 240 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3691 cloudif_project_runtime_inspect"},
		{Name: "project_runtime_info", Method: http.MethodPost, Path: "/komodo/project/runtime-info", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleProjectRuntimeInfo, Timeout: 240 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3805 cloudif_project_runtime_info"},
		{Name: "project_audit", Method: http.MethodPost, Path: "/komodo/project/audit", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleProjectAudit, Timeout: 180 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3780 cloudif_project_audit"},
		{Name: "project_base_status", Method: http.MethodPost, Path: "/komodo/project/base/status", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleProjectBaseStatus, Timeout: 60 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:5398 _cloudif_project_base_status"},
		{Name: "project_base_ensure", Method: http.MethodPost, Path: "/komodo/project/base/ensure", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectBaseEnsure, Timeout: 2700 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:5418 _cloudif_project_base_ensure"},
		{Name: "project_base_snapshot", Method: http.MethodPost, Path: "/komodo/project/base/snapshot", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectBaseSnapshot, Timeout: 2700 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:5453 _cloudif_project_base_snapshot"},
		{Name: "project_preview_status", Method: http.MethodPost, Path: "/komodo/project/preview/status", Auth: AuthAgent, ReadOnly: true, Implemented: true,
			Handler: s.handleProjectPreviewStatus, Timeout: 60 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6169 cloudif_preview_request status"},
		{Name: "project_preview_ensure", Method: http.MethodPost, Path: "/komodo/project/preview/ensure", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectPreviewEnsure, Timeout: 2700 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6169 cloudif_preview_request ensure"},
		{Name: "project_preview_recreate", Method: http.MethodPost, Path: "/komodo/project/preview/recreate", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectPreviewRecreate, Timeout: 2700 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6169 cloudif_preview_request recreate"},
		{Name: "project_preview_terminal", Method: http.MethodPost, Path: "/komodo/project/preview/terminal", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectPreviewTerminal, Timeout: 120 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6269 cloudif_preview_terminal"},
		{Name: "project_preview_snapshot", Method: http.MethodPost, Path: "/komodo/project/preview/snapshot", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectPreviewSnapshot, Timeout: 420 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:4281 cloudif_preview_snapshot"},
		{Name: "project_stage_terminal", Method: http.MethodPost, Path: "/komodo/project/stage/terminal", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectStageTerminal, Timeout: 180 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6543 cloudif_stage_terminal"},
		{Name: "project_terminal_ensure", Method: http.MethodPost, Path: "/komodo/project/terminal/ensure", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectTerminalEnsure, Timeout: 240 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3979 cloudif_project_terminal_ensure"},
		{Name: "project_authz_sync", Method: http.MethodPost, Path: "/komodo/project/authz-sync", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectAuthzSync, Timeout: 120 * time.Second, LegacyRef: "cloudif-komodo-agent.py:5098 cloudif_project_authz_sync"},
		{Name: "project_membership_reconcile", Method: http.MethodPost, Path: "/komodo/project/membership/reconcile", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectMembershipReconcile, Timeout: 240 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6622 cloudif_project_membership_reconcile"},
		{Name: "project_repair", Method: http.MethodPost, Path: "/komodo/project/repair", Auth: AuthAgent, Implemented: true,
			Handler: s.handleProjectRepair, Timeout: 240 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:3784 cloudif_project_repair"},

		// Publication (own token, as today).
		{Name: "publication_deploy", Method: http.MethodPost, Path: "/komodo/publication/deploy", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationDeploy, Timeout: 1500 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:5614 cloudif_publication_deploy"},
		{Name: "publication_promote", Method: http.MethodPost, Path: "/komodo/publication/promote", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationPromote, Timeout: 180 * time.Second, LegacyRef: "cloudif-komodo-agent.py:5892 cloudif_publication_promote"},
		{Name: "publication_reject", Method: http.MethodPost, Path: "/komodo/publication/reject", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationReject, Timeout: 180 * time.Second, LegacyRef: "cloudif-komodo-agent.py:6523 cloudif_homologation_reject"},
		{Name: "publication_release", Method: http.MethodPost, Path: "/komodo/publication/release", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationRelease, Timeout: 900 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:6441 cloudif_publication_release"},
		{Name: "publication_release_status", Method: http.MethodPost, Path: "/komodo/publication/release/status", Auth: AuthPublication, ReadOnly: true, Implemented: true,
			Handler: s.handlePublicationReleaseStatus, Timeout: 60 * time.Second,
			LegacyRef: "cloudif-komodo-agent.py:4389 cloudif_publication_release_status"},
		{Name: "publication_release_prepare", Method: http.MethodPost, Path: "/komodo/publication/release/prepare", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationReleasePrepare, Timeout: 300 * time.Second, LegacyRef: "cloudif-komodo-agent.py:4471 cloudif_publication_release_prepare"},
		{Name: "publication_release_activate", Method: http.MethodPost, Path: "/komodo/publication/release/activate", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationReleaseActivate, Timeout: 300 * time.Second, LegacyRef: "cloudif-komodo-agent.py:6491 cloudif_publication_release_activate"},
		{Name: "publication_release_delete", Method: http.MethodPost, Path: "/komodo/publication/release/delete", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationReleaseDelete, Timeout: 120 * time.Second, LegacyRef: "cloudif-komodo-agent.py:4447 cloudif_publication_release_delete"},
		{Name: "publication_deactivate_legacy", Method: http.MethodPost, Path: "/komodo/publication/deactivate-legacy", Auth: AuthPublication, Implemented: true,
			Handler: s.handlePublicationDeactivateLegacy, Timeout: 150 * time.Second, LegacyRef: "cloudif-komodo-agent.py:4409 cloudif_publication_deactivate_legacy"},
	}

	// Legacy routes guarded by _cloudif_pub_auth (KOMODO_PUBLICATION_TOKEN).
	// They are not agent-token routes: the Portal and brokers already send the
	// publication token, and preserving that class keeps the 501/403 behaviour
	// identical during the shadow window.
	publicationAuth := map[string]bool{
		"containers_telemetry":         true,
		"stack_http_smoke":             true,
		"project_runtime_inspect":      true,
		"project_runtime_info":         true,
		"project_audit":                true,
		"project_base_status":          true,
		"project_base_ensure":          true,
		"project_base_snapshot":        true,
		"project_preview_status":       true,
		"project_preview_ensure":       true,
		"project_preview_recreate":     true,
		"project_preview_terminal":     true,
		"project_preview_snapshot":     true,
		"project_stage_terminal":       true,
		"project_terminal_ensure":      true,
		"project_authz_sync":           true,
		"project_membership_reconcile": true,
		"project_repair":               true,
	}

	for i := range routes {
		if publicationAuth[routes[i].Name] {
			routes[i].Auth = AuthPublication
		}
		if !routes[i].Implemented {
			route := routes[i]
			routes[i].Handler = func(w http.ResponseWriter, r *http.Request) {
				s.handleNotImplemented(w, r, route)
			}
		}
	}
	return routes
}
