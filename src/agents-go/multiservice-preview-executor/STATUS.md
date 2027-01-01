# STATUS — multiservice-preview-executor (Go)

Sessões: 2026-12-13 (implementação + validação) e 2026-12-14 (fechamento do P0
possível, shadow e gate de cutover). Fase: migração paralela, **sem produção**.
Nada foi instalado, iniciado ou alterado no host da forja; nenhum segredo lido.

## 1. Entregue

- [x] `go.mod` (Go 1.26.3, zero dependências externas)
- [x] `cmd/multiservice-preview-executor` com sinais, shutdown gracioso (30 s),
      expiração em background e logs JSON via `slog`
- [x] `internal/contract` — IDs, limites, envelope de erro
- [x] `internal/preview` — normalização 1–16 serviços, prova de imagem/archive,
      criação endurecida, health, TTL, status/reconciliação, proxy, retry após
      crash e gate de deriva de contrato (`internal/preview/extensions.go`)
- [x] `internal/engine` + `internal/engine/enginetest` — Docker atrás de interface
- [x] `internal/dockerapi` — cliente mínimo da Engine API (Unix/TCP), sem
      `subprocess`, com timeouts por operação
- [x] `internal/state` — Store, Memory e File (JSON atômico 0600, **sem SQLite**)
- [x] `internal/httpapi` — contrato legado + `/healthz`, `/readyz`, `/metrics`
- [x] `internal/metrics` — Prometheus sem dependências, inclui
      `cloudiff_executor_unsupported_payload_fields_total{field}`
- [x] **97 testes** (`go test ./...`, `-race`, `-shuffle=on`), `go vet ./...`,
      `gofmt` limpo, cobertura **83,8 %**
- [x] Build estático Linux amd64 (7 200 930 B) e arm64 (6 684 834 B), stripped
- [x] [`shadow/`](shadow/README.md) — harness diferencial Go × Python com Docker
      falso em processo (67 casos, sem daemon, sem imagem, sem segredo)
- [x] [`CUTOVER.md`](CUTOVER.md) — gate G0–G8, fases, configuração, rollback,
      gatilhos de abortar
- [x] [`BLOCKED-HOST.md`](BLOCKED-HOST.md) — P0 1–3 com evidência e checklist
- [x] `README.md`, `CONTRACT.md` (§9.14–9.16, §10, §11), `MIGRATION.md`, `STATUS.md`

## 2. Verificação executada (Windows 11 + Go 1.26.3)

```text
gofmt -l .                      → sem saída
go vet ./...                    → exit 0
go test -count=1 ./...          → ok (config, dockerapi, httpapi, preview, state) · 97 testes
go test -count=1 -race ./...    → ok (race detector disponível neste toolchain)
go test -count=1 -shuffle=on ./... → ok
cobertura (-coverpkg=./...)     → 83.8 %
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 → ELF 64-bit, statically linked, 7 200 930 B
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 → ELF 64-bit aarch64, statically linked, 6 684 834 B
go list -m all                  → somente o módulo local (nenhum require)
cd shadow && python shadow.py   → 67 casos, 0 falhas
                                  (53 MATCH, 12 DECLARED-DIFF, 1 GO-ONLY, 1 DECLARED-NO-DIFF)
```

Cobertura funcional: payload e limites (1/16/17 serviços, TTL, IDs, digests,
rotas), labels de imagem e archive, idempotência/conflito, cleanup em falha de
health/container, reconciliação de container parado/removido, retry após crash,
expiração, proxy (cookie/authorization/set-cookie, strip, query, 410, >2 MiB),
auth/headers/status HTTP, semáforo 503+Retry-After, métricas, gate de deriva e
persistência JSON.

> Observação de ambiente: cache Go padrão em `E:` estava com disco cheio (100%);
> a verificação usou `GOCACHE`/`GOTMPDIR` em `C:`. Não afeta o módulo. O spawn de
> processo nesta máquina custa 3–5 s, o que domina o tempo do shadow (caminho CLI
> do Python).

## 3. Pendências

