# STATUS — multiservice-deployment-executor (Go)

Data: **2026-12-14** (BRT). Fase: integração real fechada e cutover preparado.
**Sem tocar em produção, SSH, segredos ou outros módulos.** O cutover é descrito
em `CUTOVER.md` (gateado) e depende de aprovação do operador.

## Resultado

| Item | Estado |
|---|---|
| Contrato congelado a partir do Python `t074-apponly-v2-20261205` | feito (`CONTRACT.md`, D1–D12 declaradas) |
| Rotas HTTP do release (16 + health) | implementadas com os mesmos status/códigos |
| Validação de payload, digests canônicos, idempotência | implementados e testados |
| Deploy clássico (imagens rootless, MongoDB gerenciado, portas loopback) | implementado **e exercitado com Docker real** |
| Snapshots Compose + deploy durável (rootfs/mounts/binds) | implementado **e exercitado com Docker real** (cenário 7) |
| Reconfigure sem recriar identidade | implementado e testado |
| Promoção homologação → produção do mesmo deployment | implementada **e exercitada com Docker real** |
| Bridges de publicação (render nginx, alias estável) | implementadas; render/guards em teste unitário e ciclo real atrás de bind mount |
| Recuperação no boot (snapshots `capturing`, `-envbak` pendentes) | implementada e coberta (cenário 5) |
| `/healthz`, `/readyz`, `/metrics` | implementados (aditivos, D2) |
| Concorrência limitada com `429 executor_busy` | **corrigida** para não-bloqueante e coberta (cenário 6) |
| Estado: JSON atômico 0600 **ou** Postgres (`cloudiff_executor`) | `state.Backend` + `internal/pgwire` + `sql/0001_*.sql`, testado contra `postgres:16-alpine` real |
| TLS do listener | opcional (TLS 1.2+), testado com certificado real (D10) |
| Boot/shutdown gracioso | `run()` testável; boot recusa token ausente/TLS pela metade, shutdown limpo |
| systemd endurecida | `deploy/cloudif-multiservice-deployment-executor-go.service` (side by side, `Conflicts=`) |
| Cutover gateado + rollback | `CUTOVER.md` (G1–G9, canário, gatilhos de abort, rollback ≤ 5 min) |
| Testes | **53 unitários/contrato** + **17 de integração real** = 70 funções |

## Fechamento local dos gates (esta rodada)

- **G5 (ferramenta de export):** `tools/export_state.py` versionado — lê o
  SQLite em `mode=ro`, escreve o JSON atomicamente com `0600` e imprime as
  contagens por tabela. `internal/state/export_test.go`
  (`TestLegacySQLiteExportParity`) monta um fixture com o schema legado real,
  confirma que o `deployments.db` não é modificado e compara cada campo
  carregado via `state.Open`. O export do banco de produção continua no host.
- **G7/G9 (unit + rollback):** unit Go corrigida para criar
  `/run/cloudif-multiservice-deployment` via `RuntimeDirectory`/
  `RuntimeDirectoryMode=0700` (o diretório é tmpfs e precisa existir antes do
  `ProtectSystem=strict`) e para permitir o Postgres opcional
  (`IPAddressAllow=10.62.90.20/32`, exemplo do `MIGRATION.md §4`).
  `deploy/unit_test.go` (`TestHardenedUnitContract`) fixa `Conflicts=`, usuário,
  `RuntimeDirectory`, `ReadWritePaths`, `TimeoutStopSec` ≥ 30 s, hardening e
  `IPAddressAllow/Deny`.
- **Health/ready:** `TestReadinessFailsClosedWhenDockerUnavailable` cobre
  `/readyz` 503 sem Docker, `/healthz` e `/health` 200 sem auth, e recuperação
  sem restart.
- **Evidência local:** `evidence/local-final.log` (gofmt, vet, test, race,
  build estático `linux/amd64` e SHA-256).

## Evidência de verificação (executada nesta sessão)

```
$ gofmt -l .            -> (zero)
$ go vet ./...          -> VET-EXIT=0
$ go test -count=1 ./... -> ok cmd / contract / deploy / executor / httpapi /
                           integration (skip) / pgwire / state
$ go test -race -count=1 ./... -> ok (todos os pacotes)
```

Integração real (`CLOUDIFF_MULTISERVICE_INTEGRATION=1`, Docker Desktop
29.10.1, engine Linux/amd64):

```
TestScenario01ContractDeploy                       PASS  (~73 s)
TestScenario02IdempotentReplay                     PASS  (~48 s)
TestScenario03DockerUnavailable                    PASS
TestScenario04HealthTimeout                        PASS  (budget de 90 s)
TestScenario05RestartRecovery                      PASS
TestScenario06ConcurrencyLimit                     PASS  (1x201 + 1x429)
TestScenario07HomologationToProductionPromotion    PASS  (~183 s)
TestScenario08PreviewRuntimeSnapshot               PASS
TestManagedMongoDBLifecycle                        PASS  (~160 s)
TestPostgresBackendParity                          PASS
TestPostgresEngineEndToEnd                         PASS
TestPostgresRefusesMissingSchema                   PASS
TestPostgresRejectsTLSDowngrade                    PASS
TestRollbackRemovesGoObjectsByLabel                PASS
TestDockerLabelsAreStable                          PASS
TestPublicationBridgeLifecycle                     PASS  (bind mounts habilitados)
TestPublicationBridgeActivation                    PASS  (bind mounts habilitados)
--- execução final: 17/17 PASS, exit 0 (evidence/integration-final.log)
```

