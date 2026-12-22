package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handleProjectPreviewTerminal ports the effective cloudif_preview_terminal
// (6212 shadowed by the 6269 definition). The last definition wins at import
// time, so the linked_compose / source_link / composite_app identity branches
// and the persisted stack branch below are the contract.
func (s *Server) handleProjectPreviewTerminal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, numOK := pyIntOrZeroOK(payload["public_number"])
	if !numOK {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_preview_terminal_request", nil))
		return
	}

	if linked := mapField(payload, "linked_compose"); linked != nil {
		s.previewTerminalLinkedCompose(w, ctx, payload, linked, project, num)
		return
	}
	if sourceLink := mapField(payload, "source_link"); sourceLink != nil {
		s.previewTerminalSourceLink(w, ctx, payload, sourceLink, project, num)
		return
	}
	if composite := mapField(payload, "composite_app"); composite != nil {
		s.previewTerminalComposite(w, ctx, payload, composite, project, num)
		return
	}

	row, found, err := s.previewStateRow(ctx, project)
	if err != nil {
		s.stateUnavailable(w, err, "")
		return
	}
	if !found {
		row = state.ProjectPreviewState{}
	}
	stackID := normalizeResourceID(row.StackID)
	if stackID == "" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "preview_stack_not_ready",
			"message": "O Preview ainda precisa ser reconciliado para o runtime persistente.",
		})
		return
	}
	target := s.stackTargetFor(ctx, stackID)
	if target == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "preview_stack_service_missing"})
		return
	}
	const terminal = "cloudif-preview"
	created, result, terminalOK := s.ensureTerminalOnTarget(ctx, target, terminal)
	if created && !terminalOK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_terminal_create_failed", "result": result,
		})
		return
	}
	container := strings.TrimSpace(row.Container)
	if !pyTruthy(s.waitHealth(ctx, container, 2)["ok"]) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "preview_not_healthy", "message": "O Preview não está saudável.",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "generation": 1, "stageCode": "W1",
		"container": container, "stack_id": stackID, "stack_name": row.StackName,
		"terminal": terminal, "target_mode": "stack", "terminalReady": true, "secretValuesIncluded": false,
	})
}

func (s *Server) previewTerminalLinkedCompose(w http.ResponseWriter, ctx context.Context, payload, linked map[string]any, project string, num int) {
	_ = payload
	stackID := normalizeResourceID(strVal(linked["stack_id"]))
	stackName := strings.TrimSpace(strVal(linked["stack_name"]))
	preferredContainer := strings.TrimSpace(strVal(linked["container"]))
	preferredService := strings.TrimSpace(strVal(linked["service"]))
	stageCode := strings.ToUpper(strings.TrimSpace(strVal(linked["stage_code"])))
	if stageCode == "" {
		stageCode = "W1"
	}
	match := reWGeneration.FindStringSubmatch(stageCode)
	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	expectedStack := normalizeResourceID(integration.StackID)
	invalid := project == "" || num < 1 || match == nil || stackID == "" || stackID != expectedStack ||
		stackName != "cloudif-"+project ||
		(preferredContainer != "" && !reDockerName.MatchString(preferredContainer)) ||
		(preferredService != "" && !reDockerName.MatchString(preferredService))
	if invalid {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "linked_compose_preview_identity_invalid", "terminalReady": false,
		})
		return
	}
	stack := s.komodoCall(ctx, komodo.Read, "GetStack", map[string]any{"stack": stackID})
	services := s.komodoCall(ctx, komodo.Read, "ListStackServices", map[string]any{"stack": stackID})
	running := []map[string]any{}
	for _, raw := range decodeList(services.Data) {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		container := mapField(item, "container")
		if container == nil {
			continue
		}
		if strings.ToLower(strVal(container["state"])) == "running" {
			running = append(running, item)
		}
	}
	var row map[string]any
	for _, item := range running {
		if preferredContainer != "" && strVal(mapField(item, "container")["name"]) == preferredContainer {
			row = item
			break
		}
	}
	if row == nil && preferredService != "" {
		for _, item := range running {
			if strVal(item["service"]) == preferredService {
				row = item
				break
			}
		}
	}
	if row == nil {
		for _, item := range running {
			if !dbLikeService(strVal(item["service"])) {
				row = item
				break
			}
		}
		if row == nil && len(running) > 0 {
			row = running[0]
		}
	}
	if !stack.OK || row == nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "linked_compose_preview_service_not_running", "terminalReady": false,
		})
		return
	}
	service := strings.TrimSpace(strVal(row["service"]))
	container := strings.TrimSpace(strVal(mapField(row, "container")["name"]))
	if !reDockerName.MatchString(service) || !reDockerName.MatchString(container) ||
		(preferredContainer != "" && container != preferredContainer) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "linked_compose_preview_container_invalid", "terminalReady": false,
		})
		return
	}
	target := map[string]any{
		"type":   "Stack",
		"params": map[string]any{"stack": stackID, "service": service},
	}
	terminal := clipRunes("cloudif-preview-"+service, 120)
	created, result, terminalOK := s.ensureTerminalOnTarget(ctx, target, terminal)
	if created && !terminalOK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_terminal_create_failed", "result": result,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "generation": atoiOrZero(match[1]),
		"stageCode": stageCode, "container": container, "stack_id": stackID, "stack_name": stackName,
		"service": service, "terminal": terminal, "target_mode": "stack", "linkedCompose": true,
		"terminalReady": true, "secretValuesIncluded": false,
	})
}