| # | Pendência | Evidência | Próximo passo | Bloqueia cutover? |
|---:|---|---|---|---|
| 1 | `POST /v1/workspace-bridges` não implementado | `forja-code.md` §2.3 lista a rota no release do host (`u47`, 659 linhas); a cópia local (362 linhas) não a possui e nenhum documento descreve payload/efeitos | [`BLOCKED-HOST.md`](BLOCKED-HOST.md) §4 — leitura read-only do handler no host | **sim**, enquanto não houver contrato |
| 2 | MongoDB efêmero, `env-file`, segredos efêmeros, `runtime_variable_collision` | idem; só a lista de recursos existe | idem (trecho do `create_preview` do `u47`) | **sim**, enquanto não houver contrato |
| 3 | `runtime_variables`/`generated_secrets`/`dependencies` no payload | idem | idem + confirmar o que o broker (18228) envia ao executor | **sim**, enquanto não houver contrato |
| 4 | Equivalência/shadow com o Python | **resolvida em 2026-12-14** — `shadow/out/report.md` | reexecutar após qualquer mudança de contrato | não |
| 5 | Extensões do `u47` não implementadas | pendências 1–3 | gate de deriva (CONTRACT §11) com `STRICT=1` durante o canary | **sim**, até decisão do operador (`CUTOVER.md` §4) |
| 6 | Estado Postgres/idempotência distribuída | ADR-0001 §10.3; hoje JSON local (uma instância) | desenhar schema `cloudiff_executor`, migrar após cutover estável | não (fase 2) |
| 7 | Varredura global de órfãos no boot | retry do mesmo `preview_id` já limpa o prefixo; órfãos de crash sem linha de estado não são varridos no start | adicionar listagem por label `org.cloudiff.preview` + estado, ou job de reconciliação | não, mas recomendado antes de produção |
| 8 | `DOCKER_HOST` TLS/mTLS e `npipe://` | `dockerapi.New` aceita unix/tcp/http/https sem certificados de cliente; npipe rejeitado | implementar `DOCKER_CERT_PATH`/TLS se o daemon mudar | não (host usa socket Unix) |
| 9 | Medição real de RSS/p99 | metas do ADR (≤25 MB, p99 `/healthz` ≤20 ms) não medidas em Linux | `systemctl show -p MemoryCurrent` + histograma Prometheus em lab | não, mas é critério de aceite do ADR |
| 10 | Migração do `previews.db` | JSON não lê SQLite; previews antigos ficam sem estado | tratar no cutover (expirar/remover manualmente) | não (previews são TTL) |
| 11 | Fixar versão da Docker API | caminhos não versionados (funciona no Engine 29.x) | avaliar `DOCKER_API_VERSION` ou negociação em fase futura | não |
| 12 | Unit systemd instalada | apenas proposta em MIGRATION.md §5 | aplicar no cutover com aval do operador | **sim**, no cutover |

Fechadas em 2026-12-14 (eram P1 da validação de 2026-12-13): `DELETE` de preview
falho com Docker fora, `containersRemoved` superestimado, replay idempotente
devolvendo `status=failed`, proxy com `HostPort=0` caindo no 500 genérico. Cada
uma com regressão em `internal/preview/p1_test.go`.

## 4. Decisões e desvios

Resumo; detalhe em CONTRACT.md §9.

- Estado em **JSON atômico** (`previews.json`, 0600) substitui `previews.db`;
  Docker é a fonte de verdade; linhas terminais são podadas (168 h default).
- Docker via **Engine API** (unix/tcp), sem shell/subprocess.
- **Probe concorrente** com deadline único de 75 s (Python: sequencial).
- `invalid_json` → **400** (Python devolvia 500 por exceção não tratada).
- **3xx do upstream são repassados** ao cliente (Location já era permitido).
- **Status** devolve `error` na primeira leitura após detectar container
  ausente; falha de listagem vira 502 em vez de marcar `failed`.
- **`image_not_found` é 404** (no Python, o 502 de `docker image inspect`
  mascarava o 404 do catálogo).
