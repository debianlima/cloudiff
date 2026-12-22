package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/multiservice-deployment-executor/internal/contract"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/jsonx"
	"cloudiff.local/agents/multiservice-deployment-executor/internal/state"
)

// errorDetail mirrors DeploymentError.as_dict() for the persisted error_json.
func errorDetail(err error) jsonx.Object {
	if typed, ok := contract.AsError(err); ok {
		object := jsonx.O(
			"code", typed.Code,
			"message", typed.Message,
			"documentation", contract.Documentation,
		)
		if typed.Detail != nil {
			object = object.Set("detail", typed.Detail)
		}
		return object
	}
	name := "error"
	if err != nil {
		name = reflect.TypeOf(err).String()
	}
	return jsonx.O("code", "deployment_create_failed", "message", name)
}

// cleanupResources mirrors cleanup_resources().
func (e *Executor) cleanupResources(ctx context.Context, deploymentID string, dependencyContainers []string) jsonx.Object {
	prefix := "cloudif-" + strings.ReplaceAll(deploymentID, "_", "-") + "-"
	removed := []string{}
	bridges := e.docker(ctx, 60*time.Second, "ps", "-a",
		"--filter", "label=org.cloudiff.publication-bridge=true",
		"--filter", "label=org.cloudiff.deployment="+deploymentID,
		"--format", "{{.Names}}").Stdout
	for _, bridge := range splitLines(bridges) {
		e.docker(ctx, 300*time.Second, "rm", "-f", bridge)
		removed = append(removed, bridge)
	}
	names := splitLines(e.docker(ctx, 60*time.Second, "ps", "-a", "--format", "{{.Names}}").Stdout)
	for _, name := range names {
		if strings.HasPrefix(name, prefix) {
			e.docker(ctx, 300*time.Second, "rm", "-f", name)
			removed = append(removed, name)
		}
	}
	network := contract.NetworkName(deploymentID)
	detached := 0
	seen := map[string]bool{}
	for _, name := range dependencyContainers {
		if seen[name] {
			continue
		}
		seen[name] = true
		if e.docker(ctx, 30*time.Second, "network", "disconnect", "-f", network, name).OK() {
			detached++
		}
	}
	egressResponse := e.docker(ctx, 30*time.Second, "network", "rm", contract.EgressNetworkName(deploymentID))
	networkResponse := e.docker(ctx, 30*time.Second, "network", "rm", network)
	volumesRemoved := 0
	volumes := splitLines(e.docker(ctx, 30*time.Second, "volume", "ls", "-q", "--filter", "label=org.cloudiff.deployment="+deploymentID).Stdout)
	for _, volume := range volumes {
		if e.docker(ctx, 300*time.Second, "volume", "rm", volume).OK() {
			volumesRemoved++
		}
	}
	if e.cfg.RuntimeRoot != "" {
		_ = os.RemoveAll(filepath.Join(e.cfg.RuntimeRoot, deploymentID))
	}
	return jsonx.O(
		"containersRemoved", len(removed),
		"dependencyContainersDetached", detached,
		"volumesRemoved", volumesRemoved,
		"networkRemoved", networkResponse.OK(),
		"egressNetworkRemoved", egressResponse.OK(),
	)
}

