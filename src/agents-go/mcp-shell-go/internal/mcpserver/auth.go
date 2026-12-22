package mcpserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"

	"cloudiff.local/agents/mcp-shell-go/internal/oauth"
	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

type authResult struct {
	OK       bool
	Identity string
	Reason   string
	Meta     map[string]any
	Policies []string
}

func toStringSlice(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			out = append(out, pyutil.String(e))
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	case string:
		if x == "" {
			return nil
		}
		return []string{x}
	case nil:
		return nil
	default:
		return []string{pyutil.String(x)}
	}
}

// verifyLocalJWT mirrors server._verify_local_jwt: HS256 with local_jwt_secret,
// exp check and aud == public_base + "/mcp" (RFC 8707 resource indicator).
func (s *Server) verifyLocalJWT(token string) map[string]any {
	secret := []byte(s.Cfg.StrOr("local_jwt_secret", ""))
	if len(secret) == 0 || strings.Count(token, ".") != 2 {
		return nil
	}
	parts := strings.Split(token, ".")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(parts[2])) {
		return nil
	}
	claims := oauth.DecodeJWTPayload(parts[1])
	if claims == nil {
		return nil
	}
	exp := pyutil.IntDefault(claims["exp"], 0)
	if exp < s.now().Unix() {
		return nil
	}
	aud := pyutil.String(orEmptyValue(claims["aud"]))
	expectedAud := strings.TrimRight(s.Cfg.StrOr("public_base", ""), "/") + "/mcp"
	if expectedAud != "" && aud != expectedAud {
		return nil
	}
	return claims
}

func orEmptyValue(v any) any {
	if !pyutil.Truthy(v) {
		return ""
	}
	return v
}

// authorize mirrors server.authorize: Bearer token accepted as (1) a local JWT
// signed with local_jwt_secret, (2) an opaque token issued by the embedded
// OAuth provider, (3) an Authentik JWT exchanged at OpenBao, or (4) a raw
// OpenBao token looked up with policies.
func (s *Server) authorize(r *http.Request) authResult {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return authResult{Reason: "missing_token", Meta: map[string]any{}}
	}
	token := strings.TrimSpace(auth[7:])
	if token == "" {
		return authResult{Reason: "missing_token", Meta: map[string]any{}}
	}
	local := s.verifyLocalJWT(token)
	if local == nil {
		local = s.Provider.LookupToken(token)
	}
	if local != nil {
		identity := "mcp-user"
		if v := local["sub"]; pyutil.Truthy(v) {
			identity = pyutil.String(v)
		}
		return authResult{
			OK:       true,
			Identity: identity,
			Meta:     local,
			Policies: toStringSlice(local["policies"]),
		}
	}
	requiredPolicy := s.Cfg.StrGet("required_policy", "mcp-shell")
	if strings.Count(token, ".") == 2 {
		info := s.OpenBao.Exchange(token)
		if info == nil {
			return authResult{Reason: "invalid_token", Meta: map[string]any{}}
		}
		policies := toStringSlice(info["policies"])
		if !pyutil.ContainsString(policies, requiredPolicy) {
			return authResult{Reason: "policy_denied", Meta: map[string]any{"policies": policies}}
		}
		identity := "authentik-user"
		if v := info["identity"]; pyutil.Truthy(v) {
			identity = pyutil.String(v)
		}
		return authResult{
			OK:       true,
			Identity: identity,
			Meta:     map[string]any{"policies": policies},
			Policies: policies,
		}
	}
	data := s.OpenBao.Lookup(token)
	if data == nil {
		return authResult{Reason: "invalid_token", Meta: map[string]any{}}
	}
	policies := toStringSlice(data["policies"])
	if !pyutil.ContainsString(policies, requiredPolicy) {
		return authResult{Reason: "policy_denied", Meta: map[string]any{"policies": policies}}
	}
	identity := "openbao-token"
	if meta, ok := data["meta"].(map[string]any); ok {
		if v := meta["username"]; pyutil.Truthy(v) {
			identity = pyutil.String(v)
		}
	}
	if identity == "openbao-token" {
		if v := data["display_name"]; pyutil.Truthy(v) {
			identity = pyutil.String(v)
		}
	}
	return authResult{
		OK:       true,
		Identity: identity,
		Meta:     map[string]any{"policies": policies},
		Policies: policies,
	}
}
