package api

import (
	"context"
	"math"
	"net/http"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// /komodo/project/deploy-full (+ deploy_full, /komodo/deploy-full)
// Legacy: cloudif_v132_project_deploy_full at cloudif-komodo-agent.py:3342.
//
// The Komodo orchestration (PullRepo → CloneRepo → UpdateStack(reclone) →
// PullStack → DeployStack → polling) is ported. The legacy `force_rebuild=true`
// branch runs `docker compose build/up` on the host; this agent does not perform
// host Docker writes, so that branch answers an explicit 501 instead of
// pretending the rebuild happened.

const (
	deployFullMaxWaitSeconds = 900
	deployFullMaxPollSeconds = 30
)

func (s *Server) handleDeployFull(w http.ResponseWriter, r *http.Request) {
	if !s.komodoReady(w) {
		return
	}
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err != nil {
		writeBodyError(w, err)
		return
	}
	ctx := r.Context()
	project := v131Project(payload)
	if project == "" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("project/project_slug/slug obrigatório.", nil))
		return
	}

	deploy := pyBoolKey(payload, "deploy", true)
	forceReclone := pyBoolKey(payload, "force_reclone", false)
	forceClone := pyBoolKey(payload, "force_clone", true)
	forceRebuild := pyBoolKey(payload, "force_rebuild", false)
	noCache := pyBoolKey(payload, "no_cache", false)
	waitForCompletion := pyBoolKey(payload, "wait_for_completion", true)
	maxWait := intField(payload, "max_wait_seconds", 90)
	pollInterval := intField(payload, "poll_interval", 5)
	resetRecloneAfter := pyBoolKey(payload, "reset_reclone_after", false)

	if forceRebuild {
		s.metrics.Inc("cloudif_komodo_agent_not_implemented_total", map[string]string{"route": "project_deploy_full_local_rebuild"})
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":             false,
			"error":          "not_implemented",
			"route":          "/komodo/project/deploy-full",
			"method":         http.MethodPost,
			"implementation": "pending",
			"reason":         "local_rebuild_not_ported",
			"legacy_ref":     "cloudif-komodo-agent.py:3342 cloudif_v132_project_deploy_full force_rebuild path",
			"status_doc":     "STATUS.md#route-matrix",
			"detail":         "force_rebuild=true runs docker compose build/up on the host; this build does not perform host Docker writes. Retry with force_rebuild=false.",
		})
		return
	}

	repoIDIn := strings.TrimSpace(strVal(payload["repo_id"]))
	stackIDIn := strings.TrimSpace(strVal(payload["stack_id"]))

	repo, repoID, repoAttempts := s.v131Repo(ctx, repoIDIn, project)
	stack, stackID, stackAttempts := s.v131Stack(ctx, stackIDIn, project)
	before := v131Summary(repo, stack)

	if repoID == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":                   false,
			"error":                "repo Komodo não encontrado.",
			"project":              project,
			"repo_lookup_attempts": repoAttempts,
		})
		return
	}
	if stackID == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":                    false,
			"error":                 "stack Komodo não encontrada.",
			"project":               project,
			"stack_lookup_attempts": stackAttempts,
		})
		return
	}

	actions := []any{}
	call := func(kind komodo.Kind, op string, params map[string]any) komodo.Result {
		res := s.komodo.Call(ctx, kind, op, params)
		actions = append(actions, v131Envelope(res, kind, op, params))
		return res
	}
	abort := func() {
		writeJSON(w, http.StatusGatewayTimeout, errorEnvelope("timeout", map[string]any{
			"detail":   "request budget exhausted during deploy-full",
			"project":  project,
			"repo_id":  repoID,
			"stack_id": stackID,
			"actions":  actions,
		}))
	}

	call(komodo.Execute, "PullRepo", map[string]any{"repo": repoID})
	if !sleepSeconds(ctx, payload, "wait_after_repo_pull", 8) {
		abort()
		return
	}
	if forceClone {
		call(komodo.Execute, "CloneRepo", map[string]any{"repo": repoID})
		if !sleepSeconds(ctx, payload, "wait_after_repo_clone", 8) {
			abort()
			return
		}
	}

	repo, repoID, _ = s.v131Repo(ctx, repoID, project)
	stack, stackID, _ = s.v131Stack(ctx, stackID, project)

	stackInfo := childMap(stack, "info")
	repoInfo := childMap(repo, "info")
	missing := stackInfo["missing_files"]
	stackLatest := strVal(stackInfo["latest_hash"])
	repoLatest := strVal(repoInfo["latest_hash"])
	needReclone := forceReclone || sliceLen(missing) > 0 || (repoLatest != "" && stackLatest != repoLatest)

	if needReclone {
		actions = append(actions, s.updateStackReclone(ctx, stackID, stack, project, true))
		if !sleepSeconds(ctx, payload, "wait_after_update_stack", 3) {
			abort()
			return
		}
	}

	call(komodo.Execute, "PullStack", map[string]any{"stack": stackID})
	if !sleepSeconds(ctx, payload, "wait_after_stack_pull", 10) {
		abort()
		return
	}
	if deploy {
		call(komodo.Execute, "DeployStack", map[string]any{"stack": stackID})
		if !sleepSeconds(ctx, payload, "wait_after_stack_deploy", 3) {
			abort()
			return
		}
	}

	repo, repoID, _ = s.v131Repo(ctx, repoID, project)
	stack, stackID, _ = s.v131Stack(ctx, stackID, project)

	var resetAction any
	if resetRecloneAfter {
		sInfo := childMap(stack, "info")
		if sliceLen(sInfo["missing_files"]) == 0 && sliceLen(sInfo["remote_errors"]) == 0 {
			resetAction = s.updateStackReclone(ctx, stackID, stack, project, false)
			actions = append(actions, resetAction)
			repo, repoID, _ = s.v131Repo(ctx, repoID, project)
			stack, stackID, _ = s.v131Stack(ctx, stackID, project)
		}
	}

	var final map[string]any
	snapshots := []any{}
	if waitForCompletion {
		final, snapshots = s.waitForCompletion(ctx, project, repoID, stackID, maxWait, pollInterval)
	} else {
		final, _ = s.projectStatusResult(ctx, project, repoID, stackID)
	}
	if final == nil {
		final = errorEnvelope("timeout", map[string]any{
			"detail": "request was cancelled before a deploy status could be computed",
		})
	}

	deployStatus := strVal(final["deploy_status"])
	if deployStatus == "" {
		// Komodo could not answer the status query; do not fabricate a status.
		final["project"] = project
		final["repo_id"] = repoID
		final["stack_id"] = stackID
		final["actions"] = actions
		final["before"] = before
		writeJSON(w, http.StatusBadGateway, final)
		return
	}

	ok := deployStatus == "completed" || deployStatus == "ready" || deployStatus == "in_progress"
	code := http.StatusMultiStatus
	switch deployStatus {
	case "completed", "ready":
		code = http.StatusOK
	case "in_progress":
		code = http.StatusAccepted
	}

	result := map[string]any{
		"ok":            ok,
		"project":       project,
		"repo_id":       repoID,
		"stack_id":      stackID,
		"deploy_status": deployStatus,
		"sequence": []string{
			"PullRepo",
			"CloneRepo",
			"UpdateStack(reclone=true) quando necessário",
			"PullStack",
			"docker compose build/up --force-recreate quando force_rebuild=true",
			"DeployStack quando deploy=true",
			"Polling GetRepoActionState/GetStackActionState",
			"GetRepo/GetStack final",
		},
		"before":              before,
		"after":               final,
		"actions":             actions,
		"poll_snapshots":      snapshots,
		"force_rebuild":       false,
		"no_cache":            noCache,
		"reset_reclone_after": resetRecloneAfter,
		"reset_action":        resetAction,
		"local_health":        map[string]any{"ok": false},
		"message":             "Deploy completo Komodo v132 executado.",
	}
	status := "failed"
	if ok {
		status = "ok"
	}
	auditActor := strings.TrimSpace(strVal(payload["actor"]))
	if auditActor == "" {
		auditActor = "deploy-full"
	}
	result["audit"] = s.writeAudit(ctx, state.Deployment{
		Project: project, Tenant: state.NormalizeProject(strVal(payload["tenant"])), Actor: auditActor,
		Action: "deploy-full", Status: status, Message: "Deploy completo Komodo v132 executado.",
		StackID: stackID, StackName: resourceName(project), RepoID: repoID,
	}, payload, result)

	writeJSON(w, code, result)
}

