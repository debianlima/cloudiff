# mcp-shell-go (Go)

Porta em Go do `mcp-shell` Python (`server.py` 479 linhas + `oauth_provider.py`
468 linhas) que roda na **edge-19** em `/opt/mcp-shell` (`:9443`, TLS, MCP shell
com tools `run_shell`, `list_files`, `read_file`, OAuth embutido para ChatGPT
web). Implementação paralela, **sem deploy e sem tocar em produção**; o Python
continua intacto e é o baseline/rollback. ADR que autoriza Go:
`C:/Users/aluno/pgh-work/cloudiff-go/ADR-0001-GO-AGENTS.md`.

- Go: **1.26.3**, somente biblioteca padrão (sem `go.sum`, sem dependências).
- Fontes de referência (pré-estudo): `C:/Users/aluno/AppData/Local/hermes/cache/scratch/mcp-shell-server.py`
  e `C:/Users/aluno/AppData/Local/hermes/cache/scratch/mcp-shell-oauth.py`.
- Evidências: `evidence/` (testes, benchmark Go, benchmark Go×Python, sonda de
  paridade). Plano de cutover/rollback: `MIGRATION.md`. Contrato: `CONTRACT.md`.
  Última validação: `VALIDATION.md`.

## Pré-estudo (o que foi mapeado antes de codar)

### 1. Responsabilidades do `server.py`

| Bloco | Comportamento original |
|---|---|
| CLI | `--config PATH` (obrigatório) e `--check`; `--check` exige `bind`, `port`, `openbao_addr`, imprime `config ok: {...}` e sai 0; falta de chave imprime `config invalida: falta <k>` no stderr e sai 2. |
| Config | JSON único carregado em `CONFIG`; todos os acessos via `.get(k, default)` / `or`, sem validação de tipos. |
| Log | JSON-lines no **stderr** (`log_event`: campos + `ts` `%Y-%m-%dT%H:%M:%S%z`). Eventos: `req`, `rpc`, `empty_body_unauth`, `parse_error`, `denied`, `tool_call`, `start`, `jwt_ok`, `jwt_exchange_fail`. |
| OpenBao lookup | `GET {openbao}/v1/auth/token/lookup-self` com `X-Vault-Token`, timeout 5 s, cache por token de **30 s**; qualquer erro → `None` (não cacheia). |
| OpenBao exchange | `POST {openbao}/v1/auth/{jwt_mount}/login` JSON `{"role","jwt"}`, timeout 6 s; cache por SHA-256 do JWT por `min(lease_duration, 300)` s (0 → 300); lê `auth.policies` e `auth.metadata.username`/`auth.display_name`; loga `jwt_ok`/`jwt_exchange_fail`. |
| JWT local | HS256 com `local_jwt_secret`; `exp >= agora`; `aud == public_base.rstrip("/") + "/mcp"` (mesmo com `public_base` vazio, exige `/mcp`). |
| `authorize` | `Bearer` → JWT local **ou** token opaco do OAuth embutido → se JWT (2 pontos) troca no OpenBao → senão lookup OpenBao. Policy obrigatória `mcp-shell` (config `required_policy`); falhas: `missing_token`, `invalid_token`, `policy_denied`. Identidade: `sub` / `email` / `username` / `display_name` com fallbacks `mcp-user`, `authentik-user`, `openbao-token`. |
| `run_command` | `shell -lc command` (default `/bin/bash`), stdout+stderr juntos; em Unix **env fixo** `PATH=...:/bin` + `HOME=/root` e `cwd=workdir` (default `/root`); timeout → mata, `exit_code=124`, `timed_out=true`; saída truncada por **caracteres** em `max_output` (default 65536) + `\n...[truncado]`; `duration_ms`. |
| TOOLS | `run_shell{command}` (descrição cita política root), `list_files{path}`, `read_file{path}` — mesmos nomes, ordem, descrições pt-BR e `inputSchema` (`additionalProperties: false`, `minLength: 1`). |
| `tool_call` | Gate opcional `access_groups` (interseção com `meta.groups` OU identidades `sub/email/preferred_username` em `root_users` case-insensitive) → `group required: <sorted,>`; `run_shell` exige `root_policy` (default `mcp-shell-root`); `list_files` ordena e corta em 500; `read_file` lê 65536 bytes e decodifica UTF-8 com `errors="replace"`; erros com prefixo `list_files: `/`read_file: `; tool desconhecido `unknown tool: <n>`. |
| HTTP | `protocol_version=HTTP/1.1`, `Server: mcp-shell/1.0`; só `do_GET`/`do_POST` (demais → 501). `_json` com `Content-Type: application/json; charset=utf-8` e `Content-Length`. `_rpc` responde SSE `event: message\ndata: <json>\n\n` quando `Accept` tem `text/event-stream` e **não** tem `application/json`. `_read_body` aceita `Content-Length` e `Transfer-Encoding: chunked`. |
| GET | OAuth primeiro; `/.well-known/oauth-protected-resource` (fallback quando OAuth inativo: `resource` = `public_url` ou `https://{bind}:{port}/mcp`, `authorization_servers` = `[auth_server_url or openbao_addr]`); `/health` → `{ok, server:"mcp-shell", host}`; resto 405. |
| POST | OAuth primeiro; qualquer path ≠ `/mcp` → 404; corpo vazio → 401 `missing_token` + `WWW-Authenticate: Bearer resource_metadata="...", scope="..."`; JSON inválido → 400 JSON-RPC `-32700`; `initialize` (autoriza, ecoa `protocolVersion` ou `2025-06-18`, `Mcp-Session-Id` de 16 bytes hex por processo); `notifications/initialized` → 202 sem auth; `tools/list`, `tools/call`, método desconhecido → `-32601`. |
| TLS | Se `tls_cert` **e** `tls_key`, `ssl.SSLContext(PROTOCOL_TLS_SERVER)` envolvendo o socket (Python 3.11: mínimo TLS 1.2). |

