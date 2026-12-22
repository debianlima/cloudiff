// Package mcpserver is the Go port of server.py: the MCP shell HTTP endpoint
// (JSON-RPC over HTTP with SSE fallback), authorization, tool dispatch and the
// embedded OAuth provider wiring.
package mcpserver

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/config"
	"cloudiff.local/agents/mcp-shell-go/internal/httpx"
	"cloudiff.local/agents/mcp-shell-go/internal/logging"
	"cloudiff.local/agents/mcp-shell-go/internal/oauth"
	"cloudiff.local/agents/mcp-shell-go/internal/openbao"
	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

// Server is the http.Handler for the whole service.
type Server struct {
	Cfg          config.Config
	Log          *logging.Logger
	Provider     *oauth.Provider
	OpenBao      *openbao.Client
	SessionID    string
	Now          func() time.Time
	ServerHeader string
}

// New wires a server and generates the process-wide Mcp-Session-Id.
func New(cfg config.Config, log *logging.Logger, provider *oauth.Provider, ob *openbao.Client) *Server {
	sid := make([]byte, 16)
	_, _ = rand.Read(sid)
	return &Server{
		Cfg:          cfg,
		Log:          log,
		Provider:     provider,
		OpenBao:      ob,
		SessionID:    hex.EncodeToString(sid),
		Now:          time.Now,
		ServerHeader: "mcp-shell/1.0",
	}
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ServeHTTP mirrors BaseHTTPRequestHandler dispatch: only GET and POST exist.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.ServerHeader != "" {
		w.Header().Set("Server", s.ServerHeader)
	}
	switch r.Method {
	case http.MethodGet:
		s.handleGet(w, r)
	case http.MethodPost:
		s.handlePost(w, r)
	default:
		// Python Handler defines only do_GET/do_POST; anything else gets
		// BaseHTTPRequestHandler's 501 "Unsupported method".
		msg := fmt.Sprintf("Unsupported method ('%s')", r.Method)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(msg)))
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(msg))
	}
}

func (s *Server) rawPath(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

func (s *Server) remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func (s *Server) logRequest(r *http.Request, verb string) bool {
	authYes := strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.Log.Server(map[string]any{
		"event":  "req",
		"verb":   verb,
		"path":   s.rawPath(r),
		"ip":     s.remoteIP(r),
		"auth":   yesNo(authYes),
		"ua":     pyutil.Trunc(r.Header.Get("User-Agent"), 90),
		"accept": pyutil.Trunc(r.Header.Get("Accept"), 60),
	})
	return authYes
}

type protectedResourceResp struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

type healthResp struct {
	OK     bool   `json:"ok"`
	Server string `json:"server"`
	Host   string `json:"host"`
}

func healthNode() string {
	if runtime.GOOS == "windows" {
		if v := os.Getenv("COMPUTERNAME"); v != "" {
			return v
		}
		return "?"
	}
	h, err := os.Hostname()
	if err != nil {
		return "?"
	}
	return h
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	s.logRequest(r, "GET")
	if s.Provider.Handle(w, r, s.Cfg.Lookup) {
		return
	}
	raw := s.rawPath(r)
	if strings.TrimRight(raw, "/") == "/.well-known/oauth-protected-resource" {
		scopes := s.Cfg.StrListOr("oauth_scopes", oauth.DefaultScopes())
		resource := s.Cfg.StrOr("public_url", "")
		if resource == "" {
			resource = fmt.Sprintf("https://%s:%s/mcp",
				pyutil.String(s.Cfg.Lookup("bind")),
				pyutil.String(s.Cfg.Lookup("port")))
		}
		authServers := []string{s.Cfg.StrOr("auth_server_url", s.Cfg.StrGet("openbao_addr", ""))}
		httpx.WriteJSON(w, 200, protectedResourceResp{
			Resource:               resource,
			AuthorizationServers:   authServers,
			ScopesSupported:        scopes,
			BearerMethodsSupported: []string{"header"},
		}, nil)
		return
	}
	if raw == "/health" {
		httpx.WriteJSON(w, 200, healthResp{OK: true, Server: "mcp-shell", Host: healthNode()}, nil)
		return
	}
	httpx.WriteJSON(w, 405, map[string]any{"error": "method_not_allowed"}, nil)
}

func (s *Server) challenge() string {
	scopes := strings.Join(s.Cfg.StrListOr("oauth_scopes", oauth.DefaultScopes()), " ")
	resourceMetadata := s.Cfg.StrGet("resource_metadata", "https://desktop.example/.well-known/oauth-protected-resource")
	return fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, resourceMetadata, scopes)
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcErrorResponse struct {
	JSONRPC string   `json:"jsonrpc"`
	ID      any      `json:"id"`
	Error   rpcError `json:"error"`
}

type rpcResult struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Result  any    `json:"result"`
}

type toolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type capabilities struct {
	Tools toolsCapability `json:"tools"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeResult struct {
	ProtocolVersion any          `json:"protocolVersion"`
	Capabilities    capabilities `json:"capabilities"`
	ServerInfo      serverInfo   `json:"serverInfo"`
	Instructions    string       `json:"instructions"`
}

type contentItem struct {
	Type string `json:"type"`
	Text any    `json:"text"`
}

type toolCallResult struct {
	Content []contentItem `json:"content"`
	IsError bool          `json:"isError"`
}

// rpc mirrors Handler._rpc: clients that only accept text/event-stream get an
// SSE event; everyone else gets JSON.
func (s *Server) rpc(w http.ResponseWriter, r *http.Request, status int, payload any, extra map[string]string) {
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "text/event-stream") && !strings.Contains(accept, "application/json") {
		httpx.WriteSSE(w, status, payload, extra)
		return
	}
	httpx.WriteJSON(w, status, payload, extra)
}

func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	authYes := s.logRequest(r, "POST")
	if s.Provider.Handle(w, r, s.Cfg.Lookup) {
		return
	}
	rawPath := s.rawPath(r)
	if strings.TrimRight(rawPath, "/") != "/mcp" {
		httpx.WriteJSON(w, 404, map[string]any{"error": "not_found"}, nil)
		return
	}
	raw := httpx.ReadBody(r)
	if len(raw) == 0 {
		s.Log.Server(map[string]any{"event": "empty_body_unauth", "path": rawPath})
		httpx.WriteJSON(w, 401, map[string]any{"error": "missing_token"},
			map[string]string{"WWW-Authenticate": s.challenge()})
		return
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var msg map[string]any
	if err := dec.Decode(&msg); err != nil || msg == nil {
		head := raw
		if len(head) > 80 {
			head = head[:80]
		}
		s.Log.Server(map[string]any{
			"event": "parse_error",
			"bytes": len(raw),
			"te":    r.Header.Get("Transfer-Encoding"),
			"cl":    r.Header.Get("Content-Length"),
			"head":  decodeUTF8Replace(head),
		})
		httpx.WriteJSON(w, 400, rpcErrorResponse{
			JSONRPC: "2.0",
			ID:      nil,
			Error:   rpcError{Code: -32700, Message: "parse error"},
		}, nil)
		return
	}

	rpcID := msg["id"]
	methodRaw := msg["method"]
	method, _ := methodRaw.(string)
	params, _ := msg["params"].(map[string]any)
	var pv any
	if params != nil {
		pv = params["protocolVersion"]
	}
	s.Log.Server(map[string]any{
		"event":  "rpc",
		"method": methodRaw,
		"id":     rpcID,
		"pv":     pv,
		"auth":   yesNo(authYes),
	})

	if method == "initialize" {
		res := s.authorize(r)
		if !res.OK {
			s.Log.Server(map[string]any{"event": "denied", "reason": res.Reason, "method": method, "path": rawPath})
			httpx.WriteJSON(w, 401, map[string]any{"error": res.Reason},
				map[string]string{"WWW-Authenticate": s.challenge()})
			return
		}
		var pvOut any = "2025-06-18"
		if params != nil && pyutil.Truthy(params["protocolVersion"]) {
			pvOut = params["protocolVersion"]
		}
		s.rpc(w, r, 200, rpcResult{
			JSONRPC: "2.0",
			ID:      rpcID,
			Result: initializeResult{
				ProtocolVersion: pvOut,
				Capabilities:    capabilities{Tools: toolsCapability{ListChanged: false}},
				ServerInfo:      serverInfo{Name: "mcp-shell-cloudiff", Version: "1.0.0"},
				Instructions:    "MCP shell dos DCs CloudIFF. Ferramentas exigem token do cofre (OpenBao) com a policy mcp-shell.",
			},
		}, map[string]string{"Mcp-Session-Id": s.SessionID})
		return
	}
	if method == "notifications/initialized" {
		httpx.WriteEmpty(w, 202)
		return
	}

	res := s.authorize(r)
	if !res.OK {
		s.Log.Server(map[string]any{"event": "denied", "reason": res.Reason, "method": method, "path": rawPath})
		httpx.WriteJSON(w, 401, map[string]any{"error": res.Reason},
			map[string]string{"WWW-Authenticate": s.challenge()})
		return
	}

	switch method {
	case "tools/list":
		s.rpc(w, r, 200, rpcResult{
			JSONRPC: "2.0",
			ID:      rpcID,
			Result:  map[string]any{"tools": allTools()},
		}, nil)
	case "tools/call":
		var nameRaw any
		args := map[string]any{}
		if params != nil {
			nameRaw = params["name"]
			if a := params["arguments"]; pyutil.Truthy(a) {
				if m, ok := a.(map[string]any); ok {
					args = m
				}
			}
		}
		name := pyutil.String(nameRaw)
		outcome := s.toolCall(name, args, res.Policies, res.Meta)
		command := ""
		if v, ok := args["command"]; ok {
			command = pyutil.Trunc(pyutil.String(v), 200)
		}
		var exitVal any
		if cr, ok := outcome.Result.(commandResult); ok {
			exitVal = cr.ExitCode
		}
		var isErrLog any
		if outcome.HasText {
			isErrLog = outcome.IsError
		}
		s.Log.Server(map[string]any{
			"event":    "tool_call",
			"user":     res.Identity,
			"tool":     nameRaw,
			"command":  command,
			"exit":     exitVal,
			"is_error": isErrLog,
		})
		var text any
		var isError bool
		if outcome.HasText {
			text = outcome.Text
			isError = outcome.IsError
		} else {
			text = string(httpx.Marshal(outcome.Result))
			isError = false
		}
		s.rpc(w, r, 200, rpcResult{
			JSONRPC: "2.0",
			ID:      rpcID,
			Result: toolCallResult{
				Content: []contentItem{{Type: "text", Text: text}},
				IsError: isError,
			},
		}, nil)
	default:
		httpx.WriteJSON(w, 200, rpcErrorResponse{
			JSONRPC: "2.0",
			ID:      rpcID,
			Error:   rpcError{Code: -32601, Message: "method not found"},
		}, nil)
	}
}
