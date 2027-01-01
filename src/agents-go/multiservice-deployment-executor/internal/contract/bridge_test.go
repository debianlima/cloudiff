package contract

import (
	"strings"
	"testing"
)

// goldenBridgeConfig is the exact output of the reference implementation:
//
//	_publication_bridge_config(status, "", "demo", "dep_abc")
//
// generated from cloudif-multiservice-deployment-executor.py (release
// t074-apponly-v2-20261205) with routes "/" (web:3000) and "/api" (api:4000,
// stripPrefix=true).
const goldenBridgeConfig = `pid /tmp/nginx.pid;
worker_processes 1;
events { worker_connections 256; }
http {
  access_log off;
  error_log /dev/stderr warn;
  client_body_temp_path /tmp/client_temp;
  proxy_temp_path /tmp/proxy_temp;
  fastcgi_temp_path /tmp/fastcgi_temp;
  uwsgi_temp_path /tmp/uwsgi_temp;
  scgi_temp_path /tmp/scgi_temp;
  client_max_body_size 16m;
  server {
    listen 80;
    location = /__cloudif_bridge_health { default_type application/json; return 200 '{"ok":true,"service":"cloudif-publication-bridge"}'; }
    location = /api {
      proxy_http_version 1.1;
      proxy_set_header Host $host;
      proxy_set_header X-Real-IP $remote_addr;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $http_x_forwarded_proto;
      proxy_set_header X-Forwarded-Host $host;
      proxy_set_header Upgrade $http_upgrade;
      proxy_set_header Connection "upgrade";
      proxy_pass http://cloudif-dep-abc-api:4000/;
    }
    location ^~ /api/ {
      proxy_http_version 1.1;
      proxy_set_header Host $host;
      proxy_set_header X-Real-IP $remote_addr;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $http_x_forwarded_proto;
      proxy_set_header X-Forwarded-Host $host;
      proxy_set_header Upgrade $http_upgrade;
      proxy_set_header Connection "upgrade";
      proxy_pass http://cloudif-dep-abc-api:4000/;
    }
    location / {
      proxy_http_version 1.1;
      proxy_set_header Host $host;
      proxy_set_header X-Real-IP $remote_addr;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $http_x_forwarded_proto;
      proxy_set_header X-Forwarded-Host $host;
      proxy_set_header Upgrade $http_upgrade;
      proxy_set_header Connection "upgrade";
      proxy_pass http://cloudif-dep-abc-web:3000;
    }
  }
}
`

func TestRenderPublicationBridgeMatchesReference(t *testing.T) {
	status := PublicationBridgeStatus{
		Services: []PublicationBridgeService{
			{Service: "web", Port: 3000, ContainerName: "cloudif-dep-abc-web"},
			{Service: "api", Port: 4000, ContainerName: "cloudif-dep-abc-api"},
		},
		Routes: []Route{
			{PathPrefix: "/", Service: "web"},
			{PathPrefix: "/api", Service: "api", StripPrefix: true},
		},
	}
	rendered, err := RenderPublicationBridge(status, "", "demo", "dep_abc")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if rendered != goldenBridgeConfig {
		t.Fatalf("bridge config diverged from reference\n--- got ---\n%s\n--- want ---\n%s", rendered, goldenBridgeConfig)
	}
}

func TestRenderPublicationBridgeRuntimeHost(t *testing.T) {
	status := PublicationBridgeStatus{
		Services: []PublicationBridgeService{{Service: "web", Port: 3000, ContainerName: "cloudif-dep-abc-web"}},
		Routes:   []Route{{PathPrefix: "/", Service: "web"}},
	}
	rendered, err := RenderPublicationBridge(status, "7.cloudiff.duckdns.org", "demo", "dep_abc")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(rendered, "proxy_set_header Host 7.cloudiff.duckdns.org;") {
		t.Fatalf("runtime host not applied:\n%s", rendered)
	}
}

func TestRenderPublicationBridgeRejectsGenericBackend(t *testing.T) {
	_, err := RenderPublicationBridge(PublicationBridgeStatus{
		Services: []PublicationBridgeService{{Service: "web", Port: 3000, ContainerName: "web"}},
		Routes:   []Route{{PathPrefix: "/", Service: "web"}},
	}, "", "demo", "")
	typed, ok := AsError(err)
	if !ok || typed.Code != "publication_bridge_backend_invalid" || typed.Status != 409 {
		t.Fatalf("generic backend must be rejected, got %v", err)
	}
}

func TestRenderPublicationBridgeRejectsForeignDeployment(t *testing.T) {
	_, err := RenderPublicationBridge(PublicationBridgeStatus{
		Services: []PublicationBridgeService{{Service: "web", Port: 3000, ContainerName: "cloudif-dep-other-web"}},
		Routes:   []Route{{PathPrefix: "/", Service: "web"}},
	}, "", "demo", "dep_abc")
	typed, ok := AsError(err)
	if !ok || typed.Code != "publication_bridge_backend_invalid" {
		t.Fatalf("foreign backend must be rejected, got %v", err)
	}
}

func TestNamesMatchReference(t *testing.T) {
	if ContainerName("dep_abc", "web") != "cloudif-dep-abc-web" {
		t.Fatal("container name mismatch")
	}
	if NetworkName("dep_abc") != "cloudif-dep-abc" || EgressNetworkName("dep_abc") != "cloudif-dep-abc-egress" {
		t.Fatal("network name mismatch")
	}
}
