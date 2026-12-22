package oauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"time"

	"cloudiff.local/agents/mcp-shell-go/internal/pyutil"
)

// ConfigFunc mirrors oauth_provider's cfg callable (lambda k: CONFIG.get(k)).
type ConfigFunc func(string) any

// DefaultScopes is the fallback oauth_scopes list.
func DefaultScopes() []string {
	return []string{"openid", "profile", "email", "mcp", "offline_access"}
}

func cfgStr(cfg ConfigFunc, key string) string {
	v := cfg(key)
	if !pyutil.Truthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return pyutil.String(v)
}

func baseOf(cfg ConfigFunc) string {
	return strings.TrimRight(cfgStr(cfg, "public_base"), "/")
}

// scopes mirrors _scopes(cfg): cfg("oauth_scopes") or [5 defaults].
func scopes(cfg ConfigFunc) []string {
	v := cfg("oauth_scopes")
	if !pyutil.Truthy(v) {
		return DefaultScopes()
	}
	switch x := v.(type) {
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = pyutil.String(e)
		}
		return out
	case []string:
		out := make([]string, len(x))
		copy(out, x)
		return out
	case string:
		return []string{x}
	default:
		return []string{pyutil.String(x)}
	}
}

func scopesJoined(cfg ConfigFunc) string {
	return strings.Join(scopes(cfg), " ")
}

func b64url(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func newTokenURLSafe(r io.Reader, n int) (string, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return b64url(buf), nil
}

func newTokenHex(r io.Reader, n int) (string, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return hexEncode(buf), nil
}

func hexEncode(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, c := range b {
		out[i*2] = digits[c>>4]
		out[i*2+1] = digits[c&0x0f]
	}
	return string(out)
}

// pkce mirrors _pkce(): verifier = base64url(48 random bytes),
// challenge = base64url(sha256(verifier)).
func pkce(r io.Reader) (verifier, challenge string, err error) {
	verifier, err = newTokenURLSafe(r, 48)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	return verifier, b64url(sum[:]), nil
}

// PKCEChallenge computes the S256 challenge for a verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return b64url(sum[:])
}

func decodeJWTPayload(body string) map[string]any {
	if m := len(body) % 4; m != 0 {
		body += strings.Repeat("=", 4-m)
	}
	var raw []byte
	var err error
	if raw, err = base64.URLEncoding.DecodeString(body); err != nil {
		if raw, err = base64.StdEncoding.DecodeString(body); err != nil {
			return nil
		}
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	return claims
}

// DecodeJWTPayload decodes an unpadded base64url JWT payload into claims.
func DecodeJWTPayload(body string) map[string]any {
	return decodeJWTPayload(body)
}

// ClaimsFromIDToken mirrors _claims_from_id_token: decodes the payload without
// verifying the signature (the IdP token endpoint already returned it over
// TLS). Any error yields an empty map.
func ClaimsFromIDToken(idToken string) map[string]any {
	if idToken == "" || strings.Count(idToken, ".") != 2 {
		return map[string]any{}
	}
	parts := strings.Split(idToken, ".")
	claims := decodeJWTPayload(parts[1])
	if claims == nil {
		return map[string]any{}
	}
	return claims
}

// claimGroups mirrors `groups = claims.get(claim) or []` followed by
// `if not isinstance(groups, list): groups = [groups]`. Returned as []any so
// the stored token keeps the original JSON values.
func claimGroups(claims map[string]any, claim string) []any {
	raw := claims[claim]
	if !pyutil.Truthy(raw) {
		return []any{}
	}
	switch x := raw.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	default:
		return []any{raw}
	}
}

// PoliciesFor mirrors _policies_for: always mcp-shell, plus mcp-shell-root when
// the admin group is present or an identity matches root_users.
func PoliciesFor(cfg ConfigFunc, claims map[string]any) []string {
	pol := []string{"mcp-shell"}
	rootGroup := strings.TrimSpace(cfgStr(cfg, "admin_group"))
	var rootUsers []string
	if raw, ok := cfg("root_users").([]any); ok {
		for _, x := range raw {
			s := strings.TrimSpace(pyutil.String(x))
			if s != "" {
				rootUsers = append(rootUsers, s)
			}
		}
	} else if raw, ok := cfg("root_users").([]string); ok {
		for _, x := range raw {
			s := strings.TrimSpace(x)
			if s != "" {
				rootUsers = append(rootUsers, s)
			}
		}
	}
	groupsClaim := "groups"
	if v := cfg("groups_claim"); pyutil.Truthy(v) {
		groupsClaim = pyutil.String(v)
	}
	groupsRaw := claimGroups(claims, groupsClaim)
	groups := make([]string, len(groupsRaw))
	for i, g := range groupsRaw {
		groups[i] = pyutil.String(g)
	}
	idents := []string{
		pyutil.String(orEmpty(claims["sub"])),
		pyutil.String(orEmpty(claims["email"])),
		pyutil.String(orEmpty(claims["preferred_username"])),
	}
	isRoot := (rootGroup != "" && pyutil.ContainsString(groups, rootGroup)) || pyutil.Intersects(idents, rootUsers)
	if isRoot {
		pol = append(pol, "mcp-shell-root")
	}
	return pol
}

func orEmpty(v any) any {
	if !pyutil.Truthy(v) {
		return ""
	}
	return v
}

// VerifyLocal mirrors oauth_provider._verify_local: HS256 signature and exp
// only (no audience check; server._verify_local_jwt adds the aud check).
func VerifyLocal(cfg ConfigFunc, token string, now time.Time) map[string]any {
	secret := []byte(cfgStr(cfg, "local_jwt_secret"))
	if len(secret) == 0 || strings.Count(token, ".") != 2 {
		return nil
	}
	parts := strings.Split(token, ".")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	expected := b64url(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(parts[2])) {
		return nil
	}
	claims := decodeJWTPayload(parts[1])
	if claims == nil {
		return nil
	}
	exp := pyutil.IntDefault(claims["exp"], 0)
	if exp < now.Unix() {
		return nil
	}
	return claims
}

type signClaims struct {
	Iss      string   `json:"iss"`
	Aud      string   `json:"aud"`
	Sub      string   `json:"sub"`
	Email    any      `json:"email"`
	Iat      int64    `json:"iat"`
	Exp      int64    `json:"exp"`
	Policies []string `json:"policies"`
	Groups   []string `json:"groups"`
}

// Sign mirrors _sign: HS256 JWT with aud = public_base + "/mcp" (RFC 8707).
func Sign(cfg ConfigFunc, sub string, email any, ttl int, policies, groups []string, now time.Time) (string, error) {
	secret := []byte(cfgStr(cfg, "local_jwt_secret"))
	if len(secret) == 0 {
		return "", errNoSecret
	}
	if len(policies) == 0 {
		policies = []string{"mcp-shell"}
	}
	if groups == nil {
		groups = []string{}
	}
	base := baseOf(cfg)
	header := b64url([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims := signClaims{
		Iss:      base,
		Aud:      base + "/mcp",
		Sub:      sub,
		Email:    email,
		Iat:      now.Unix(),
		Exp:      now.Unix() + int64(ttl),
		Policies: policies,
		Groups:   groups,
	}
	bodyJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	body := b64url(bodyJSON)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(header + "." + body))
	sig := b64url(mac.Sum(nil))
	return header + "." + body + "." + sig, nil
}

var errNoSecret = &signError{"local_jwt_secret ausente"}

type signError struct{ msg string }

func (e *signError) Error() string { return e.msg }

// randReader is replaceable in tests.
var randReader io.Reader = rand.Reader