func (s *Server) previewTerminalSourceLink(w http.ResponseWriter, ctx context.Context, payload, sourceLink map[string]any, project string, num int) {
	_ = payload
	container := strings.TrimSpace(strVal(sourceLink["app_container"]))
	commit := strings.ToLower(strings.TrimSpace(strVal(sourceLink["source_commit"])))
	stageCode := strings.ToUpper(strings.TrimSpace(strVal(sourceLink["stage_code"])))
	if stageCode == "" {
		stageCode = "W1"
	}
	match := reWGeneration.FindStringSubmatch(stageCode)
	expected := "cloudif-" + project + "-preview-app"
	if project == "" || num < 1 || container != expected || match == nil ||
		(commit != "" && !reHex40.MatchString(commit)) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "source_linked_preview_identity_invalid", "terminalReady": false,
		})
		return
	}
	runtime, inspected, parsed := s.dockerInspectObjectRaw(ctx, container, 15*time.Second)
	if !inspected {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "source_linked_preview_container_missing", "terminalReady": false,
		})
		return
	}
	if !parsed {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "source_linked_preview_inspect_invalid", "terminalReady": false,
		})
		return
	}
	stateObj := mapField(runtime, "State")
	labels := mapField(mapField(runtime, "Config"), "Labels")
	if !pyTruthy(stateObj["Running"]) || strVal(labels["org.cloudiff.project"]) != project ||
		strVal(labels["org.cloudiff.stage"]) != "preview" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "source_linked_preview_labels_invalid", "terminalReady": false,
		})
		return
	}
	runtimeCommit := strings.ToLower(strVal(labels["org.cloudiff.source-commit"]))
	if commit != "" && runtimeCommit != commit {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "source_linked_preview_commit_mismatch", "terminalReady": false,
		})
		return
	}
	serverID := s.serverIDForProject(ctx, project)
	if serverID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_server_missing", "terminalReady": false,
		})
		return
	}
	target := s.ensureContainerTerminal(ctx, serverID, container)
	terminal := strVal(target["terminal"])
	if !pyTruthy(target["ok"]) || terminal == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_terminal_create_failed", "terminalReady": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "generation": atoiOrZero(match[1]),
		"stageCode": stageCode, "container": container, "server_id": serverID, "terminal": terminal,
		"target_mode": "container", "sourceLinked": true, "terminalReady": true,
		"secretValuesIncluded": false,
	})
}