func splitLines(raw string) []string {
	lines := []string{}
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// DeploymentServices parses the persisted services list.
func DeploymentServices(row state.Deployment) ([]map[string]any, error) {
	if len(row.Services) == 0 {
		return nil, nil
	}
	var services []map[string]any
	if err := json.Unmarshal(row.Services, &services); err != nil {
		return nil, err
	}
	return services, nil
}

// deploymentRoutes parses the persisted routes list.
func deploymentRoutes(row state.Deployment) []any {
	if len(row.Routes) == 0 {
		return []any{}
	}
	var routes []any
	if err := json.Unmarshal(row.Routes, &routes); err != nil {
		return []any{}
	}
	return routes
}

func deploymentError(row state.Deployment) map[string]any {
	if len(row.Error) == 0 {
		return map[string]any{}
	}
	var detail map[string]any
	if err := json.Unmarshal(row.Error, &detail); err != nil {
		return map[string]any{}
	}
	return detail
}

// RowToStatus mirrors row_to_status().
func RowToStatus(row state.Deployment) (jsonx.Object, error) {
	services, err := DeploymentServices(row)
	if err != nil {
		return nil, contract.InternalFailure()
	}
	safe := make([]jsonx.Object, 0, len(services))
	persistentDependencies := false
	for _, service := range services {
		if names, ok := service["dependency_containers"].([]any); ok && len(names) > 0 {
			persistentDependencies = true
		}
		safe = append(safe, orderedService(service))
	}
	result := jsonx.O(
		"ok", true,
		"deployment_id", row.DeploymentID,
		"project_slug", row.ProjectSlug,
		"environment", row.Environment,
		"build_job_id", row.BuildJobID,
		"plan_digest", row.PlanDigest,
		"build_plan_digest", row.BuildPlanDigest,
		"config_revision", row.ConfigRevision,
		"config_digest", row.ConfigDigest,
		"toolchain_digest", row.ToolchainDigest,
		"archive_sha256", row.ArchiveSHA256,
		"variables_digest", row.VariablesDigest,
		"status", row.Status,
		"services", safe,
		"routes", deploymentRoutes(row),
		"error", deploymentError(row),
		"created_at", row.CreatedAt,
		"updated_at", row.UpdatedAt,
		"ports_loopback_only", true,
		"dependency_ports_published", false,
		"persistent_dependencies", persistentDependencies,
		"variable_values_returned", false,
		"secrets_persisted", false,
	)
	if row.SnapshotID != "" {
		result = result.Set("source_kind", "linked-compose")
		result = result.Set("snapshot_id", row.SnapshotID)
		result = result.Set("snapshotBacked", true)
		result = result.Set("secretValuesPersistedRootOnly", true)
		result = result.Set("secrets_persisted", true)
	}
	return result, nil
}

func orderedService(service map[string]any) jsonx.Object {
	keys := []string{"service", "image_id", "application_digest", "port", "healthcheck", "container_name", "container_id", "source_image_id", "snapshot_id", "requires_egress", "variable_names", "dependency_containers"}
	object := jsonx.Object{}
	seen := map[string]bool{}
	for _, key := range keys {
		if value, ok := service[key]; ok {
			object = append(object, jsonx.Field{Key: key, Value: value})
			seen[key] = true
		}
	}
	remaining := []string{}
	for key := range service {
		if seen[key] || key == "host_port" || key == "image_validation" {
			continue
		}
		remaining = append(remaining, key)
	}
	sort.Strings(remaining)
	for _, key := range remaining {
		object = append(object, jsonx.Field{Key: key, Value: service[key]})
	}
	return object
}

// StatusDeployment mirrors status_deployment().
func (e *Executor) StatusDeployment(ctx context.Context, deploymentID string) (jsonx.Object, error) {
	if !contract.DeploymentPattern.MatchString(deploymentID) {
		return nil, contract.BadRequest("invalid_deployment_id", "deployment_id é inválido.", nil)
	}
	row, ok := e.store.GetDeployment(deploymentID)
	if !ok {
		return nil, contract.NotFound("deployment_not_found", "Deploy não encontrado.", nil)
	}
	result, err := RowToStatus(row)
	if err != nil {
		return nil, err
	}
	if row.Status == state.StatusRunning {
		services, _ := DeploymentServices(row)
		expected := map[string]bool{}
		for _, service := range services {
			if name := contract.PyStr(service["container_name"]); name != "" {
				expected[name] = true
			}
			if names, ok := service["dependency_containers"].([]any); ok {
				for _, name := range names {
					expected[contract.PyStr(name)] = true
				}
			}
		}
		active := map[string]bool{}
		for _, name := range splitLines(e.docker(ctx, 60*time.Second, "ps", "--format", "{{.Names}}").Stdout) {
			active[name] = true
		}
		missing := false
		for name := range expected {
			if !active[name] {
				missing = true
				break
			}
		}
		if missing {
			detail, _ := jsonx.Marshal(jsonx.O("code", "deployment_container_missing", "message", "Um container não está em execução."))
			row.Status = state.StatusFailed
			row.Error = json.RawMessage(detail)
			row.UpdatedAt = e.now().Unix()
			_ = e.store.PutDeployment(row)
			result = result.Set("status", state.StatusFailed)
		}
	}
	return result, nil
}

// DeactivateDeployment mirrors deactivate_deployment().
func (e *Executor) DeactivateDeployment(ctx context.Context, payload map[string]any) (any, error) {
	if err := requireExactKeys(payload, []string{"project_slug", "deployment_id", "reason"}); err != nil {
		return nil, contract.BadRequest("invalid_deactivation_request", "Pedido de desativação inválido.", nil)
	}
	slug := contract.PyStr(payload["project_slug"])
	deploymentID := contract.PyStr(payload["deployment_id"])
	reason := truncateRunes(contract.PyStr(payload["reason"]), 160)
	if !contract.SlugPattern.MatchString(slug) || !contract.DeploymentPattern.MatchString(deploymentID) || reason == "" {
		return nil, contract.BadRequest("invalid_deactivation_request", "Identidade da desativação inválida.", nil)
	}
	row, ok := e.store.GetDeployment(deploymentID)
	if !ok {
		return nil, contract.NotFound("deployment_not_found", "Deployment não encontrado.", nil)
	}
	if row.ProjectSlug != slug {
		return nil, contract.Conflict("deployment_project_mismatch", "Deployment pertence a outro projeto.", nil)
	}
	if row.Status == state.StatusInactive {
		return jsonx.O(
			"ok", true,
			"project_slug", slug,
			"deployment_id", deploymentID,
			"status", "inactive",
			"idempotent", true,
			"resourcesPreserved", true,
			"secretValuesIncluded", false,
		), nil
	}
	services, _ := DeploymentServices(row)
	bridges := splitLines(e.docker(ctx, 60*time.Second, "ps", "-a",
		"--filter", "label=org.cloudiff.publication-bridge=true",
		"--filter", "label=org.cloudiff.deployment="+deploymentID,
		"--format", "{{.Names}}").Stdout)
	stoppedBridges := []string{}
	for _, name := range bridges {
		if e.docker(ctx, 30*time.Second, "stop", name).OK() {
			stoppedBridges = append(stoppedBridges, name)
		}
	}
	stoppedServices := []string{}
	for _, service := range services {
		name := contract.PyStr(service["container_name"])
		if name != "" && e.docker(ctx, 60*time.Second, "stop", name).OK() {
			stoppedServices = append(stoppedServices, name)
		}
	}
	now := e.now().Unix()
	detail, _ := jsonx.Marshal(jsonx.O("reason", reason))
	row.Status = state.StatusInactive
	row.Error = json.RawMessage(detail)
	row.UpdatedAt = now
	if err := e.store.PutDeployment(row); err != nil {
		return nil, contract.InternalFailure()
	}
	_ = e.store.SetRuntimeStateStatus(deploymentID, state.StatusInactive, now)
	sort.Strings(stoppedServices)
	sort.Strings(stoppedBridges)
	return jsonx.O(
		"ok", true,
		"project_slug", slug,
		"deployment_id", deploymentID,
		"status", "inactive",
		"servicesStopped", stoppedServices,
		"bridgesStopped", stoppedBridges,
		"resourcesPreserved", true,
		"volumesRemoved", 0,
		"containersRemoved", 0,
		"secretValuesIncluded", false,
	), nil
}

// RemoveDeployment mirrors remove_deployment() (DELETE /v1/deployments/{id}).
func (e *Executor) RemoveDeployment(ctx context.Context, deploymentID, reason string) (any, error) {
	if !contract.DeploymentPattern.MatchString(deploymentID) {
		return nil, contract.BadRequest("invalid_deployment_id", "deployment_id inválido.", nil)
	}
	if reason == "" {
		reason = "removed"
	}
	row, ok := e.store.GetDeployment(deploymentID)
	if !ok {
		return jsonx.O(
			"ok", true,
			"deployment_id", deploymentID,
			"status", reason,
			"removed", true,
			"idempotent", true,
			"removed_at", e.now().Unix(),
		), nil
	}
	services, _ := DeploymentServices(row)
	dependencies := []string{}
	for _, service := range services {
		if names, ok := service["dependency_containers"].([]any); ok {
			for _, name := range names {
				dependencies = append(dependencies, contract.PyStr(name))
			}
		}
	}
	cleanup := e.cleanupResources(ctx, deploymentID, dependencies)
	now := e.now().Unix()
	_ = e.store.DeleteRuntimeStateByDeployment(deploymentID)
	if err := e.store.DeleteDeployment(deploymentID); err != nil {
		return nil, contract.InternalFailure()
	}
	result := jsonx.O(
		"ok", true,
		"deployment_id", deploymentID,
		"status", reason,
		"removed", true,
		"idempotent", false,
	)
	for _, field := range cleanup {
		result = result.Set(field.Key, field.Value)
	}
	return result.Set("removed_at", now), nil
}

// ProjectRuntimeState mirrors project_runtime_state().
func (e *Executor) ProjectRuntimeState(projectSlug, environment string) (any, error) {
	if !contract.SlugPattern.MatchString(projectSlug) {
		return nil, contract.BadRequest("invalid_project_slug", "project_slug é inválido.", nil)
	}
	if !contract.Environments[environment] {
		return nil, contract.BadRequest("invalid_environment", "environment deve ser homologation ou production.", nil)
	}
	row, ok := e.store.GetRuntimeState(projectSlug, environment)
	if !ok {
		return jsonx.O(
			"ok", true,
			"projectSlug", projectSlug,
			"environment", environment,
			"states", []any{},
			"count", 0,
			"secretValuesIncluded", false,
			"secretReferencesIncluded", false,
			"effectsExecuted", false,
		), nil
	}
	status := row.Status
	if deployment, exists := e.store.GetDeployment(row.DeploymentID); exists {
		status = deployment.Status
	}
	var variableNames any = map[string]any{}
	if row.VariableNamesJSON != "" {
		_ = json.Unmarshal([]byte(row.VariableNamesJSON), &variableNames)
	}
	stateObject := jsonx.O(
		"deploymentId", row.DeploymentID,
		"status", status,
		"configRevision", row.ConfigRevision,
		"configDigest", row.ConfigDigest,
		"toolchainDigest", row.ToolchainDigest,
		"buildEnvironmentDigest", row.BuildEnvironmentDigest,
		"runtimeEnvironmentDigest", row.RuntimeEnvironmentDigest,
		"environmentDigest", row.EnvironmentDigest,
		"buildJobId", row.BuildJobID,
		"variableNames", variableNames,
		"updatedAt", row.UpdatedAt,
	)
	return jsonx.O(
		"ok", true,
		"projectSlug", projectSlug,
		"environment", environment,
		"states", []any{stateObject},
		"count", 1,
		"secretValuesIncluded", false,
		"secretReferencesIncluded", false,
		"effectsExecuted", false,
	), nil
}

// requireExactKeys enforces the "set(payload) == {...}" checks.
func requireExactKeys(payload map[string]any, keys []string) error {
	if payload == nil {
		return fmt.Errorf("payload is not an object")
	}
	if len(payload) != len(keys) {
		return fmt.Errorf("unexpected keys")
	}
	for _, key := range keys {
		if _, ok := payload[key]; !ok {
			return fmt.Errorf("missing %s", key)
		}
	}
	return nil
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
