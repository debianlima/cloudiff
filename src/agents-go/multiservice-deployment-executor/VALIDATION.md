# VALIDATION — multiservice-deployment-executor (Go)

Data: **2026-12-14** (BRT). Escopo: fechar os gaps de integração apontados na
validação anterior (Docker real nos 8 cenários, MongoDB gerenciado, bridges,
preview, Postgres, TLS, boot/shutdown, rollback) e preparar o cutover gateado.
Nada de produção, SSH, segredos ou outros módulos foi tocado.

Módulo: `cloudiff.local/agents/multiservice-deployment-executor`
Toolchain: `go1.26.3 windows/amd64`; alvo `linux/amd64`/`linux/arm64`, estático.
Docker de teste: Docker Desktop 4.101, engine Linux/amd64 29.10.1.

## 1. Veredito

**Veredito local: READY para homologação; cutover de produção: BLOCKED.**
Os gates G5/G7/G8/G9 do `CUTOVER.md` (export do banco real, Docker como
`cloudiff-exec`, W1/307/checkout Forgejo no host, rollback ensaiado) só fecham
na janela/homologação. O que é local está fechado e evidencido em
`evidence/local-final.log` (ver §4.4).

| Critério de aceite (ADR-0001) | Estado |
|---|---|
| contrato e mensagens equivalentes | atende — `CONTRACT.md` congelado, 12 diferenças declaradas (D1–D12) |
| health/ready e métricas | atende — `/healthz`, `/readyz`, `/metrics` (aditivos) |
| timeouts, retry e shutdown gracioso | atende — budgets do release; shutdown 30 s; testado no boot |
| testes unitários e de contrato | atende — 53 funções em 7 pacotes (inclui `deploy` e export) |
| comparação com o comportamento documentado | atende — 8 cenários de `forja-code.md §11.2` executados contra Docker real |
| cutover com rollback testado | parcial — rollback por label e por unit estão testados/escritos; ensaio em homologação é o gate G9 |

## 2. O que foi fechado (gaps da validação anterior)

| Gap anterior | Fechamento nesta fase | Evidência |
|---|---|---|
| 1. Sem integração com Docker real | pacote `internal/integration` (opt-in) com os 8 cenários; cria containers/redes/volumes reais e limpa tudo | `TestScenario01…08` |
| 2. MongoDB gerenciado só validado | ciclo real com a imagem Chainguard pinada: volume, admin, usuário de app, auth, reuso, credencial inválida | `TestManagedMongoDBLifecycle` |
| 3. Bridges só render/guards | ciclo real de bridge pública (nginx pinado, config montada, health, replay, deactivate, alias estável) | `TestPublicationBridgeLifecycle`, `TestPublicationBridgeActivation` (bind-gated) |
| 4. Preview runtime exigia app real | app `cloudif-p31-w1-preview-app` real, checkout autorizado com git, captura, manifesto, private spec, remoção | `TestScenario08PreviewRuntimeSnapshot` |
| 5. Estado: adaptador Postgres ausente | `state.Backend` + `internal/state/postgres.go` + `internal/pgwire` (sem dependências externas) + `sql/0001_*.sql`; paridade com o backend JSON, deploy real, schema ausente falha fechado, `sslmode=require` recusado sem TLS | `TestPostgres*` |
| 6. TLS ausente | listener TLS opcional (1.2+), certificado autoassinado real, cleartext recusado no mesmo porto | `TestRunServesTLS` |
| 7. Sem cobertura de `cmd/` | `run()` extraído; boot recusa token/half-TLS, boot + shutdown gracioso, estado inválido, porto fechado após parar | `cmd/.../main_test.go` |
| 8. Rollback não exercitado | remoção por label como o Python faria; `deployments.db` nunca criado; `state.json` 0600 e descartável; unit side-by-side `Conflicts=` | `TestRollbackRemovesGoObjectsByLabel`, `deploy/*.service`, `CUTOVER.md §6` |

## 3. Falhas encontradas e corrigidas

### 3.1 Guarda de concorrência bloqueava em vez de recusar

`acquire()` esperava `ctx.Done()`. Como o contexto de request não tem deadline,
o segundo deploy ficava **parado** até o primeiro liberar o slot — nunca
`429 executor_busy`, ao contrário do D2 documentado. Corrigido para tentativa
não-bloqueante; cenário 6 agora exige exatamente 1×201 + 1×429 e um único
conjunto de objetos Docker.

### 3.2 SCRAM-SHA-256 enviava NUL no `SASLResponse`