func (s *Server) previewTerminalComposite(w http.ResponseWriter, ctx context.Context, payload, composite map[string]any, project string, num int) {
	_ = payload
	stageCode := strings.ToUpper(strings.TrimSpace(strVal(composite["stage_code"])))
	if stageCode == "" {
		stageCode = "W1"
	}
	match := reWGeneration.FindStringSubmatch(stageCode)
	generation := 0
	if match != nil {
		generation = atoiOrZero(match[1])
	}
	container := strings.TrimSpace(strVal(composite["container"]))
	expected, bridge := "", ""
	if generation > 0 {
		expected = fmt.Sprintf("cloudif-p%d-w%d-preview-app", num, generation)
		bridge = fmt.Sprintf("cloudif-p%d-w%d-preview-web", num, generation)
	}
	if project == "" || num < 1 || match == nil || container != expected {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "composite_preview_identity_invalid", "terminalReady": false,
		})
		return
	}
	item, inspected, _ := s.dockerInspectObjectRaw(ctx, container, 15*time.Second)
	bridgeItem, bridgeInspected, _ := s.dockerInspectObjectRaw(ctx, bridge, 15*time.Second)
	if !inspected || !bridgeInspected {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "composite_preview_runtime_missing", "terminalReady": false,
		})
		return
	}
	if item == nil || bridgeItem == nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "composite_preview_inspect_invalid", "terminalReady": false,
		})
		return
	}
	labels := mapField(mapField(item, "Config"), "Labels")
	stateObj := mapField(item, "State")
	bridgeState := mapField(bridgeItem, "State")
	stageLabel := strVal(labels["org.cloudiff.stage"])
	if !pyTruthy(stateObj["Running"]) || !pyTruthy(bridgeState["Running"]) ||
		strVal(labels["org.cloudiff.project"]) != project ||
		(stageLabel != "preview" && stageLabel != "restored-candidate") {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "composite_preview_labels_invalid", "terminalReady": false,
		})
		return
	}
	serverID := s.serverIDForProject(ctx, project)
	if serverID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_server_missing", "terminalReady": false,
		})
		return
	}
	target := s.ensureContainerTerminal(ctx, serverID, container)
	terminal := strVal(target["terminal"])
	if !pyTruthy(target["ok"]) || terminal == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_terminal_create_failed", "terminalReady": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "generation": generation,
		"stageCode": stageCode, "container": container, "service": "app", "server_id": serverID,
		"terminal": terminal, "target_mode": "container", "compositePreview": true,
		"terminalReady": true, "secretValuesIncluded": false,
	})
}

// handleProjectStageTerminal ports the effective cloudif_stage_terminal
// (6543; the 4237 definition is shadowed).
func (s *Server) handleProjectStageTerminal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	environment := strings.ToLower(strings.TrimSpace(strVal(payload["environment"])))
	deploymentID := strings.TrimSpace(strVal(payload["deployment_id"]))
	num, okNum := pyIntOrZeroOK(payload["public_number"])
	dep, okDep := pyIntOrZeroOK(payload["deploy_number"])
	publication, okPublication := pyIntOrZeroOK(payload["publication_number"])
	candidate, okCandidate := pyIntOrZeroOK(payload["candidate_number"])
	if !okNum || !okDep || !okPublication || !okCandidate {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_stage_terminal_request", nil))
		return
	}
	if project == "" || num < 1 || (environment != "homologation" && environment != "production") {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_stage_terminal_request", nil))
		return
	}

	if deploymentID != "" {
		s.stageTerminalByDeployment(w, ctx, payload, project, environment, deploymentID, num, publication, candidate)
		return
	}

	legacyCandidates := listField(payload, "container_candidates")
	if environment == "production" && boolField(payload, "legacy") && publication > 0 && len(legacyCandidates) > 0 {
		s.stageTerminalLegacyPublication(w, ctx, payload, project, num, dep, publication, legacyCandidates)
		return
	}

	s.stageTerminalPersisted(w, ctx, project, environment, num, dep, publication, candidate)
}

