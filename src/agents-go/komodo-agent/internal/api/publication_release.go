package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handlePublicationRelease ports the effective v144 cloudif_publication_release
// (cloudif-komodo-agent.py:6441). It promotes an already-homologated runtime
// in place: verifies health/artifact identity, rewrites the production runtime
// env, restarts the same container, moves the cloudif-p<N>-active-web alias,
// stops the previous production runtime and commits the release/runtime/
// integration state in one Store transaction (with alias recovery on failure).
func (s *Server) handlePublicationRelease(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, okNum := pyIntStrict(payload["public_number"])
	dep, okDep := pyIntStrict(payload["deploy_number"])
	cand, okCand := pyIntStrict(payload["candidate_number"])
	pub, okPub := pyIntStrict(payload["publication_number"])
	envRev, okEnv := 0, true
	if v, exists := payload["environment_revision"]; exists && pyTruthy(v) {
		envRev, okEnv = pyIntStrict(v)
	}
	if !okNum || !okDep || !okCand || !okPub || !okEnv || project == "" ||
		num < 1 || dep < 1 || cand < 1 || pub < 1 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_release_request", nil))
		return
	}
	if !s.runtimeStateReady(w) {
		return
	}
	rt, err := s.store.GetPublicationRuntime(ctx, project, num, dep)
	if errors.Is(err, state.ErrNotFound) || (err == nil && rt.Status != "ready") {
		writeJSON(w, http.StatusNotFound, errorEnvelope("homologation_runtime_not_found", nil))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, storeErrorBody(s, err))
		return
	}
	ops, err := s.publicationDockerOps()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("docker_unavailable", map[string]any{"detail": clipRunes(err.Error(), 300)}))
		return
	}
	source := rt.Container
	insp, err := ops.InspectContainer(ctx, source)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("homologation_candidate_not_healthy", nil))
		return
	}
	status, health := containerStatusHealth(insp)
	if status != "running" || health != "healthy" {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("homologation_candidate_not_healthy", nil))
		return
	}
	image, imageID, containerID := insp.Config.Image, insp.Image, insp.ID
	expected := strVal(payload["artifact_image_id"])
	if expected != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(imageID)) != 1 {
		writeJSON(w, http.StatusConflict, errorEnvelope("homologated_artifact_changed", nil))
		return
	}
	envValues := stageEnvironmentValues(payload["environment_variables"])
	envPath, err := writeStageEnvironment(s.stageRuntimeRoot, num, "p", pub, envValues)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "production_environment_apply_failed", "detail": clipRunes(err.Error(), 300),
		})
		return
	}
	if _, err := runtimeEnvReplace(s.stackRoot, rt.StackName, envPath); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "production_environment_apply_failed", "detail": clipRunes(err.Error(), 300),
		})
		return
	}
	restartCtx, cancelRestart := context.WithTimeout(ctx, 90*time.Second)
	err = ops.Restart(restartCtx, source, 0)
	cancelRestart()
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "production_restart_failed", "detail": opsErrorDetail(err, 500),
		})
		return
	}
	if waitContainerHealthOps(ctx, ops, source, 90)["ok"] != true {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("production_container_not_healthy", nil))
		return
	}
	after, err := ops.InspectContainer(ctx, source)
	if err != nil || after.ID != containerID || after.Image != imageID {
		writeJSON(w, http.StatusConflict, errorEnvelope("promotion_changed_container_identity", nil))
		return
	}
	previous, err := s.v144ReconnectActive(ctx, ops, num, source)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "production_activation_failed", "detail": clipRunes(err.Error(), 300),
		})
		return
	}
	if previous != "" && previous != source {
		stopCtx, cancelStop := context.WithTimeout(ctx, 45*time.Second)
		stopErr := ops.Stop(stopCtx, previous, 20)
		cancelStop()
		if stopErr != nil {
			if _, rollbackErr := s.v144ReconnectActive(ctx, ops, num, previous); rollbackErr != nil {
				writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("production_activation_rollback_failed", nil))
				return
			}
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("previous_production_stop_failed", nil))
			return
		}
	}
	actor := "portal"
	if v, ok := payload["actor"]; ok && pyTruthy(v) {
		actor = strVal(v)
	}
	actor = clipRunes(actor, 128)
	digest := ""
	if v, ok := payload["environment_digest"]; ok && pyTruthy(v) {
		digest = strVal(v)
	}
	now := time.Now()
	rel := state.StageProductionRelease{
		Project: project, PublicNumber: num, PublicationNumber: pub,
		CandidateNumber: &cand, DeployNumber: &dep,
		Image: image, ImageID: imageID, Container: source, Status: "ready", IsActive: 1,
		EnvironmentRevision: envRev, EnvironmentDigest: digest, CreatedBy: actor,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.ApplyProductionReleaseActivation(ctx, rel, state.Now()); err != nil {
		if s.v144RecoverPrevious(ctx, ops, num, previous, source) {
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("production_db_commit_failed_rolled_back", nil))
		} else {
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("production_db_recovery_failed", nil))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "candidate_number": cand,
		"publication_number": pub, "stageCode": "P" + itoa(pub), "deploy_number": dep,
		"container": source, "stack_id": normalizeResourceID(rt.StackID), "stack_name": rt.StackName,
		"image": image, "artifactImageId": imageID, "containerId": containerID, "healthy": true,
		"previous": previous, "activeAlias": fmt.Sprintf("cloudif-p%d-active-web", num),
		"environmentRevision": envRev, "environmentDigest": digest,
		"promotedInPlace": true, "sameContainerAsHomologation": true, "secretValuesIncluded": false,
	})
}