### 2. Responsabilidades do `oauth_provider.py` (Authorization Server embutido)

| Rota | Comportamento |
|---|---|
| `GET /.well-known/oauth-protected-resource[/mcp]` | `{resource: base+"/mcp", authorization_servers:[base], scopes_supported, bearer_methods_supported:["header"]}` (só quando `public_base` definido). |
| `GET /.well-known/oauth-authorization-server`, `/openid-configuration`, `.../mcp` | Metadados RFC 8414; `jwks_uri` vem de `_discovery(idp_issuer)` (vazio em falha). |
| `POST /register` | DCR RFC 7591: `redirect_uris` lista não vazia → `201` com `client_id: dcr-<24 hex>`, `client_id_issued_at`, `client_name` (default `ChatGPT MCP`), `grant_types`, `response_types:["code"]`, `token_endpoint_auth_method:"none"`, `scope`. |
| `GET /authorize` | Cliente DCR: `redirect_uri` precisa estar na lista; cliente desconhecido: apenas `https://chatgpt.com/...`; gera PKCE próprio (48 bytes → 64 chars) e `state` (24 bytes → 32 chars); guarda `PENDING` com `client_challenge`; 302 para `authorization_endpoint` do IdP com `client_id=idp_client_id`, `redirect_uri=base+"/auth/callback"`, `scope`, `state`, `code_challenge`, `code_challenge_method=S256`. |
| `GET /auth/callback` | `error` → 400; consome `PENDING[state]` (state inválido → 400 `invalid_state`); troca `code` no `token_endpoint` do IdP com `code_verifier`; falha → 400 `upstream_token_failed`; gera `our_code` (32 bytes → 43 chars) e guarda `CODES` com `access_token`, `id_token`, `refresh_token`, `client_challenge`, `redirect_uri`; 302 para o cliente com `code`, `state`, `iss` (`&` se `redirect_uri` já tem `?`). |
| `POST /token` | `urlencoded`; `_discovery` é chamado **sempre** (mesmo grant inválido). `authorization_code`: consome `CODES`, valida `redirect_uri` (se enviado) e S256 do `code_verifier`; emite token opaco `mcp_<43 chars>` guardado com `sub/email/policies/groups` e TTL 3600 s; devolve `scope` e `refresh_token` do IdP quando presentes; erro → `invalid_grant` com `detail: redirect_uri|pkce`. `refresh_token`: repassa ao IdP com `client_id=idp_client_id`; se o IdP devolver `id_token`, recalcula identidade/policies/groups; senão usa o registro `REFRESH` ou defaults (`mcp-shell`, `mcp-user`); falha → 400 `invalid_grant`. |
| `GET /userinfo` | Token local (JWT HS256 do próprio serviço ou opaco `TOKENS`) → `{sub, email, preferred_username: sub}`; senão repassa ao `userinfo_endpoint` do IdP (401 → mesmo código com `userinfo_failed`; rede/parse → 502 `userinfo_unreachable`; sem bearer/URL → 401 `invalid_token`). |
| Policies locais | `mcp-shell` sempre; `mcp-shell-root` se `admin_group` estiver em `claims[groups_claim]` (default `groups`, aceita string ou lista) ou identidade em `root_users` (comparação exata; server faz lowercase). |
| Logs | JSON-lines no **stdout** (`event`, `ts`, campos): `oauth_authorize`, `oauth_idp_error`, `oauth_idp_token_fail`, `oauth_callback_ok`, `oauth_dcr`, `oauth_token_ok`. |
| Estado | Tudo em memória (`CLIENTS`, `PENDING`, `CODES`, `TOKENS`, `REFRESH`), `TTL=600` gravado mas **não verificado** em `PENDING`/`CODES` no Python; `TOKENS` expira em `lookup_token`. Reinício perde tudo. |