func (s *Server) stageTerminalByDeployment(w http.ResponseWriter, ctx context.Context, payload map[string]any, project, environment, deploymentID string, num, publication, candidate int) {
	if !reDeploymentID.MatchString(deploymentID) {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_deployment_terminal_request", nil))
		return
	}
	candidates := []string{}
	if explicit, ok := payload["container_candidates"].([]any); ok {
		for i, raw := range explicit {
			if i >= 32 {
				break
			}
			value := strings.TrimSpace(strVal(raw))
			if value != "" && reDockerName.MatchString(value) && !containsString(candidates, value) {
				candidates = append(candidates, value)
			}
		}
	}
	if len(candidates) == 0 {
		res := s.hostRun(ctx, "docker", []string{
			"ps", "-a", "--filter", "label=org.cloudiff.deployment=" + deploymentID, "--format", "{{.Names}}",
		}, "", 15*time.Second)
		if res.OK() {
			for _, line := range strings.Split(res.Stdout, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					candidates = append(candidates, line)
				}
			}
		}
	}
	selected, selectedService := "", ""
	for _, container := range candidates {
		item, inspected, parsed := s.dockerInspectObjectRaw(ctx, container, 15*time.Second)
		if !inspected || !parsed {
			continue
		}
		labels := mapField(mapField(item, "Config"), "Labels")
		stateObj := mapField(item, "State")
		health := strVal(mapField(stateObj, "Health")["Status"])
		if strVal(labels["org.cloudiff.deployment"]) != deploymentID ||
			strVal(labels["org.cloudiff.project"]) != project {
			continue
		}
		if !pyTruthy(stateObj["Running"]) || (health != "" && health != "healthy") {
			continue
		}
		selected = container
		selectedService = strVal(labels["org.cloudiff.service"])
		break
	}
	if selected == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "deployment_terminal_container_missing"})
		return
	}
	if !reDockerName.MatchString(selectedService) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "deployment_terminal_identity_invalid"})
		return
	}
	serverID := s.serverIDForProject(ctx, project)
	if serverID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "stage_server_missing"})
		return
	}
	target := s.ensureContainerTerminal(ctx, serverID, selected)
	terminal := strVal(target["terminal"])
	if !pyTruthy(target["ok"]) || terminal == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "stage_terminal_create_failed"})
		return
	}
	stageCode := "P" + itoa(publication)
	if environment == "homologation" {
		stageCode = "H" + itoa(candidate)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "environment": environment,
		"stageCode": stageCode, "container": selected, "service": selectedService,
		"deployment_id": deploymentID, "server_id": serverID, "terminal": terminal,
		"target_mode": "container", "terminalReady": true, "sameRuntimeAcrossPromotion": true,
		"secretValuesIncluded": false, "secretReferencesIncluded": false,
	})
}