// v144ReconnectActive ports _cloudif_v144_reconnect_active: reattach every
// publication candidate to cloudif-publications with its own name alias and,
// for the target, the stable active alias. Returns the container that held the
// active alias before the switch (or "").
func (s *Server) v144ReconnectActive(ctx context.Context, ops dockerops.DockerOps, num int, target string) (string, error) {
	network := "cloudif-publications"
	active := fmt.Sprintf("cloudif-p%d-active-web", num)
	psRes := s.hostRun(ctx, "docker", []string{"ps", "-a", "--format", "{{.Names}}"}, "", 30*time.Second)
	if !psRes.OK() {
		return "", errors.New("docker_ps_failed")
	}
	deployRe := regexp.MustCompile(fmt.Sprintf(`^cloudif-p%d-d\d+-web$`, num))
	pubRe := regexp.MustCompile(fmt.Sprintf(`^cloudif-p%d-p\d+-publication-web$`, num))
	candidates := []string{}
	for _, line := range strings.Split(psRes.Stdout, "\n") {
		name := strings.TrimSpace(line)
		if name != "" && (deployRe.MatchString(name) || pubRe.MatchString(name)) {
			candidates = append(candidates, name)
		}
	}
	aliasesOf := func(name string) []string {
		insp, err := ops.InspectContainer(ctx, name)
		if err != nil {
			return nil
		}
		net, ok := insp.NetworkSettings.Networks[network]
		if !ok {
			return nil
		}
		return append([]string(nil), net.Aliases...)
	}
	previous := ""
	for _, name := range candidates {
		if name != target && containsString(aliasesOf(name), active) {
			previous = name
			break
		}
	}
	for _, name := range candidates {
		_ = ops.NetworkDisconnect(ctx, dockerops.NetworkDisconnectSpec{Network: network, Container: name})
		aliases := []string{name}
		if name == target {
			aliases = append(aliases, active)
		}
		if err := ops.NetworkConnect(ctx, dockerops.NetworkConnectSpec{Network: network, Container: name, Aliases: aliases}); err != nil {
			return previous, err
		}
	}
	if !containsString(aliasesOf(target), active) {
		return previous, errors.New("active_alias_not_applied")
	}
	return previous, nil
}

// v144RetractInitialAlias ports _cloudif_v144_retract_initial_alias: when the
// first release fails to commit, remove only the active alias from the target
// while preserving every other alias. Returns true only when absence of the
// active alias is proven.
func v144RetractInitialAlias(ctx context.Context, ops dockerops.DockerOps, num int, target string) bool {
	if num < 1 || !regexp.MustCompile(fmt.Sprintf(`^cloudif-p%d-d\d+-web$`, num)).MatchString(target) {
		return false
	}
	network := "cloudif-publications"
	active := fmt.Sprintf("cloudif-p%d-active-web", num)
	aliasesFor := func() ([]string, bool) {
		insp, err := ops.InspectContainer(ctx, target)
		if err != nil {
			return nil, false
		}
		net, ok := insp.NetworkSettings.Networks[network]
		if !ok {
			return nil, false
		}
		return append([]string(nil), net.Aliases...), true
	}
	old, ok := aliasesFor()
	if !ok {
		return false
	}
	if !containsString(old, active) {
		return true
	}
	keep := []string{}
	for _, alias := range old {
		if alias == active || containsString(keep, alias) {
			continue
		}
		keep = append(keep, alias)
	}
	if !containsString(keep, target) {
		keep = append([]string{target}, keep...)
	}
	if err := ops.NetworkDisconnect(ctx, dockerops.NetworkDisconnectSpec{Network: network, Container: target}); err != nil {
		return false
	}
	if err := ops.NetworkConnect(ctx, dockerops.NetworkConnectSpec{Network: network, Container: target, Aliases: keep}); err != nil {
		return false
	}
	after, ok := aliasesFor()
	if !ok || containsString(after, active) {
		return false
	}
	for _, alias := range keep {
		if !containsString(after, alias) {
			return false
		}
	}
	return true
}

// v144RecoverPrevious ports _cloudif_v144_recover_previous: compensate runtime
// state after a failed Store commit, never claiming recovery without health
// and alias proof.
func (s *Server) v144RecoverPrevious(ctx context.Context, ops dockerops.DockerOps, num int, previous, target string) bool {
	if previous == "" {
		return v144RetractInitialAlias(ctx, ops, num, target)
	}
	if previous == target {
		return false
	}
	startCtx, cancelStart := context.WithTimeout(ctx, 90*time.Second)
	startErr := ops.Start(startCtx, previous)
	cancelStart()
	if startErr != nil {
		return false
	}
	if waitContainerHealthOps(ctx, ops, previous, 90)["ok"] != true {
		return false
	}
	replaced, err := s.v144ReconnectActive(ctx, ops, num, previous)
	if err != nil {
		return false
	}
	return replaced == target
}