### 3. Configuração (todas as chaves lidas pelo Python)

| Chave | Default / uso |
|---|---|
| `bind`, `port`, `openbao_addr` | obrigatórias (`--check`); `port` aceita número ou string. |
| `required_policy` | `mcp-shell` — policy mínima para tokens OpenBao/exchange. |
| `root_policy` | `mcp-shell-root` — exigida por `run_shell`. |
| `shell` / `workdir` / `timeout` / `max_output` | `/bin/bash`; `/root` (só Unix); `120`; `65536`. |
| `tls_cert`, `tls_key` | se ambos não vazios → TLS. |
| `local_jwt_secret` | segredo HS256 dos JWTs locais (`oauth_provider._sign` e validação no server). |
| `public_base` | base HTTPS pública; ativa todo o OAuth embutido; `aud` esperado = `public_base + "/mcp"`. |
| `public_url`, `auth_server_url`, `resource_metadata`, `oauth_scopes` | payload do fallback `/.well-known/oauth-protected-resource`, header `WWW-Authenticate` e scope padrão (`openid profile email mcp offline_access`). |
| `access_groups`, `root_users`, `admin_group` | gate de grupos do `tool_call` e cálculo de root no OAuth local. |
| `groups_claim` | `groups` — claim de grupos do `id_token`. |
| `idp_issuer`, `idp_client_id` | endpoints OIDC do Authentik e client_id público usado no `/authorize` e nas trocas de token. |
| `jwt_mount`, `jwt_role` | `jwt`, `mcp-user` — exchange de JWT Authentik no OpenBao. |

### 4. Constantes observadas

`_LOOKUP_TTL=30s`, lookup timeout `5s`, exchange timeout `6s`, lease cap `300s`,
OAuth `TTL=600s` (só gravado), access token `3600s`, HTTP do IdP `15s`,
`Mcp-Session-Id` = 16 bytes hex por processo, `state` 24 bytes → 32 chars,
`code` 32 bytes → 43 chars, verifier 48 bytes → 64 chars, challenge 43 chars,
`dcr-` + 24 hex.

### 5. Descobertas do baseline (sonda real contra Python 3.11.15)