func (s *Server) stageTerminalLegacyPublication(w http.ResponseWriter, ctx context.Context, payload map[string]any, project string, num, dep, publication int, legacyCandidates []any) {
	if s.store == nil {
		s.stateUnavailable(w, state.ErrUnsupported, "")
		return
	}
	expected := fmt.Sprintf("cloudif-p%d-p%d-publication-web", num, publication)
	backend := strings.TrimSpace(strVal(payload["legacy_backend_container"]))
	requested := make([]string, 0, len(legacyCandidates))
	for _, raw := range legacyCandidates {
		requested = append(requested, strings.TrimSpace(strVal(raw)))
	}
	if !containsString(requested, expected) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "legacy_publication_terminal_identity_invalid"})
		return
	}
	release, err := s.store.GetStageProductionRelease(ctx, project, publication)
	switch {
	case errors.Is(err, state.ErrNotFound):
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "legacy_publication_not_active"})
		return
	case err != nil:
		s.stateUnavailable(w, err, "")
		return
	}
	if release.PublicNumber != num || release.Status != "ready" || release.IsActive != 1 {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "legacy_publication_not_active"})
		return
	}
	selected := expected
	if backend != "" && containsString(requested, backend) {
		selected = backend
	}
	service := "web"
	if strings.HasSuffix(selected, "-app") {
		service = "app"
	}
	backendPattern := fmt.Sprintf(`^cloudif-p%d-d%d-(?:app|web)$`, num, dep)
	if selected != expected && !regexpMustCompile(backendPattern).MatchString(selected) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "legacy_publication_backend_identity_invalid"})
		return
	}
	item, inspected, _ := s.dockerInspectObjectRaw(ctx, selected, 15*time.Second)
	if !inspected {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "legacy_publication_container_missing"})
		return
	}
	if item == nil {
		item = map[string]any{}
	}
	labels := mapField(mapField(item, "Config"), "Labels")
	stateObj := mapField(item, "State")
	health := strVal(mapField(stateObj, "Health")["Status"])
	if selected != expected && (strVal(labels["cloudiff.project"]) != project || strVal(labels["cloudiff.stage"]) != "d"+itoa(dep)) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "legacy_publication_backend_labels_invalid"})
		return
	}
	if !pyTruthy(stateObj["Running"]) || (health != "" && health != "healthy") {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "stage_container_not_healthy"})
		return
	}
	serverID := s.serverIDForProject(ctx, project)
	if serverID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "stage_server_missing"})
		return
	}
	target := s.ensureContainerTerminal(ctx, serverID, selected)
	terminal := strVal(target["terminal"])
	if !pyTruthy(target["ok"]) || terminal == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "stage_terminal_create_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "environment": "production",
		"stageCode": "P" + itoa(publication), "container": selected, "service": service,
		"server_id": serverID, "terminal": terminal, "target_mode": "container",
		"legacyPublication": true, "legacyBackend": selected != expected, "terminalReady": true,
		"sameRuntimeAcrossPromotion": false, "secretValuesIncluded": false, "secretReferencesIncluded": false,
	})
}

func (s *Server) stageTerminalPersisted(w http.ResponseWriter, ctx context.Context, project, environment string, num, dep, publication, candidate int) {
	if s.store == nil {
		s.stateUnavailable(w, state.ErrUnsupported, "")
		return
	}
	var row state.PublicationRuntime
	found := false
	stageCode := ""
	if environment == "homologation" {
		rt, err := s.store.GetPublicationRuntime(ctx, project, num, dep)
		switch {
		case err == nil:
			if rt.Status == "ready" {
				row, found = rt, true
				stageCode = "H" + itoa(candidate)
			}
		case errors.Is(err, state.ErrNotFound):
		default:
			s.stateUnavailable(w, err, "")
			return
		}
	} else {
		release, err := s.store.GetStageProductionRelease(ctx, project, publication)
		switch {
		case err == nil:
			if release.PublicNumber == num && release.Status == "ready" && release.IsActive == 1 {
				stageCode = "P" + itoa(publication)
				deployNumber := 0
				if release.DeployNumber != nil {
					deployNumber = *release.DeployNumber
				}
				runtimes, lerr := s.store.ListPublicationRuntimes(ctx, project)
				if lerr != nil {
					s.stateUnavailable(w, lerr, "")
					return
				}
				sort.SliceStable(runtimes, func(i, j int) bool {
					if runtimes[i].DeployNumber != runtimes[j].DeployNumber {
						return runtimes[i].DeployNumber < runtimes[j].DeployNumber
					}
					return runtimes[i].PublicNumber < runtimes[j].PublicNumber
				})
				for _, rt := range runtimes {
					if rt.DeployNumber == deployNumber {
						row, found = rt, true
						break
					}
				}
			}
		case errors.Is(err, state.ErrNotFound):
		default:
			s.stateUnavailable(w, err, "")
			return
		}
	}
	if !found {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "stage_runtime_not_ready"})
		return
	}
	container := strings.TrimSpace(row.Container)
	stackID := normalizeResourceID(row.StackID)
	if stackID == "" || !pyTruthy(s.waitHealth(ctx, container, 2)["ok"]) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "stage_container_not_healthy"})
		return
	}
	target := s.stackTargetFor(ctx, stackID)
	if target == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "stage_stack_service_missing"})
		return
	}
	terminal := "cloudif-" + environment
	created, result, terminalOK := s.ensureTerminalOnTarget(ctx, target, terminal)
	if created && !terminalOK {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "stage_terminal_create_failed", "result": result,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "environment": environment,
		"stageCode": stageCode, "container": container, "stack_id": stackID, "stack_name": row.StackName,
		"terminal": terminal, "target_mode": "stack", "terminalReady": true,
		"secretValuesIncluded": false, "secretReferencesIncluded": false,
	})
}

