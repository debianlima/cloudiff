package contract

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// PublicationBridgeService is the subset of a deployment status the bridge
// renderer needs.
type PublicationBridgeService struct {
	Service       string
	Port          int
	ContainerName string
}

// PublicationBridgeStatus is the status document consumed by the renderer.
type PublicationBridgeStatus struct {
	Services []PublicationBridgeService
	Routes   []Route
}

var bridgeBackendPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,126}$`)

// RenderPublicationBridge mirrors _publication_bridge_config() byte for byte.
// expectedDeployment is optional ("" disables the exclusive-backend check).
func RenderPublicationBridge(status PublicationBridgeStatus, runtimeHost, expectedProject, expectedDeployment string) (string, error) {
	services := map[string]PublicationBridgeService{}
	for _, item := range status.Services {
		services[item.Service] = item
	}
	if len(services) == 0 || len(status.Routes) == 0 {
		return "", Conflict("publication_bridge_contract_invalid", "Deploy sem serviços ou rotas para publicação.", nil)
	}

	lines := []string{
		"pid /tmp/nginx.pid;",
		"worker_processes 1;",
		"events { worker_connections 256; }",
		"http {",
		"  access_log off;",
		"  error_log /dev/stderr warn;",
		"  client_body_temp_path /tmp/client_temp;",
		"  proxy_temp_path /tmp/proxy_temp;",
		"  fastcgi_temp_path /tmp/fastcgi_temp;",
		"  uwsgi_temp_path /tmp/uwsgi_temp;",
		"  scgi_temp_path /tmp/scgi_temp;",
		"  client_max_body_size 16m;",
		"  server {",
		"    listen 80;",
		"    location = /__cloudif_bridge_health { default_type application/json; return 200 '{\"ok\":true,\"service\":\"cloudif-publication-bridge\"}'; }",
	}

	hostValue := "$host"
	forwardedHostValue := "$host"
	if runtimeHost != "" {
		hostValue = runtimeHost
		forwardedHostValue = runtimeHost
	}
	common := []string{
		"      proxy_http_version 1.1;",
		"      proxy_set_header Host " + hostValue + ";",
		"      proxy_set_header X-Real-IP $remote_addr;",
		"      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;",
		"      proxy_set_header X-Forwarded-Proto $http_x_forwarded_proto;",
		"      proxy_set_header X-Forwarded-Host " + forwardedHostValue + ";",
		"      proxy_set_header Upgrade $http_upgrade;",
		"      proxy_set_header Connection \"upgrade\";",
	}

	routes := append([]Route(nil), status.Routes...)
	sort.SliceStable(routes, func(i, j int) bool {
		return len(routes[i].PathPrefix) > len(routes[j].PathPrefix)
	})
	for _, route := range routes {
		prefix := route.PathPrefix
		service := route.Service
		backend := services[service]
		if !strings.HasPrefix(prefix, "/") || backend.Service == "" || backend.Port < 1 || backend.Port > 65535 {
			return "", Conflict("publication_bridge_route_invalid", "Rota de publicação inválida.", nil)
		}
		if backend.ContainerName == service || !bridgeBackendPattern.MatchString(backend.ContainerName) {
			return "", Conflict("publication_bridge_backend_invalid", "Destino exclusivo do serviço não foi comprovado.", nil)
		}
		if expectedDeployment != "" && backend.ContainerName != ContainerName(expectedDeployment, service) {
			return "", Conflict("publication_bridge_backend_invalid", "Destino não pertence ao deployment selecionado.", nil)
		}
		target := fmt.Sprintf("http://%s:%d", backend.ContainerName, backend.Port)
		if prefix == "/" {
			lines = append(lines, "    location / {")
			lines = append(lines, common...)
			lines = append(lines, "      proxy_pass "+target+";")
			lines = append(lines, "    }")
			continue
		}
		exact := strings.TrimRight(prefix, "/")
		lines = append(lines, "    location = "+exact+" {")
		lines = append(lines, common...)
		if route.StripPrefix {
			lines = append(lines, "      proxy_pass "+target+"/;")
		} else {
			lines = append(lines, "      proxy_pass "+target+";")
		}
		lines = append(lines, "    }")
		lines = append(lines, "    location ^~ "+exact+"/ {")
		lines = append(lines, common...)
		if route.StripPrefix {
			lines = append(lines, "      proxy_pass "+target+"/;")
		} else {
			lines = append(lines, "      proxy_pass "+target+";")
		}
		lines = append(lines, "    }")
	}
	lines = append(lines, "  }", "}")
	return strings.Join(lines, "\n") + "\n", nil
}

// ContainerName mirrors container_name(): cloudif-<dep with _ replaced>-<service>.
func ContainerName(deploymentID, service string) string {
	return "cloudif-" + strings.ReplaceAll(deploymentID, "_", "-") + "-" + service
}

// NetworkName mirrors network_name().
func NetworkName(deploymentID string) string {
	return "cloudif-" + strings.ReplaceAll(deploymentID, "_", "-")
}

// EgressNetworkName mirrors egress_network_name().
func EgressNetworkName(deploymentID string) string {
	return NetworkName(deploymentID) + "-egress"
}