- `HEAD` não é implementado no `Handler` (não existe `do_HEAD`); o
  `BaseHTTPRequestHandler` responde **501 HTML** (`text/html;charset=utf-8`).
  O `oauth_provider` até aceita `HEAD`, mas é inalcançável no Python.
- `POST /mcp?x=1` (query string) → 404, porque o Python compara `self.path.rstrip("/")`
  com `"/mcp"` including a query.
- `json.dumps` do Python usa separadores com espaço (`", "` / `": "`); o Go usa
  JSON compacto. Semântica idêntica, bytes diferentes.
- `_authorize`, `_callback` e `_token` chamam `_discovery` sem `try`: com IdP
  fora do ar o Python derruba a conexão (sem resposta HTTP); o Go responde 502.
- `_discovery` é chamado em `/token` antes de olhar o `grant_type`.
- `list_files`/`read_file` colocam a mensagem de erro do SO após o prefixo
  (texto varia por plataforma: `[Errno 2] ...` vs `open ...: no such file...`).
- `userinfo_bad` (token inválido com `Bearer`): o Python **repassa** ao IdP e
  devolve o código do IdP com `{"error":"userinfo_failed"}`; só sem bearer/URL
  responde `invalid_token`.
- Comparação de `root_users` no `tool_call` faz `strip().lower()`; no cálculo
  de policies do OAuth local faz só `strip()`.

## Layout

```
main.go                          CLI (--config/--check), TLS, shutdown gracioso
internal/config/                 JSON config com semântica dict.get/truthiness do Python
internal/pyutil/                 str(), bool(), truncamento por runas, int(), sorted(set)
internal/logging/                JSON-lines: server → stderr, oauth → stdout
internal/httpx/                  JSON/SSE/Content-Length, leitura de body (chunked nativo)
internal/openbao/                lookup-self (cache 30 s) e exchange (cache por lease)
internal/oauth/                  jwt.go (HS256, PKCE, claims, policies) + provider.go (rotas OAuth)
internal/mcpserver/              server.go (rotas/SSE/auth), tools.go (TOOLS/tool_call/run_command)
scripts/parity_probe.py          57 probes Python×Go (HTTP local + IdP falso)
scripts/bench_compare.py         benchmark HTTP Python×Go (keep-alive, 1 e 8 conexões)
evidence/                        saídas reais desta validação
```

## Build, testes e execução

```bash
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/mcp-shell-go

# binário local (Windows)
go build -o bin/mcp-shell-go.exe .

# binário estático Linux (alvo de produção; não implantado)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
  -o bin/mcp-shell-go-linux-amd64 .

go vet ./...
go test ./... -count=1
go test -run '^$' -bench . -benchmem ./internal/mcpserver

# sonda de paridade (exige cópias locais de server.py + oauth_provider.py)
python scripts/parity_probe.py \
  --python-dir C:/Users/aluno/AppData/Local/hermes/cache/scratch/mcp-shell-bench \
  --go-bin bin/mcp-shell-go.exe

# benchmark Python×Go
python scripts/bench_compare.py \
  --python-dir C:/Users/aluno/AppData/Local/hermes/cache/scratch/mcp-shell-bench \
  --go-bin bin/mcp-shell-go.exe --requests 400 --concurrency 1,8
```

Execução:

```bash
./bin/mcp-shell-go --config /etc/mcp-shell/config.json --check
./bin/mcp-shell-go --config /etc/mcp-shell/config.json
```

O `--check` imprime `config ok: {"bind":...,"port":...,"openbao_addr":...,"required_policy":...}`
e sai 0; falta de chave → `config invalida: falta <k>` (stderr, exit 2); arquivo
inválido/ausente → exit 1. Config com `tls_cert`+`tls_key` sobe HTTPS com mínimo
TLS 1.2 (validado com TLS 1.3 e curl/openssl nesta máquina).

## Checklist de paridade