- **`unauthorized`/`not_found` incluem `documentation`** (chave aditiva).
- **Replay de preview já rebaixado** → `409 preview_id_conflict` (§4.5).
- **Gate de contrato**: campos do `u47` são detectados; `STRICT=1` recusa com
  `422 unsupported_contract_field` antes de qualquer efeito Docker.
- **Retry após crash** remove containers remanescentes do prefixo antes de
  recriar; rede existente só é reutilizada se a label do preview casar.
- **Semáforo** default 4 criações simultâneas (`503` + `Retry-After: 5`);
  `0` desliga.
- Previews com o mesmo `preview_id` e plano igual são idempotentes; qualquer
  outro caso é `409 preview_id_conflict`, inclusive replay de `failed`.

## 5. Premissas

1. A cópia local de 362 linhas é a referência de fio desta onda, **mas não é o
   release `u47`** (659 linhas): o que o `u47` tem e ela não tem está fora do
   contrato implementado (BLOCKED-HOST §1). A procedência da cópia é LACUNA.
2. Nenhum segredo real foi usado ou lido; testes e shadow usam token fictício.
3. O host usa Docker 29.5.2 e socket Unix; caminhos não versionados da API são
   compatíveis com essa versão.
4. O binário é Linux/amd64; o build Windows serviu apenas para testes locais.
5. O shadow prova equivalência de fio e do pedido ao Engine, não isolamento de
   kernel (o Docker falso não tem cgroups/namespaces).

## 6. Próximos passos sugeridos

1. Operador decide: fechar P0 1–3 com o contrato do host **ou** aceitar o
   caminho condicional com `STRICT=1` (`CUTOVER.md` §4).
2. Rodar `CUTOVER.md` Fase 1 em laboratório com payloads reais do broker.
3. Medir RSS/p99 em Linux e ajustar `MemoryMax`.
4. CI Linux com `go test -race`, build estático reprodutível e `sha256sum` no ticket.
5. Canary com broker em porta alternativa para um projeto de teste.
6. Cutover da unit com rollback ensaiado; manter Python como rollback.

## 7. Retomada 2026-12-14 (P0 restantes: só o que é local)

- Gate de deriva: detecção antes da validação; rota u47-only
  (`/v1/workspace-bridges`) contada em
  `cloudiff_executor_unsupported_route_requests_total{route}` com
  `op="unsupported_route"` (fio continua 404).
- Validação: `float64` fracionário rejeitado em `Normalize` (§9.7) também para
  chamadas programáticas.
- Operação: `-version` no binário; `deploy/` com unit systemd, `preflight.sh`,
  `cutover.sh`, `rollback.sh`, `host-readonly-evidence.sh`, env example e README.
- Verificação: **105 testes** (eram 97), `gofmt`/`vet`/`test`/`-race`/`-shuffle`
  verdes, cobertura **84,0 %**; builds estáticos amd64 (7 233 698 B, sha256
  `c382e8e71e9454fce23b64fc0e7b37deb31a5810ab35a7bb859fdeb71b4bbd14`) e arm64.
- P0 1–3 (`workspace-bridges`, Mongo/env-file/segredos, `runtime_variables`)
  seguem **BLOQUEADOS** até a leitura read-only do host (`BLOCKED-HOST.md` §4,
  automatizada em `deploy/host-readonly-evidence.sh`).

## 8. Retomada 2026-12-17 (referência u47 recuperada)

- `reference/host-u47.py` (659 linhas, sha256 `ac21dbcc…dedf7`) foi recuperado
  do host em modo somente leitura e virou a referência autoritativa local.
- `POST /v1/workspace-bridges` implementado em `internal/preview/bridge.go`
  (handler em `internal/httpapi/server.go`), com contrato em `CONTRACT.md`
  §2.1 e testes de rota, validação, idempotência, conflito, rollback de reload,
  health, imagem por `Id`/`RepoDigests` e cleanup de rede no `DELETE` do
  preview. A rota deixou de ser contada como deriva (`op="workspace_bridge"`).
- P0 1 resolvido; P0 2–3 (MongoDB/env-file/segredos/`runtime_variables`)
  continuam bloqueados. `BLOCKED-HOST.md` §7 registra a retomada.