Contra um PostgreSQL 16 real (SCRAM obrigatório), a autenticação falhava com
`08P01 malformed SCRAM message` / "Message length does not match input length":
o `PasswordMessage` de SASL era escrito como C-string (NUL final). Corrigido para
bytes crus. O teste de integração pegou; o teste unitário do PBKDF2/SCRAM não
teria pego porque o erro está no enquadramento, não no cálculo.

### 3.3 Rollback dependia de substituir a unit Python

A unit Go agora é instalada **ao lado** da Python
(`cloudif-multiservice-deployment-executor-go.service`, com
`Conflicts=cloudif-multiservice-deployment-executor.service`). Rollback é
`stop go && start python`, sem mexer em ponteiro de release nem em arquivo de
unit — reduz o pior caso para segundos.

### 3.4 Correção de teste de fixture (já aplicada antes desta sessão)

`checkoutDir()` normaliza `t.TempDir()` como o motor normaliza a label
`com.docker.compose.project.working_dir` (`filepath.Abs`). Mantida; os dois
testes de snapshot passam em Windows e Linux.

### 3.5 Rotas serializadas com nomes Go (PascalCase) — bridge pública morta

`contract.Route` não tinha tags JSON, então `jsonx.Marshal(request.Routes)`
gravava `{"PathPrefix":"/","Service":"web"}`. O renderizador de bridge lê
`route["pathPrefix"]`, recebia vazio e recusava **toda** bridge com
`409 publication_bridge_route_invalid`; a resposta de `POST /v1/deployments`
também saía fora do contrato camelCase. Corrigido com tags
`pathPrefix`/`service`/`stripPrefix`; teste unitário fixa o shape e o cenário 1
passa a exigir `routes[0].pathPrefix`. Só o teste de integração (bridge real)
expôs isso: os testes de render montavam `contract.Route` direto.

## 4. Evidência executada

### 4.1 Unitário/contrato

```
$ gofmt -l .              -> (zero)
$ go vet ./...            -> exit 0
$ go test -count=1 ./...  -> ok contract, executor, httpapi, state, pgwire, cmd
```

53 funções de teste: `cmd` 5, `contract` 16, `deploy` 1, `executor` 10,
`httpapi` 12, `state` 4, `pgwire` 5 (mais 17 de integração).

### 4.2 Integração real (Docker)

Comando:

```
CLOUDIFF_MULTISERVICE_INTEGRATION=1 go test -count=1 -timeout 40m \
  ./internal/integration/ -v
```

| Teste | Resultado |
|---|---|
| `TestScenario01ContractDeploy` | PASS |
| `TestScenario02IdempotentReplay` | PASS |
| `TestScenario03DockerUnavailable` | PASS |
| `TestScenario04HealthTimeout` | PASS (budget de 90 s do release) |
| `TestScenario05RestartRecovery` | PASS |
| `TestScenario06ConcurrencyLimit` | PASS |
| `TestScenario07HomologationToProductionPromotion` | PASS |
| `TestScenario08PreviewRuntimeSnapshot` | PASS |
| `TestManagedMongoDBLifecycle` | PASS |
| `TestPostgresBackendParity` | PASS |
| `TestPostgresEngineEndToEnd` | PASS |
| `TestPostgresRefusesMissingSchema` | PASS |
| `TestPostgresRejectsTLSDowngrade` | PASS |
| `TestRollbackRemovesGoObjectsByLabel` | PASS |
| `TestDockerLabelsAreStable` | PASS |
| `TestPublicationBridgeLifecycle` | PASS (com bind mounts habilitados) |
| `TestPublicationBridgeActivation` | PASS (com bind mounts habilitados) |

**Execução final completa: 17/17 PASS, `ok … internal/integration 986.577s`,
exit 0.** Log anexado em `evidence/integration-final.log`.

Os testes de integração são opt-in (`CLOUDIFF_MULTISERVICE_INTEGRATION=1`) e
fazem `t.Skip` com motivo quando o daemon não responde; `go test ./...` continua
sem tocar em Docker.

### 4.3 Artefato real (binário `linux/amd64` em container)

Build estático (`CGO_ENABLED=0 GOOS=linux GOARCH=amd64`, `-trimpath -ldflags="-s -w"`),
reprodutível bit a bit (duas compilações, mesmo SHA-256). Smokes executados com o
binário em imagem `scratch`:

```
/healthz                 -> 200 {"ok":true,"service":"cloudif-multiservice-deployment-executor"}
/v1/deployments/dep_...  -> 401 (sem token)
/readyz                  -> 503 (sem Docker CLI na imagem: falha fechada)
SIGTERM                  -> log "shutdown requested" + "shutdown complete", exit 0
```