// waitForCompletion ports _cloudif_v132_wait_for_completion: it polls the v132
// status until it leaves in_progress or the caller's budget is exhausted.
func (s *Server) waitForCompletion(ctx context.Context, project, repoID, stackID string, maxWait, interval int) (map[string]any, []any) {
	if maxWait < 0 {
		maxWait = 0
	}
	if maxWait > deployFullMaxWaitSeconds {
		maxWait = deployFullMaxWaitSeconds
	}
	if interval < 1 {
		interval = 1
	}
	if interval > deployFullMaxPollSeconds {
		interval = deployFullMaxPollSeconds
	}
	start := time.Now()
	snapshots := []any{}
	for {
		status, _ := s.projectStatusResult(ctx, project, repoID, stackID)
		if status == nil {
			status = errorEnvelope("timeout", map[string]any{
				"detail": "request was cancelled before a deploy status could be computed",
			})
		}
		stackView := childMap(status, "stack")
		snapshots = append(snapshots, map[string]any{
			"elapsed":       round1(time.Since(start).Seconds()),
			"deploy_status": status["deploy_status"],
			"busy":          status["busy"],
			"stack": map[string]any{
				"missing_files": stackView["missing_files"],
				"remote_errors": stackView["remote_errors"],
				"latest_hash":   stackView["latest_hash"],
				"deployed_hash": stackView["deployed_hash"],
			},
		})
		if strVal(status["deploy_status"]) != "in_progress" {
			return status, snapshots
		}
		if time.Since(start) >= time.Duration(maxWait)*time.Second {
			status["deploy_status"] = "in_progress"
			status["timeout"] = true
			return status, snapshots
		}
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return status, snapshots
		case <-timer.C:
		}
	}
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
