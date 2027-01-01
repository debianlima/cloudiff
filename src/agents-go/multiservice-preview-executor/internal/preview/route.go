package preview

import (
	"sort"
	"strings"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

// MatchRoute selects the longest matching path prefix and returns the target
// service plus the upstream path (applying stripPrefix). It mirrors
// route_target() of the reference executor.
func MatchRoute(routes []state.Route, services []state.Service, path string) (state.Service, string, *contract.Error) {
	ordered := append([]state.Route(nil), routes...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return len(ordered[i].PathPrefix) > len(ordered[j].PathPrefix)
	})
	var selected *state.Route
	for index := range ordered {
		route := ordered[index]
		prefix := route.PathPrefix
		if prefix == "/" || path == prefix || strings.HasPrefix(path, strings.TrimRight(prefix, "/")+"/") {
			selected = &route
			break
		}
	}
	if selected == nil {
		return state.Service{}, "", contract.NotFound("preview_route_not_found", "Nenhuma rota do preview corresponde ao caminho.")
	}
	var service state.Service
	found := false
	for _, candidate := range services {
		if candidate.Service == selected.Service {
			service = candidate
			found = true
			break
		}
	}
	if !found {
		return state.Service{}, "", contract.NotFound("preview_service_not_found", "O serviço da rota não está disponível.")
	}
	target := path
	if selected.StripPrefix && selected.PathPrefix != "/" {
		target = strings.TrimPrefix(path, selected.PathPrefix)
		if target == "" {
			target = "/"
		}
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
	}
	return service, target, nil
}

// NetworkName is the deterministic internal network name of a preview.
func NetworkName(previewID string) string {
	return "cloudif-" + strings.ReplaceAll(previewID, "_", "-")
}

// ContainerName is the deterministic container name of one preview service.
func ContainerName(previewID, service string) string {
	return NetworkName(previewID) + "-" + service
}