// handleProjectTerminalEnsure ports cloudif_project_terminal_ensure (3979):
// actor authorization, optional ACL sync, unified stack metadata reconcile,
// project audit probe and Komodo terminal allocation.
func (s *Server) handleProjectTerminalEnsure(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	actor := strings.ToLower(strings.TrimSpace(strVal(payload["actor_username"])))
	actorGroups := map[string]bool{}
	for _, group := range pyStringSet(payload["actor_groups"]) {
		actorGroups[group] = true
	}
	access := mapField(payload, "access")
	if access == nil {
		access = map[string]any{}
	}
	ownerRaw := access["owner"]
	if !pyTruthy(ownerRaw) {
		ownerRaw = payload["project_owner"]
	}
	owner := strings.ToLower(strings.TrimSpace(strVal(ownerRaw)))
	adminGroups := []string{"CloudIF-Tenants-Admin", "CloudIF-Professor", "Domain Admins", "domain admins"}
	allowed := actor != "" && (actor == owner || anyGroup(actorGroups, adminGroups))
	acl := []any{}
	if raw, ok := access["acl"].([]any); ok {
		acl = raw
	}
	for _, raw := range acl {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(strVal(item["type"])))
		subject := strings.TrimSpace(strVal(item["subject"]))
		if kind == "user" && strings.EqualFold(subject, actor) {
			allowed = true
		}
		if kind == "group" && actorGroups[subject] {
			allowed = true
		}
	}
	if !allowed {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok": false, "error": "actor_not_authorized", "actor": actor, "project": payload["project"],
		})
		return
	}

	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	if strings.TrimSpace(integration.Project) != "" {
		stackIDs := s.relatedStackIDs(ctx, project, integration)
		sync := s.syncProjectAuthzViaSyncer(ctx, project, owner, acl,
			normalizeResourceID(integration.StackID), normalizeResourceID(integration.RepoID),
			stackIDs, normalizeResourceID(integration.ServerID))
		if !pyTruthy(sync["ok"]) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"ok": false, "error": "actor_permission_sync_failed", "actor": actor, "sync": sync,
			})
			return
		}
	}
	baseStackID := normalizeResourceID(integration.StackID)
	if baseStackID == "" {
		baseStackID = normalizeResourceID(strVal(payload["stack_id"]))
	}
	metadata := s.reconcileUnifiedStackMetadata(ctx, project, baseStackID)
	if !pyTruthy(metadata["ok"]) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "stack_metadata_reconcile_failed", "stack_metadata": metadata,
		})
		return
	}
	active := s.projectActivePublicationStack(ctx, project, baseStackID)
	auditPayload := cloneMap(payload)
	if pyTruthy(active["ok"]) {
		auditPayload["stack_id"] = active["stack_id"]
	} else {
		auditPayload["stack_id"] = baseStackID
	}
	audit, auditFail := s.projectAuditData(ctx, auditPayload)
	if auditFail != nil {
		writeJSON(w, auditFail.Status, errorEnvelope(auditFail.Code, auditFail.Extra))
		return
	}
	if auditOK, _ := audit["ok"].(bool); !auditOK {
		writeJSON(w, http.StatusBadRequest, audit)
		return
	}
	running, _ := audit["running"].(bool)
	auditServerID := strVal(audit["server_id"])
	containerName := strVal(audit["container_name"])
	if !running || auditServerID == "" || containerName == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "container_not_running", "audit": audit,
		})
		return
	}
	resolvedStackID := normalizeResourceID(strVal(audit["resolved_stack_id"]))
	useStack := pyTruthy(active["ok"]) && resolvedStackID != ""
	var target map[string]any
	if useStack {
		target = map[string]any{
			"type":   "Stack",
			"params": map[string]any{"stack": resolvedStackID, "service": audit["service"]},
		}
	} else {
		target = map[string]any{
			"type":   "Container",
			"params": map[string]any{"server": auditServerID, "container": containerName},
		}
	}
	baseTerminal := strVal(audit["terminal"])
	shell := strVal(audit["shell"])
	actorKey := clipRunes(legacySafeSlug(actor), 40)
	if actorKey == "" {
		actorKey = "user"
	}
	terminal := clipRunes(clipRunes(baseTerminal, 70)+"-"+actorKey, 120)
	listed := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"target": target})
	var existing map[string]any
	for _, raw := range decodeList(listed.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == terminal {
			existing = item
			break
		}
	}
	if existing != nil && !strings.HasSuffix(strVal(existing["command"]), " "+shell) {
		s.komodoCall(ctx, komodo.Write, "DeleteTerminal", map[string]any{"target": target, "terminal": terminal})
		existing = nil
	}
	created := false
	if existing == nil {
		result := s.komodoCall(ctx, komodo.Write, "CreateTerminal", map[string]any{
			"target": target, "name": terminal, "command": shell, "mode": "exec",
		})
		if !result.OK {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"ok": false, "error": "terminal_create_failed", "result": result, "audit": audit,
			})
			return
		}
		created = true
	}
	url := fmt.Sprintf("https://komodoiff.duckdns.org/servers/%s/container/%s/terminal/%s", auditServerID, containerName, terminal)
	if useStack {
		url = fmt.Sprintf("https://komodoiff.duckdns.org/stacks/%s/service/%s/terminal/%s", resolvedStackID, strVal(audit["service"]), terminal)
	}
	mode := "container"
	if useStack {
		mode = "stack"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "created": created, "terminal": terminal, "target": target,
		"server_id": auditServerID, "container_name": containerName, "url": url,
		"actor_username": actor, "project_owner": owner, "active_publication": active,
		"stack_metadata": metadata, "target_mode": mode, "audit": audit,
	})
}

func boolField(payload map[string]any, key string) bool {
	return pyTruthy(payload[key])
}

func anyGroup(groups map[string]bool, candidates []string) bool {
	for _, candidate := range candidates {
		if groups[candidate] {
			return true
		}
	}
	return false
}

// pyStringSet mirrors {str(x).strip() for x in (value or []) if str(x).strip()}.
func pyStringSet(value any) []string {
	out := []string{}
	add := func(v any) {
		s := strings.TrimSpace(strVal(v))
		if s != "" && !containsString(out, s) {
			out = append(out, s)
		}
	}
	switch t := value.(type) {
	case []any:
		for _, item := range t {
			add(item)
		}
	case map[string]any:
		for key := range t {
			add(key)
		}
	case string:
		for _, r := range t {
			add(string(r))
		}
	}
	return out
}
