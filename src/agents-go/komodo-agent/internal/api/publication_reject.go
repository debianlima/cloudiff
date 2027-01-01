package api

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

var rePublicationStack = regexp.MustCompile(`^cloudif-p\d+-d\d+$`)

// handlePublicationReject ports cloudif_homologation_reject. It frees a
// non-production homologation runtime and keeps production releases immune.
func (s *Server) handlePublicationReject(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	pub, ok1 := pyIntStrict(payload["public_number"])
	dep, ok2 := pyIntStrict(payload["deploy_number"])
	cand, ok3 := pyIntStrict(payload["candidate_number"])
	if !ok1 || !ok2 || !ok3 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_reject_request", nil))
		return
	}
	ctx := r.Context()
	rt, err := s.store.GetPublicationRuntime(ctx, project, pub, dep)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": project, "removed": false, "alreadyAbsent": true})
		return
	}
	releases, _ := s.store.ListStageProductionReleases(ctx, project)
	for _, rel := range releases {
		if rel.DeployNumber != nil && *rel.DeployNumber == dep {
			writeJSON(w, http.StatusConflict, errorEnvelope("cannot_reject_production_runtime", nil))
			return
		}
	}
	if rt.IsActive != 0 {
		writeJSON(w, http.StatusConflict, errorEnvelope("cannot_reject_production_runtime", nil))
		return
	}
	stackID := normalizeResourceID(rt.StackID)
	stackName := rt.StackName
	container := rt.Container
	if stackID != "" {
		s.komodoCall(ctx, "execute", "DestroyStack", map[string]any{"stack": stackID})
		s.komodoCall(ctx, "write", "DeleteStack", map[string]any{"id": stackID})
	}
	if container != "" {
		_ = s.hostRun(ctx, "docker", []string{"rm", "-f", container}, "", 60*time.Second)
	}
	if rePublicationStack.MatchString(stackName) {
		_ = os.RemoveAll(filepath.Join(s.stackRoot, stackName))
	}
	_ = s.store.DeleteProjectMemberTerminalsForStack(ctx, project, stackID)
	if err := s.store.DeletePublicationRuntime(ctx, project, pub, dep); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", nil))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "candidate_number": cand, "deploy_number": dep,
		"removed": true, "container": container, "stack_id": stackID,
		"resourceFreed": true, "secretValuesIncluded": false,
	})
}
