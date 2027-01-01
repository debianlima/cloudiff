# CONTRACT — mcp-shell-go

Contrato de fio equivalente ao `mcp-shell` Python (`server.py` +
`oauth_provider.py`). Porta e `bind` vêm do config (produção: `:9443` TLS).
Autenticação: `Authorization: Bearer <token>`.

## Rotas

Ordem de avaliação: rotas OAuth (quando `public_base` definido) → rotas do
servidor.

### OAuth embutido (`oauth_provider`)

| Método | Caminho | Resposta |
|---|---|---|
| GET | `/.well-known/oauth-protected-resource`, `/.well-known/oauth-protected-resource/mcp` | 200 `{resource, authorization_servers, scopes_supported, bearer_methods_supported}` |
| GET | `/.well-known/oauth-authorization-server`, `/.well-known/openid-configuration`, `/.well-known/oauth-authorization-server/mcp` | 200 metadados RFC 8414 (`issuer`, `authorization_endpoint`, `token_endpoint`, `registration_endpoint`, `userinfo_endpoint`, `jwks_uri`, `response_types_supported:["code"]`, `grant_types_supported:["authorization_code","refresh_token"]`, `code_challenge_methods_supported:["S256"]`, `token_endpoint_auth_methods_supported:["none"]`, `scopes_supported`) |
| GET | `/userinfo` | 200 `{sub,email,preferred_username}` (token local/opaco) ou payload do IdP; 401 `invalid_token`/`userinfo_failed`; 502 `userinfo_unreachable` |
| GET | `/authorize` | 302 para o IdP; 400 `invalid_client`/`invalid_request` (`detail: redirect_uri`); 502 `idp_discovery_failed` (Go) |
| GET | `/auth/callback` | 302 para o cliente (`code`, `state`, `iss`); 400 `invalid_state`/`upstream_token_failed`/erro do IdP; 502 `idp_discovery_failed` (Go) |
| POST | `/register` | 201 `{client_id:"dcr-<24hex>", client_id_issued_at, client_name, redirect_uris, grant_types, response_types, token_endpoint_auth_method:"none", scope}`; 400 `invalid_client_metadata`/`invalid_redirect_uri` |
| POST | `/token` | 200 `{access_token:"mcp_<43>", token_type:"Bearer", expires_in:3600, scope?, refresh_token?}`; 400 `invalid_grant` (`detail: redirect_uri|pkce`), `invalid_grant` (refresh); 502 `idp_discovery_failed` (Go) |

### Servidor MCP

| Método | Caminho | Resposta |
|---|---|---|
| GET | `/.well-known/oauth-protected-resource` (só se OAuth inativo) | 200 `{resource, authorization_servers, scopes_supported, bearer_methods_supported}` |
| GET | `/health` | 200 `{ok:true, server:"mcp-shell", host}` |
| GET | qualquer outro | 405 `{error:"method_not_allowed"}` |
| POST | qualquer caminho ≠ `/mcp` (rstrip `/`, query conta) | 404 `{error:"not_found"}` |
| POST | `/mcp` corpo vazio | 401 `{error:"missing_token"}` + `WWW-Authenticate: Bearer resource_metadata="...", scope="..."` |
| POST | `/mcp` JSON inválido | 400 `{jsonrpc:"2.0", id:null, error:{code:-32700, message:"parse error"}}` |
| POST | `/mcp` `initialize` | 200 (JSON ou SSE) `result:{protocolVersion, capabilities:{tools:{listChanged:false}}, serverInfo:{name:"mcp-shell-cloudiff", version:"1.0.0"}, instructions}` + `Mcp-Session-Id` (32 hex) |
| POST | `/mcp` `notifications/initialized` | 202, `Content-Length: 0` (sem auth) |
| POST | `/mcp` `tools/list` | 200 `result:{tools:[...]}` (requer auth) |
| POST | `/mcp` `tools/call` | 200 `result:{content:[{type:"text", text}], isError}` (requer auth) |
| POST | `/mcp` outro método | 200 `{jsonrpc:"2.0", id, error:{code:-32601, message:"method not found"}}` (requer auth) |
| outros verbos | qualquer | 501 (Python: HTML; Go: `text/plain`) |

