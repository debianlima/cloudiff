# VALIDATION — mcp-shell-go

Execução real nesta máquina (Windows 11, Go 1.26.3 windows/amd64, Python
3.11.15, Xeon E5-2683 v3). Nada foi implantado; produção não foi tocada.

## Comandos e resultados

| Comando | Resultado |
|---|---|
| `gofmt -l .` | vazio (tudo formatado) |
| `go vet ./...` | exit 0 |
| `go test ./... -count=1` | **8/8 pacotes ok**; `go test -v` → **76 PASS, 0 FAIL** |
| `go test -run '^$' -bench . -benchmem ./internal/mcpserver` | 7 benchmarks PASS (`evidence/go-bench.txt`) |
| `go build -o bin/mcp-shell-go.exe .` | exit 0 |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o bin/mcp-shell-go-linux-amd64 .` | exit 0 (7,262,370 bytes) |
| `python scripts/parity_probe.py ...` | **57 probes, 3 diffs conhecidas, 0 inesperadas** (`evidence/parity-probe.txt`) |
| `python scripts/bench_compare.py ... --requests 400 --concurrency 1,8` | exit 0, `err=0` em todas as células (`evidence/bench-run1.json`, `evidence/bench-run2.json`) |
| `--check` comparado com Python | iguais (só espaçamento do JSON muda); códigos 0/2 iguais |
| TLS manual (cert self-signed, `curl -sk`, `openssl s_client`) | `GET /health` 200 via HTTPS; TLS 1.3 `TLS_AES_128_GCM_SHA256`; `POST /mcp` sem auth 401 + `WWW-Authenticate` |

## Sonda de paridade (resumo)

`evidence/parity-probe.txt`: 57 probes cobrindo `/health`, metadados OAuth,
DCR, `/authorize`, `/auth/callback`, `/token` (code + PKCE + refresh),
`/userinfo` (local, opaco, upstream 200/401/502), `initialize` (JSON e SSE),
`notifications/initialized`, `tools/list`, `tools/call` (`list_files`,
`read_file`, desconhecido, `run_shell` com/sem root policy, gate de grupos,
timeout/erro), parse error, método desconhecido, 404/405, echoes de
`protocolVersion`/`id`, headers `WWW-Authenticate`/`Mcp-Session-Id`.

Diferenças conhecidas encontradas (esperadas e documentadas no README):

1. `head_health`: 501 com `text/html;charset=utf-8` (Python) vs
   `text/plain; charset=utf-8` (Go).
2. `call_read_missing`: texto de erro do SO após `read_file: ` difere.
3. `call_list_missing`: texto de erro do SO após `list_files: ` difere.

## Testes Go (76 casos)

- `internal/config`: leitura, defaults, semântica `dict.get`/truthiness, escalar
  como lista, chaves ausentes.
- `internal/pyutil`: `str()`, truthiness, truncamento por runas, `int()`,
  `sorted(set())`, interseção.
- `internal/logging`: formato JSON-lines, `ts` `-0300`, stdout/stderr,
  não-mutação do mapa do chamador.
- `internal/httpx`: JSON sem escape HTML, Content-Type/Length, SSE, 202 vazio,
  body chunked.
- `internal/openbao`: lookup-self (cache 30 s, TTL, falhas não cacheiam, 403,
  JSON inválido, inalcançável), exchange (cache por lease, role/mount, lease 0,
  display_name, logs `jwt_ok`/`jwt_exchange_fail`).
- `internal/oauth`: metadados (incl. `jwks_uri` do IdP e discovery falhando),
  DCR, fluxo completo authorize→callback→token→refresh com PKCE S256, validação
  de redirect/PKCE/state, replay de code, refresh com e sem `id_token`, defaults
  de refresh desconhecido, erros de upstream, userinfo (JWT local, expirado
  repassado, opaco, upstream 401/200 inválido/inalcançável, discovery), policies
  (`admin_group`, `groups_claim`, `root_users` case), `Sign`/`VerifyLocal`
  (vetor HS256, exp, segredo, aud não checado no VerifyLocal), vetor RFC 7636,
  TTL/expiração de token opaco, `ClaimsFromIDToken`.
- `internal/mcpserver`: health, 405/404, 501, protected-resource ativo/fallback,
  challenge default/custom, parse error, todas as falhas de auth (sem header,
  Basic, bearer vazio, lixo, expirado, aud errado, segredo errado), `initialize`
  (eco/default de protocolVersion, id string, capabilities, serverInfo,
  instructions, `Mcp-Session-Id` 32 hex, header `Server`), SSE (só SSE e ambos),
  `notifications/initialized` 202, `tools/list` (3 tools/schemas/descrições),
  método desconhecido `-32601`, logs `req`/`rpc`/`denied`, OpenBao lookup/exchange
  via `authorize`, cache de exchange, policy requerida configurável, JWT local
  (aud/exp/segredo/`public_base` vazio), fluxo OAuth opaco ponta a ponta pelos
  endpoints HTTP do servidor (DCR→authorize→callback→token→initialize/tools/
  userinfo→refresh), `tools/call` HTTP (`list_files`, `run_shell` root/sem root,
  tool desconhecido, params ausentes), `list_files` ordenado/cap 500/erros,
  `read_file` UTF-8 replace/limite 64 KiB/erros, `decodeUTF8Replace`,
  `run_shell` (exit 3, stdout+stderr, comando vazio, comando numérico, timeout
  124, truncamento, shell inexistente 127), gate de grupos (grupo, root por
  email/sub, negado, ordenação, precedência sobre root_policy), ordem JSON do
  `commandResult`, vetor HS256 byte-a-byte, `--config`/`--check` (0/2/1,
  argumentos inválidos, JSON inválido).

## Benchmark

Ver tabelas no `README.md` (seção Benchmark) e os JSONs em `evidence/`.
Resumo: Go venceu todos os cenários nas duas execuções — conc=1: 1.31–1.57×;
conc=8: 1.76–4.93×. Memória WorkingSet64: ocioso 9.3 MB (Go) vs 4.7 MB
(Python); após carga 56.4 MB vs 4.7 MB (heap Go retido, GOGC default).

## Veredito

Port fiel ao contrato observável para clientes MCP/OAuth válidos, com testes e
benchmark executados e diferenças de borda documentadas. **Não implantar sem
homologação com o certificado/config reais e revisão do pai** (ver
`MIGRATION.md`).
