package preview

import (
	"sort"
	"strings"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
)

// The host release of the executor (u47-w1-durable-network-20260904, 659 lines)
// accepts contract extensions that the reference copy this build was made from
// does not contain: ephemeral MongoDB, per-service env-file, generated secrets
// and runtime variables (CONTRACT.md §10). The legacy executor ignores unknown
// payload keys, so a broker that already sends those fields would get a
// *successful* preview without the approved environment, secrets or database.
//
// Strict mode turns that silent breakage into a loud, typed refusal so a
// cutover canary fails at the first drifted payload instead of provisioning a
// half-configured preview. It is off by default: without it the wire behaviour
// is exactly the legacy one (unknown fields ignored).
var (
	topLevelExtensions = []string{
		"dependencies",
		"env_file",
		"env_files",
		"generated_secrets",
		"mongo",
		"mongodb",
		"runtime_variables",
		"secrets",
		"workspace_bridge",
		"workspace_bridges",
	}
	applicationExtensions = []string{
		"dependencies",
		"env",
		"env_file",
		"env_files",
		"generated_secrets",
		"image_profile",
		"mongo",
		"mongodb",
		"profile",
		"runtime_variables",
		"secrets",
	}
	// hostReleaseRoutes lists routes the host release (u47) is known to serve
	// and this build still does not implement (BLOCKED-HOST.md §2). Its last
	// entry, /v1/workspace-bridges, is now implemented by this build (bridge.go
	// and POST /v1/workspace-bridges in server.go), so the list is empty. The
	// mechanism stays so a newly documented u47-only route is counted instead
	// of silently looking like a typo; a name is never derived from a request.
	hostReleaseRoutes = []string{}
)

// UnsupportedExtensions lists the contract extensions present in a payload that
// this build cannot honour, sorted and deduplicated. Top-level keys are
// reported by name; per-application keys are reported as
// "applications[].<field>".
func UnsupportedExtensions(payload any) []string {
	object, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	found := map[string]struct{}{}
	for _, key := range topLevelExtensions {
		if _, present := object[key]; present {
			found[key] = struct{}{}
		}
	}
	switch applications := object["applications"].(type) {
	case []any:
		for _, raw := range applications {
			if item, ok := raw.(map[string]any); ok {
				collectApplicationExtensions(item, found)
			}
		}
	case []map[string]any:
		// Programmatic callers may build the list without going through a JSON
		// decoder; the drift detector must behave the same for both shapes.
		for _, item := range applications {
			collectApplicationExtensions(item, found)
		}
	}
	if len(found) == 0 {
		return nil
	}
	out := make([]string, 0, len(found))
	for key := range found {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func collectApplicationExtensions(item map[string]any, found map[string]struct{}) {
	for _, key := range applicationExtensions {
		if _, present := item[key]; present {
			found["applications[]."+key] = struct{}{}
		}
	}
}

// UnsupportedRoute reports whether a path belongs to a route that only the
// host release (u47) implements. The returned name is always a constant from
// hostReleaseRoutes — never the raw request path — so callers may use it as a
// bounded metric label and log value. Subpaths of a documented route are
// attributed to that route.
func UnsupportedRoute(path string) (string, bool) {
	for _, route := range hostReleaseRoutes {
		if path == route || strings.HasPrefix(path, route+"/") {
			return route, true
		}
	}
	return "", false
}

// strictExtensionError is the typed refusal used by strict mode.
func strictExtensionError(fields []string) *contract.Error {
	return contract.NewError("unsupported_contract_field",
		"O payload usa extensões de contrato não implementadas neste build.",
		422, map[string]any{"fields": fields})
}