| Item | Status | Evidência |
|---|---|---|
| `--config` / `--check` (saída, códigos 0/2, ordem das chaves) | ✅ | `main_test.go`, `--check` comparado com Python |
| `GET /health`, 405 em rota desconhecida, `/health?x` → 405 | ✅ | `server_test.go`, sonda |
| `/.well-known/oauth-protected-resource` (OAuth ativo e fallback) | ✅ | `server_test.go`, sonda |
| `POST /mcp` vazio → 401 `missing_token` + `WWW-Authenticate` | ✅ | `server_test.go`, sonda |
| `POST` path errado → 404 `not_found`; `parse error` → `-32700` id `null` | ✅ | `server_test.go`, sonda |
| `initialize` (auth, eco de `protocolVersion`, default `2025-06-18`, capabilities, serverInfo, instructions, `Mcp-Session-Id`) | ✅ | `server_test.go`, sonda |
| SSE quando `Accept: text/event-stream` sem `application/json` | ✅ | `server_test.go`, sonda |
| `notifications/initialized` → 202 sem auth | ✅ | `server_test.go`, sonda |
| `tools/list` (3 tools, ordem, descrições, schemas) | ✅ | `server_test.go`, sonda |
| `tools/call` `list_files`/`read_file`/`run_shell`/desconhecido | ✅ | `tools_test.go`, `auth_test.go`, sonda |
| Gate `access_groups`/`root_users` e `root_policy` | ✅ | `tools_test.go`, sonda |
| `run_shell`: `-lc`, stdout+stderr, exit code, timeout 124, truncamento, env/cwd Unix | ✅ | `tools_test.go` (timeout/trunc/exit 3), sonda |
| `list_files` ordenado, corte 500, erros prefixados | ✅ | `tools_test.go`, sonda |
| `read_file` limite 65536 bytes, UTF-8 `replace`, erros prefixados | ✅ | `tools_test.go`, `decodeUTF8Replace` |
| OpenBao lookup-self (cache 30 s, timeout 5 s, policy, identidade) | ✅ | `openbao/client_test.go`, `auth_test.go` |
| OpenBao exchange (mount/role, cache lease≤300, logs `jwt_ok`/`jwt_exchange_fail`) | ✅ | `openbao/client_test.go`, `auth_test.go` |
| JWT local HS256 (assinatura, exp, aud=`public_base+"/mcp"`) e token opaco | ✅ | `auth_test.go`, `oauth/provider_test.go` |
| Metadados OAuth (`oauth-authorization-server`, `openid-configuration`, `/mcp`), `jwks_uri` do IdP | ✅ | `oauth/provider_test.go`, sonda |
| DCR `/register` (201, default `ChatGPT MCP`, validações 400) | ✅ | `oauth/provider_test.go`, sonda |
| `/authorize` (cliente DCR vs `chatgpt.com`, PKCE S256, state, redirect ao IdP) | ✅ | `oauth/provider_test.go`, sonda |
| `/auth/callback` (state, troca no IdP, `code/state/iss`, `?`/`&`) | ✅ | `oauth/provider_test.go`, sonda |
| `/token` authorization_code (PKCE, redirect, scope, refresh, replay) | ✅ | `oauth/provider_test.go`, sonda |
| `/token` refresh_token (id_token novo vs fallback conhecido/default) | ✅ | `oauth/provider_test.go`, sonda |
| `/userinfo` (local, opaco, upstream, 401/502) | ✅ | `oauth/provider_test.go`, sonda |
| Policies locais (`admin_group`, `groups_claim`, `root_users`) | ✅ | `oauth/provider_test.go` |
| Logs JSON (stderr server / stdout oauth, eventos e campos) | ✅ | `logging_test.go`, `server_test.go`, sonda |
| TLS (cert/key, mínimo 1.2, negociação 1.3) | ✅ | execução manual com `openssl s_client` e `curl -k` |
| Chunked request body | ✅ | `httpx_test.go` (net/http decodifica nativamente) |
| Build estático Linux (`CGO_ENABLED=0`) | ✅ | `bin/mcp-shell-go-linux-amd64` gerado |
| Paridade HTTP ponta a ponta (57 probes) | ✅ | `evidence/parity-probe.txt`: 3 difs conhecidas, 0 inesperadas |