SSE: `Accept` contém `text/event-stream` e não contém `application/json` →
`Content-Type: text/event-stream`, `Cache-Control: no-cache`, corpo
`event: message\ndata: <json>\n\n`. Aplicado a `initialize`, `tools/list` e
`tools/call` bem-sucedidos.

## Autenticação (ordem)

1. Sem `Bearer ` ou token vazio → `missing_token`.
2. JWT HS256 local (`local_jwt_secret`, `exp >= now`, `aud == public_base.rstrip("/") + "/mcp"`)
   **ou** token opaco `TOKENS` (não expirado) → autorizado; identidade `sub` ou
   `mcp-user`; `policies`/`groups` do token.
3. Token com 2 pontos → `POST {openbao}/v1/auth/{jwt_mount}/login`
   (`role=jwt_role`) → `auth.policies` precisa conter `required_policy`;
   identidade `metadata.username`/`display_name` ou `authentik-user`.
4. Outro token → `GET {openbao}/v1/auth/token/lookup-self` → `data.policies`
   precisa conter `required_policy`; identidade `meta.username`/`display_name`
   ou `openbao-token`.
5. Falhas: `invalid_token` / `policy_denied` → 401 `{error:<motivo>}` +
   `WWW-Authenticate`.

## Tools

| Nome | Argumento | Resultado (texto) |
|---|---|---|
| `run_shell` | `command` (string, min 1) | JSON `{exit_code, timed_out, duration_ms, output}`; exige `root_policy`; timeout → `exit_code=124`, `timed_out=true`; saída > `max_output` caracteres → corta + `\n...[truncado]` |
| `list_files` | `path` (string, min 1; default `/`) | JSON `{path, entries}` (ordenado, máx. 500); erro `list_files: ...` |
| `read_file` | `path` (string, min 1) | conteúdo UTF-8 (até 65536 bytes, `errors="replace"`); erro `read_file: ...` |
| desconhecido | — | `unknown tool: <nome>` |

Gate `access_groups` (se configurado): `meta.groups` ∩ `access_groups` **ou**
(`sub`/`email`/`preferred_username` normalizados) ∩ `root_users`; senão
`group required: <grupos ordenados separados por vírgula>`.

## Config (JSON)

`bind`*, `port`*, `openbao_addr`*, `required_policy` (`mcp-shell`),
`root_policy` (`mcp-shell-root`), `shell` (`/bin/bash`), `workdir` (`/root`),
`timeout` (`120`), `max_output` (`65536`), `tls_cert`, `tls_key`,
`local_jwt_secret`, `public_base`, `public_url`, `auth_server_url`,
`resource_metadata`, `oauth_scopes` (5 defaults), `access_groups`, `root_users`,
`admin_group`, `groups_claim` (`groups`), `idp_issuer`, `idp_client_id`,
`jwt_mount` (`jwt`), `jwt_role` (`mcp-user`).  (* obrigatórias no `--check`.)

## Logs

- stderr (`server`): `req`, `rpc`, `empty_body_unauth`, `parse_error`, `denied`,
  `tool_call`, `start`, `jwt_ok`, `jwt_exchange_fail` — campos + `ts`
  `YYYY-MM-DDTHH:MM:SS±HHMM`.
- stdout (`oauth`): `oauth_authorize`, `oauth_idp_error`, `oauth_idp_token_fail`,
  `oauth_callback_ok`, `oauth_dcr`, `oauth_token_ok` — `event`, `ts`, campos.

## Diferencas conhecidas

Ver seção "Lacunas de paridade" do `README.md` (JSON compacto, HEAD 501
content-type, texto de erro de SO, `Server` header, 502 em falha de discovery,
shell ausente 127, entradas não-dict, UTF-8 truncado, coerção de config,
chunked malformado, TLS defaults, shutdown, ordem de chaves no userinfo).
