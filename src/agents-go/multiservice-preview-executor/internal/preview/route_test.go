package preview_test

import (
	"testing"

	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

func routeServices() []state.Service {
	return []state.Service{
		{Service: "web", HostPort: 41000},
		{Service: "api", HostPort: 41001},
	}
}

func TestMatchRouteLongestPrefixAndStrip(t *testing.T) {
	routes := []state.Route{
		{PathPrefix: "/api", Service: "api", StripPrefix: true},
		{PathPrefix: "/", Service: "web", StripPrefix: false},
	}
	cases := []struct {
		path    string
		service string
		target  string
	}{
		{"/api/health", "api", "/health"},
		{"/api", "api", "/"},
		{"/api/", "api", "/"},
		{"/api/nested/x", "api", "/nested/x"},
		{"/apiary", "web", "/apiary"},
		{"/", "web", "/"},
		{"/assets/app.js", "web", "/assets/app.js"},
	}
	for _, testCase := range cases {
		service, target, err := preview.MatchRoute(routes, routeServices(), testCase.path)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", testCase.path, err)
		}
		if service.Service != testCase.service || target != testCase.target {
			t.Fatalf("%s: got (%s,%s), want (%s,%s)", testCase.path, service.Service, target, testCase.service, testCase.target)
		}
	}
}

func TestMatchRouteWithoutStripKeepsPath(t *testing.T) {
	routes := []state.Route{{PathPrefix: "/", Service: "web"}}
	service, target, err := preview.MatchRoute(routes, routeServices(), "/deep/path?q=1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if service.Service != "web" || target != "/deep/path?q=1" {
		t.Fatalf("got (%s,%s)", service.Service, target)
	}
}

func TestMatchRouteNotFound(t *testing.T) {
	routes := []state.Route{{PathPrefix: "/api", Service: "api", StripPrefix: true}}
	_, _, err := preview.MatchRoute(routes, routeServices(), "/other")
	requireContractError(t, err, "preview_route_not_found", 404)
}

func TestMatchRouteServiceMissing(t *testing.T) {
	routes := []state.Route{{PathPrefix: "/api", Service: "ghost", StripPrefix: true}}
	_, _, err := preview.MatchRoute(routes, routeServices(), "/api/x")
	requireContractError(t, err, "preview_service_not_found", 404)
}

func TestDeterministicResourceNames(t *testing.T) {
	previewID := "pv_0123456789abcdef01234567"
	if got := preview.NetworkName(previewID); got != "cloudif-pv-0123456789abcdef01234567" {
		t.Fatalf("unexpected network name %q", got)
	}
	if got := preview.ContainerName(previewID, "web"); got != "cloudif-pv-0123456789abcdef01234567-web" {
		t.Fatalf("unexpected container name %q", got)
	}
}