## Benchmark (Go × Python, mesma máquina, HTTP local keep-alive)

`scripts/bench_compare.py --requests 400 --warmup 40 --concurrency 1,8`
(duas execuções; `evidence/bench-run1.json`, `evidence/bench-run2.json`).
Todos os requests com `err=0` e resposta validada (JSON/tool payload).

Execução 2 (Xeon E5-2683 v3, Windows 11, Go 1.26.3, Python 3.11.15):

| Cenário | Conc. | Python rps | Go rps | Speedup | Python p50/p95/p99 ms | Go p50/p95/p99 ms |
|---|---:|---:|---:|---:|---|---|
| `GET /health` | 1 | 2011.7 | 2627.7 | 1.31× | 0.470 / 0.533 / 0.605 | 0.318 / 0.356 / 0.456 |
| `initialize` | 1 | 1346.2 | 1936.0 | 1.44× | 0.666 / 0.747 / 0.835 | 0.437 / 0.495 / 0.596 |
| `tools/list` | 1 | 1235.9 | 1942.5 | 1.57× | 0.710 / 0.769 / 0.832 | 0.435 / 0.498 / 0.638 |
| `tools/call list_files` | 1 | 1040.1 | 1482.6 | 1.43× | 0.909 / 1.025 / 1.223 | 0.633 / 0.718 / 0.851 |
| `GET /health` | 8 | 754.2 | 3715.9 | 4.93× | 1.740 / 4.777 / 7.455 | 1.608 / 4.453 / 6.321 |
| `initialize` | 8 | 721.2 | 2987.5 | 4.14× | 3.429 / 6.699 / 10.324 | 2.349 / 4.608 / 5.796 |
| `tools/list` | 8 | 718.8 | 2876.5 | 4.00× | 3.469 / 7.313 / 11.781 | 2.396 / 4.436 / 6.242 |
| `tools/call list_files` | 8 | 1101.7 | 2559.6 | 2.32× | 6.578 / 11.498 / 15.782 | 2.857 / 4.635 / 5.760 |

Execução 1 (mesma configuração) ficou em 1.34–1.54× com conc=1 e 1.76–4.92×
com conc=8 — a máquina varia (VM compartilhada), o Go venceu em todos os
cenários nas duas execuções. Memória (WorkingSet64 via
`GetProcessMemoryInfo`, medido pelo script): ocioso Python 4.7 MB / Go 9.3 MB;
após as execuções Python 4.7 MB / Go 56.4 MB (heap Go retido com GOGC padrão,
sem tuning). Ou seja, nesta medição Windows o Go **não** usa menos memória
residente que este build Python; o ganho medido é de vazão/latência.