## Defeitos encontrados e corrigidos nesta fase

1. **Guarda de concorrência bloqueava em vez de recusar.** `acquire` esperava
   `ctx.Done()`; com contexto de request sem deadline, o segundo deploy ficava
   parado até o primeiro terminar, em vez de `429 executor_busy` (D2). Agora é
   não-bloqueante, com teste unitário e cenário 6.
2. **SCRAM-SHA-256 mandava NUL no `SASLResponse`.** PostgreSQL respondia
   `08P01 malformed SCRAM message`; autenticação contra PG16 real falhava. O
   `SASLResponse` agora é bytes crus (o teste de integração pegou; unitário
   sozinho não pegaria).
3. **Rollback dependia de trocar o arquivo da unit.** Agora a unit Go é
   side-by-side com `Conflicts=`, e o rollback é `stop go && start python`.
4. **Rotas em PascalCase no JSON.** `contract.Route` sem tags gravava
   `PathPrefix`/`Service`; a bridge pública recusava todo deploy com
   `publication_bridge_route_invalid` e o `POST /v1/deployments` saía fora do
   contrato camelCase. Corrigido + teste de shape + asserção no cenário 1.

## Limites conhecidos (não maquiar)

1. **Borda W1/307** (NPM + Cloudflare) não é alcançável desta estação: o lado do
   executor é testado (cenário 8), o redirect 307 e o certificado público não.
   Ver `BLOCKED-HOST.md §1`; fecha no gate G8 em homologação.
2. **Sem acesso a produção**: export SQLite→JSON (G5; ferramenta e teste
   locais prontos em `tools/export_state.py`), `systemctl` (G7/G9) e paridade
   de leitura contra o Python vivo só na janela de cutover.
3. **Bind mounts do Docker Desktop** (engine `docker-vmm`): o primeiro bind de
   um diretório novo leva ~11 min. Bridges rodam atrás de
   `CLOUDIFF_INTEGRATION_BIND_MOUNTS=1` com `CLOUDIFF_INTEGRATION_BIND_ROOT`
   pré-compartilhado; em Linux é imediato.
4. **Divergências intencionais** em `CONTRACT.md §9`: D1 estado JSON, D2
   endpoints aditivos + `429`, D3 ownership de binds, D4 import síncrono, D5 lock
   local do bridge, D6 500 genérico, D7 ordem de chaves do `/health`, D8 rotas
   inexistentes no release, D9 404 para métodos não suportados, D10 TLS opcional,
   D11 backend Postgres opcional, D12 daemon fora → `404 image_not_found`
   (falha fechada).
5. **Postgres**: o schema é aplicado por migração; o agente nunca roda DDL e
   falha fechado citando `sql/0001_multiservice_deployment_state.sql` quando
   falta tabela. `sslmode=verify-full` depende do CA do cluster (não exercitado
   contra CA real; `require` recusando servidor sem TLS está testado). Erro de
   **leitura** no banco aparece como "registro ausente" (a interface `Backend`
   não carrega erro); escritas falham com `500`. Alerta operacional obrigatório
   em erros de conexão do Postgres — `/readyz` cobre Docker, não o banco.

## Próximos passos sugeridos

1. Revisão do contrato (D1–D12) pelo dono dos brokers.
2. Gate G8 em homologação, com o host Linux real (W1/307 e checkout Forgejo).
3. Aplicar o schema Postgres (G4) se o cutover usar `STATE_DSN`.
4. Cutover por `CUTOVER.md` com janela e rollback ensaiado (G9).

## Arquivos

```
go.mod  README.md  CONTRACT.md  MIGRATION.md  CUTOVER.md  STATUS.md
VALIDATION.md  BLOCKED-HOST.md
cmd/multiservice-deployment-executor/main.go (+ main_test.go)
internal/config/config.go
internal/contract/{canonical,errors,validate,bridge}.go
internal/executor/{executor,deploy_classic,snapshot_source,snapshot_capture,
                   preview,compose_deploy,compose_lifecycle,bridge,lifecycle,
                   recovery,own}.go
internal/state/{state,backend,postgres}.go
internal/pgwire/pgwire.go
internal/dockercmd/runner.go  internal/httpapi/server.go
internal/jsonx/jsonx.go  internal/metrics/metrics.go  internal/testkit/runner.go
internal/integration/*_test.go (8 cenários + extras)
sql/0001_multiservice_deployment_state.sql
deploy/cloudif-multiservice-deployment-executor-go.service (+ unit_test.go)
deploy/Dockerfile.smoke  deploy/smoke.md
tools/export_state.py
internal/state/export_test.go
evidence/integration-final.log  evidence/local-final.log
dist/multiservice-deployment-executor (+ SHA256SUMS)
```