```
$ sha256sum dist/multiservice-deployment-executor
e9b141c3aba4c6ff655bbd7b6537b5d418d90e4ff3ebce7d9069f19b68f0ebf7
$ sha256sum dist/multiservice-deployment-executor-linux-arm64
a2f536fdc67374417bdd0c877ad20e3b61d88167201ab979335dd2f19ca49769
```

### 4.4 Fechamento local dos gates (esta rodada)

- **Export/paridade (G5 local):** `tools/export_state.py` (leitura `mode=ro`,
  escrita atômica 0600, contagens por tabela) + `TestLegacySQLiteExportParity`
  (`internal/state/export_test.go`): fixture com o schema legado, hash do
  SQLite inalterado, `state.Open` e igualdade campo a campo de deployment,
  runtime state, snapshot e promotion.
- **Unit/rollback (G7/G9 local):** `RuntimeDirectory`/
  `RuntimeDirectoryMode=0700` no unit Go (corrige `/run` tmpfs após boot),
  `IPAddressAllow=10.62.90.20/32` para o Postgres opcional, e
  `TestHardenedUnitContract` (`deploy/unit_test.go`) cobrindo `Conflicts=`,
  hardening, `ReadWritePaths`, `TimeoutStopSec` ≥ 30 s e allowlist.
- **Health/ready:** `TestReadinessFailsClosedWhenDockerUnavailable` cobre
  `503` sem Docker, liveness/`/health` sem auth e retorno a `200` sem restart.
- **Evidência:** `evidence/local-final.log` com `gofmt`, `go vet`,
  `go test -count=1 ./...`, `go test -race -count=1 ./...`, build estático
  `linux/amd64` (`-trimpath -ldflags="-s -w"`, duas vezes, mesmo SHA-256
  `e9b141c3...` do `dist/SHA256SUMS`) e contagem atual: **53 unitários/contrato
  + 17 integração = 70 funções**. `MIGRATION.md §2` foi alinhado ao
  `CUTOVER.md G1`/`README.md` (sem `-buildid=`).
- **Continua BLOCKED (host):** G4 (aplicar schema se `STATE_DSN`), G5 (export
  do `deployments.db` real), G7 (`systemd-analyze`/Docker como serviço),
  G8 no host (W1/307 + checkout Forgejo real), G9 (rollback cronometrado em
  homologação).

## 5. Diferenças conhecidas (mantidas e ampliadas)

`CONTRACT.md §9`: D1 estado JSON, D2 endpoints aditivos + `429`, D3 uid/gid 0
nos binds, D4 import síncrono, D5 lock local de bridge, D6 500 genérico, D7
ordem de chaves do `/health`, D8 rotas inexistentes no release, D9 404 para
métodos não suportados, **D10 TLS opcional**, **D11 backend Postgres opcional**,
**D12 daemon fora → `404 image_not_found` (falha fechada)**.

## 6. Limites que continuam (com dono)

1. **W1/307 (NPM/Cloudflare)** — fora do alcance desta estação; fecha no gate G8
   em homologação (`BLOCKED-HOST.md §1`).
2. **Produção (forja)** — export SQLite→JSON, systemd e paridade de leitura só na
   janela (G5/G7/G9).
3. **Bind mounts do Docker Desktop** — primeiro bind de um diretório novo leva
   ~11 min no engine `docker-vmm`; bridges ficam atrás de
   `CLOUDIFF_INTEGRATION_BIND_MOUNTS=1`. Em Linux não há esse custo.
4. **CA real do Postgres** — `verify-full` não foi exercitado contra o cluster de
   produção (só `require` recusando servidor sem TLS).
5. **Erro de leitura no Postgres vira "registro ausente"** — a interface
   `state.Backend` não carrega erro de leitura (o backend JSON não falha). Falha
   de escrita retorna `500` e fica no log; para leitura, o operador precisa
   alertar em erros de conexão do Postgres (`pg_stat_activity`, log do
   `journalctl`) porque `/readyz` cobre Docker, não o banco.
6. **Binário**: `dist/` foi regerado com `-trimpath -ldflags="-s -w"` (reprodutível bit a bit) e
   `sha256sum` registrado no ticket (gate G1).

## 7. Próximos passos

1. Revisar D1–D12 com o dono do `deployment-broker`.
2. Rodar o gate G8 (8 cenários) no host Linux de homologação, incluindo W1/307.
3. Se o cutover usar Postgres: aplicar `sql/0001_*` (G4) e conferir contagens.
4. Executar `CUTOVER.md` com janela, canário e rollback ensaiado (G9).