Benchmarks in-process (`go test -bench . -benchmem ./internal/mcpserver`,
`evidence/go-bench.txt`):

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkHealth` | 2,293 | 528 | 13 |
| `BenchmarkHealthParallel` | 1,821 | 530 | 13 |
| `BenchmarkInitializeLocalJWT` | 28,002 | 12,578 | 123 |
| `BenchmarkInitializeLocalJWTParallel` | 22,794 | 12,818 | 124 |
| `BenchmarkToolsListLocalJWT` | 41,510 | 15,384 | 137 |
| `BenchmarkToolsCallListFiles` | 193,463 | 17,153 | 169 |
| `BenchmarkEmptyBody401` | 15,781 | 7,687 | 40 |

## Lacunas de paridade (documentadas, não bloqueiam o contrato MCP)

1. **JSON compacto**: Go emite `{"a":1}`; Python `{"a": 1}`. Chaves/valores/tipos
   iguais (validado por parse na sonda). Ordem de chaves de `map[string]any` no
   Go é alfabética; respostas estruturadas usam structs na ordem do Python.
2. **HEAD/verbos não suportados**: ambos 501, mas Python usa página HTML
   (`text/html;charset=utf-8`) e Go `text/plain; charset=utf-8`.
3. **Texto de erro de SO** em `list_files:`/`read_file:` após o prefixo
   (`[Errno 2]/[WinError 3] ... 'path'` vs `open path: no such file...`).
4. **`Server` header**: Python `mcp-shell/1.0 Python/3.11.15`; Go `mcp-shell/1.0`.
5. **Falha de discovery do IdP** em `/authorize`, `/auth/callback`, `/token`:
   Python levanta exceção e fecha a conexão sem resposta; Go devolve
   `502 {"error":"idp_discovery_failed","detail":...}`.
6. **Shell inexistente**: Python `Popen` levanta `FileNotFoundError` (fecha a
   conexão); Go devolve resultado `run_shell` com `exit_code=127` e o erro em
   `output`.
7. **JSON que não é objeto** em `/mcp`, `/register`, `arguments` não-dict ou
   `meta` malformado: Python lança `AttributeError` (fecha conexão); Go trata
   como erro estruturado (`parse error`/`invalid_client_metadata`/args vazios).
8. **`str()` de payload upstream** em `detail` (ex.: `str(tok)[:180]`): Go usa
   um `pyutil.String` que reproduz o `repr` Python para mapas/listas simples;
   para estruturas aninhadas a representação pode diferir em espaços/ordem.
9. **UTF-8 inválido no fim de arquivo** em `read_file`: Python emite um U+FFFD
   por "maximal subpart"; Go emite um por byte inválido em sequências
   truncadas (bytes inválidos isolados e UTF-8 válido são idênticos).
10. **Coerção de config**: `timeout`/`max_output` inválidos (ex.: `"abc"`)
    caem no default no Go; Python lança `ValueError`. `port` não numérico falha
    no bind/listen nos dois.
11. **Decodificação da saída do shell**: Python `text=True` usa encoding do
    locale com `errors=strict` (pode lançar); Go converte bytes crus em string.
12. **Chunked malformado**: Python monta o que conseguiu ler; Go `net/http`
    rejeita o request. Chunked válido é idêntico (teste incluso).
13. **TLS**: Go fixa `MinVersion=TLS1.2` e usa cipher suites padrão do Go;
    Python usa defaults do OpenSSL 3 do host. Negociação TLS 1.3 validada nos
    dois.
14. **Shutdown**: Go trata SIGINT/SIGTERM com `http.Server.Shutdown` (10 s);
    Python só cai por KeyboardInterrupt. Nenhum endpoint novo foi adicionado.
15. **`/userinfo` upstream**: Go re-serializa o `map` (chaves ordenadas);
    Python preserva a ordem do JSON do IdP.
16. **Coerção de listas**: chave escalar onde o Python espera lista (ex.:
    `access_groups: "x"`) vira lista de 1 elemento no Go; o Python iteraria
    caracteres (ou falharia). Config válida (lista JSON) é idêntica.
17. **Config `oauth_scopes` como string** idem: Go trata como 1 scope; Python
    `list("abc")` viraria caracteres.
18. **`admin_group`/`root_users`**: comparação de `root_users` no OAuth é exata
    (sem lower), igual ao Python; no `tool_call` é lower/trim, igual ao Python.
19. **Estado OAuth em memória**: mesma limitação do Python (reinício perde
    clients/codes/tokens; `PENDING`/`CODES` não expiram por TTL). Não foi
    "melhorado" para manter paridade.
20. **`read_file`/`list_files` caminhos**: Go usa `os.Open`/`os.ReadDir`
    (mesma semântica de caminho do SO); symlinks e ordenação lexicográfica
    iguais (UTF-8 bytewise == code point).

Nenhuma dessas lacunas altera status HTTP, nomes de campos, códigos de erro
MCP/OAuth ou autorização para clientes válidos; a sonda de 57 probes cobre o
caminho felizes e os erros principais com 0 diferenças inesperadas.
