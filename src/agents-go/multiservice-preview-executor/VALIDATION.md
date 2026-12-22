# VALIDATION — multiservice-preview-executor (Go)

- **Data:** 2026-12-14 (sessão de validação, subagente)
- **Módulo:** `C:/Users/aluno/pgh-work/cloudiff-go/agents/multiservice-preview-executor`
- **Release candidate:** `0.1.0-go.1` (versão logada pelo binário), contrato `multiservice-preview-v1`, porta alvo `18227`
- **Base de comparação:** `E:/pgh-work/reports/cloudiff-agents-20261213/forja-code.md` §2.3/§3, `forja-rea.md` §5.2/§10, `ADR-0001-GO-AGENTS.md`, `CONTRACT.md` do módulo
- **Ambiente:** Windows 11, Go 1.26.3 windows/amd64, `GOCACHE`/`GOTMPDIR` em `C:/Users/aluno/AppData/Local/hermes/cache`
- **Escopo:** gate de qualidade, integridade dos arquivos de teste, veredito de cutover. **Sem** alteração de produção, de outros módulos ou de segredos.

## 1. Veredito

**GO condicional.** O RC está aprovado para laboratório e shadow (Fase 1 do `MIGRATION.md`).
**NO-GO para cutover de produção** enquanto as pendências P0 da seção 5 não forem fechadas —
elas já constavam no `STATUS.md` e são de contrato, não de qualidade de código.

### 1.1 Gate de qualidade

| Gate | Resultado | Evidência |
|---|---|---|
| `gofmt -l .` | limpo | nenhum arquivo listado |
| `go vet ./...` | OK | exit 0 |
| `go test -count=1 ./...` | **OK** | 5 pacotes com teste, 85 testes, 0 falhas |
| `go test -race ./...` | **OK** | race detector disponível neste toolchain |
| `go test -shuffle=on ./...` | **OK** | sem dependência de ordem entre testes |
| Cobertura (`-coverpkg=./...`) | **83,5%** | era 79,4% antes desta validação |
| Build host (`CGO_ENABLED=0`, windows/amd64) | OK | 10.440.192 bytes |
| Cross-build `linux/amd64` estático | **OK** | ELF 64-bit, statically linked, stripped, 7.188.642 bytes |
| Cross-build `linux/arm64` estático | OK | ELF 64-bit aarch64, statically linked, stripped |
| Dependências externas | **zero** | `go list -m all` devolve só o módulo local |
| Smoke do binário real | **OK** | `/healthz` 200, `/health` 200, `/readyz` 503 com Docker fora, `/metrics` 200, 401 sem token, 404 em rota desconhecida |

## 2. Integridade dos arquivos de teste (patch falho)

A sessão que construiu o módulo (`deleg_650dd193/task-4`, 2026-12-13) registrou falhas de ferramenta:

| Hora | Arquivo | Resultado reportado | Situação do arquivo |
|---|---|---|---|
| 22:04:42 | `internal/dockerapi/client_test.go` | `write_file ERROR` (timeout, `bytes_written: 0`) | **gravado** (12.134 bytes no disco às 22:04) e corrigido às 22:05 |
| 22:08:13 | `internal/preview/service_test.go` | `patch ERROR` + aviso "modified since you last read" | **íntegro** |
| 22:09:36 | `internal/preview/normalize_test.go` | `patch ERROR` + aviso "modified since you last read" | **íntegro** |

Os dois arquivos de teste sinalizados são `service_test.go` e `normalize_test.go` (os únicos com o aviso de arquivo modificado). Ambos foram submetidos a auditoria de integridade:

| Verificação | Resultado |
|---|---|
| Compilação do pacote de teste | OK (`go test` e `go vet`) |
| Balanceamento de chaves / fim de arquivo | OK — ambos terminam com `}` e newline final (checado em `od -c`) |
| Truncamento | ausente — nenhuma função cortada, nenhum bloco vazio |
| Duplicação por patch aplicado duas vezes | ausente — nenhuma declaração repetida, nenhuma linha longa duplicada |
| Conjunto de helpers | completo e sem colisão (`repeat`, `validPayload`, `requireContractError`, `newHarness`, `payloadPreviewID`, `backendPort`) |
| 4 correções da sessão original | **presentes** — `now.Add(901s)` nas linhas 417/549 de `service_test.go`, `len(expired) != 1` em `state_test.go:70`, `contract.MaxBody+1` em `server_test.go:395`, nenhum resquício de `itoa` |
| `gofmt -l` | limpo |
| Suíte | verde, incluindo `-race` e `-shuffle=on` |

**Conclusão da auditoria:** o patch abortado **não** deixou conteúdo parcial ou corrompido; os dois arquivos estavam completos e verdes. O dano real foi de **cobertura**: os casos que o patch abortado deveria cobrir continuavam ausentes. Isso foi corrigido nesta validação com testes aditivos (nenhuma linha de produção alterada):

| Arquivo | Testes novos | Cobre |
|---|---:|---|
| `internal/preview/service_test.go` | 5 | `image_not_found` 404 sem efeitos; `preview_port_unavailable` 502 com cleanup; falha transitória de `docker ps` no status (502, preview continua `running`); proxy em preview não-`running` 404; repasse de 3xx com `Location` (CONTRACT §9.3) |
| `internal/preview/normalize_test.go` | 2 | rejeição de número fracionário (`config_revision`, `ttl_seconds`, `port`) conforme CONTRACT §9.7; defaults legados (`healthcheck=/`, `stripPrefix=false`, ordenação da raiz) |
| `internal/preview/probe_test.go` | 4 | `HTTPProbe`: 404 conta como pronto, 503 nunca fica pronto, porta fechada = `connection_error`, contexto cancelado = `context_canceled`, `User-Agent` e path corretos |
| `internal/httpapi/server_test.go` | 3 | caminho `500 preview_executor_failed` sem `documentation` e com `Cache-Control: no-store`; `HEAD` no proxy sem corpo, `Content-Length: 0` e `no-store` default; `/health?query` responde health (CONTRACT §9.11) |
| `internal/state/state_test.go` | 1 | `File.ListExpired` e `File.Path` (caminho de TTL realmente usado em produção, antes só testado em `Memory`) |

Total: **70 → 85 testes**. Cobertura por função que estava em 0% e agora tem teste: `HTTPProbe`, `writeGenericError`, `File.ListExpired`, `File.Path`.

## 3. Evidência bruta

```text
$ go version
go version go1.26.3 windows/amd64

$ gofmt -l .
(nenhum arquivo)

$ go vet ./...
VET_EXIT=0

$ go test -count=1 ./...
ok  .../internal/config     0.972s
ok  .../internal/dockerapi  2.525s
ok  .../internal/httpapi    3.157s
ok  .../internal/preview    4.567s
ok  .../internal/state      0.947s

$ go test -count=1 -race ./...
ok  .../internal/config 2.067s
ok  .../internal/dockerapi 3.238s
ok  .../internal/httpapi 4.066s
ok  .../internal/preview 5.534s
ok  .../internal/state 1.649s

$ go test -count=1 -shuffle=on ./...
ok  (5 pacotes, nenhuma dependencia de ordem)

$ go test -count=1 -coverpkg=./... -coverprofile=cover.out ./...
total:  (statements)  83.5%
```

```text
$ CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o mpe-linux-amd64 ./cmd/multiservice-preview-executor
ELF 64-bit LSB executable, x86-64, statically linked, stripped, 7188642 bytes

$ CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o mpe-linux-arm64 ./cmd/multiservice-preview-executor
ELF 64-bit LSB executable, ARM aarch64, statically linked, stripped

$ go list -m all
cloudiff.local/agents/multiservice-preview-executor   (nenhum require)
```

Smoke do binário real (porta 18397, `DOCKER_HOST=tcp://127.0.0.1:1` para simular Docker fora):

```text
GET  /healthz   -> 200
GET  /health    -> 200 {"networkInternal":true,"ok":true,"portsLoopbackOnly":true,"previews":{},"service":"cloudif-multiservice-preview-executor","ttlCleanup":true}
GET  /readyz    -> 503 {"checks":{"docker":"unavailable","state":"ok"},"ok":false}
GET  /metrics   -> 200 text/plain; version=0.0.4, 131 linhas, cloudiff_executor_requests_total{code,op}
POST /v1/previews (sem token) -> 401 unauthorized
GET  /nope (com token)        -> 404 not_found
```

Logs JSON do processo confirmam `version=0.1.0-go.1`, `token_configured=true` (sem eco do token), `X-Request-Id` por request e duração em ms.

## 4. Contrato x teste (matriz de equivalência)

| CONTRACT.md | Item | Teste que prova | Estado |
|---|---|---|---|
| §1 | Headers legados, `Cache-Control: no-store`, `nosniff`, `Server: CloudIFFPreviewExecutor/1` | `TestResponseHeadersMatchLegacy` | OK |
| §1 | `X-Request-Id` ecoado (≤128) ou gerado | `TestRequestIDIsPropagated` | OK |
| §1 | Bearer em tempo constante, token vazio = 401 fail-closed | `TestProtectedEndpointsRequireBearer` | OK |
| §1 | Corpo máximo 2 MiB (413 na entrada, 502 na saída) | `TestCreateRejectsOversizedBody`, `TestProxyRejectsOversizedUpstreamResponse` | OK |
| §2 | Rotas legadas create/status/delete/proxy | `TestCreateStatusDeleteFlow`, `TestProxyEndToEndFiltersHeaders` | OK |
| §2 | Rota/método desconhecido = 404 JSON (não 501 HTML) | `TestUnsupportedMethodIsNotFound` | OK |
| §3 | Gramática, limites 1/16/17 serviços, TTL 300/7200, digests, rotas | `normalize_test.go` (10 testes) | OK |
| §3 | Defaults `healthcheck=/`, `stripPrefix=false`, ordenação desc | `TestNormalizeAppliesLegacyDefaults`, `TestMatchRouteLongestPrefixAndStrip` | OK |
| §3.3 | Labels de imagem e política não-root | `TestCreateRejectsImageLabelMismatchBeforeSideEffects`, `TestCreateRejectsRootImage` | OK |
| §3.3 | Imagem inexistente = 404 `image_not_found` sem efeitos | `TestCreateRejectsUnknownImageBeforeSideEffects` | **novo** |
| §4.1 | Resposta de criação (201, sem `host_port`/`image_validation`) | `TestCreateSuccess` | OK |
| §4.2 | Status + reconciliação de container ausente/parado | `TestStatusMarksMissingContainerFailed`, `TestStatusMarksStoppedContainerFailed` | OK |
| §4.2 | Falha transitória de `ps` não marca `failed` (CONTRACT §9.5) | `TestStatusListFailureDoesNotMarkPreviewFailed` | **novo** |
| §4.3 | Remoção, TTL vencido, preview inexistente | `TestDeleteRemovesResourcesAndRecordsStatus`, `TestExpireOnceDeletesExpiredPreview`, `TestDeleteUnknownPreview` | OK |
| §4.4 | `/health` sem auth e sem vazamento + `/health?query` (§9.11) | `TestHealthIsUnauthenticatedAndLeakFree`, `TestHealthAcceptsQueryString` | OK / **novo** |
| §4.5 | Idempotência por plano e conflito 409 | `TestCreateIsIdempotentForSamePlan`, `TestCreateConflictsOnDifferentPlan` | OK |
| §5 | Catálogo de erros, envelope e `documentation` | matriz de `TestCreateRejectsInvalidPayloads` + testes HTTP 401/404/409/413/422/503 | OK |
| §5 | Erro interno inesperado = 500 `preview_executor_failed` sem `documentation` | `TestHealthReturnsGenericErrorWhenStateFails` | **novo** |
| §6 | Endurecimento do container (read-only, cap-drop, no-new-privileges, pids, memória, cpus, restart, tmpfs, bind loopback) | `TestCreateAndStartContainerSpec` | OK |
| §6 | Cleanup em falha de health/container e retry após crash | `TestCreateHealthFailureCleansUpAndPersists`, `TestCreateContainerFailureCleansUpAndPersists`, `TestCreateReplacesStaleContainersFromCrashedAttempt` | OK |
| §6 | Porta loopback ausente = 502 `preview_port_unavailable` | `TestCreateRejectsContainerWithoutLoopbackPort` | **novo** |
| §6 | Sonda HTTP real: 1 s de intervalo, qualquer status <500 pronto | `probe_test.go` (4 testes) | **novo** |
| §7 | Allowlist de request/response, cookie e authorization nunca repassados, `X-Forwarded-Prefix` | `TestProxyForwardsFilteredHeadersAndStripsPrefix`, `TestProxyEndToEndFiltersHeaders` | OK |
| §7 | `HEAD` sem corpo + `Content-Length: 0` + `no-store` default | `TestProxyHeadHasNoBodyAndNoStoreDefault` | **novo** |
| §7 | 3xx repassado ao cliente (CONTRACT §9.3) | `TestProxyPassesRedirectsToTheClient` | **novo** |
| §7 | Proxy em preview não-`running` = 404 | `TestProxyRejectsPreviewThatIsNotRunning` | **novo** |
| §7 | Proxy após TTL = 410 `preview_expired` + remoção | `TestProxyExpiredReturns410AndDeletes` | OK |
| §8 | `/healthz`, `/readyz`, `/metrics` (Prometheus) | `TestHealthzReadyzMetrics`, `TestMetricsCountCreateAndReplay` + smoke do binário | OK |
| §9.1 | `invalid_json` = 400 (Python devolvia 500) | `TestCreateRejectsInvalidJSON`, `TestCreateRejectsTrailingJSON` | OK |
| §9.7 | Coerção numérica rejeita float | `TestNormalizeRejectsFractionalNumbers` | **novo** |
| §9.8 | Estado JSON atômico `0600`, chaves internas preservadas e omitidas do fio | `TestFileStorePersistsAcrossReopen` | OK |
| §9.12 | Retenção de linhas terminais sem podar `running` | `TestFileStorePrunesTerminalRows`, `TestFileStoreListExpiredAndPath` | OK / **novo** |

Itens do CONTRACT §10 (`workspace-bridges`, Mongo, `env-file`, segredos efêmeros, `runtime_variables`, Postgres) seguem **fora do contrato implementado** e estão listados como P0 na seção 5.

## 5. Gaps e pendências

### P0 — bloqueiam cutover de produção

| # | Gap | Origem | Por que bloqueia |
|---:|---|---|---|
| 1 | `POST /v1/workspace-bridges` não implementado | `forja-code.md` §2.3 (release do host), `STATUS.md` 1, `CONTRACT.md` §10 | se o release `u47` for o alvo, falta uma rota que o portal usa |
| 2 | MongoDB efêmero por preview, `env-file`, segredos efêmeros, `runtime_variable_collision` ausentes | `forja-code.md` §2.3 (659 linhas), `STATUS.md` 2 | previews que usam Mongo/segredos não sobem |
| 3 | `runtime_variables`, `generated_secrets`, `dependencies` não fazem parte do payload aceito | `STATUS.md` 3 | se o portal já envia esses campos, o broker/executor precisa da mesma versão de contrato |
| 4 | Equivalência/shadow contra o Python não executada | ADR-0001 (critério de aceite), `STATUS.md` 8 | o ADR só autoriza substituição após teste de equivalência |

### P1 — corrigir antes de produção (não impedem laboratório)

| # | Gap | Evidência nesta validação |
|---:|---|---|
| 5 | `DELETE` de preview `failed` não tem teste; e se o `Status` interno falhar (Docker fora), o `Delete` responde 502 em vez de remover | leitura de `service.go:358-388` |
| 6 | `removePreviewContainers` conta a remoção mesmo quando `RemoveContainer` devolve erro, então `containersRemoved` pode superestimar | `service.go:555-577` |
| 7 | Replay idempotente pode devolver `status=failed` com `idempotent=true` se a reconciliação derrubar o preview na mesma chamada | `service.go:143-153` + `Status` |
| 8 | `Proxy` com `HostPort == 0` monta URL `127.0.0.1:0` e cai no 500 genérico em vez de `preview_port_unavailable` 502 | `service.go:438` vs `CONTRACT.md` §5 |
| 9 | `RunExpiry` (loop de tick + retenção) sem teste; só `ExpireOnce` é exercitado | cobertura 0% em `service.go:500` |
| 10 | Unit systemd ainda não instalada | `MIGRATION.md` §5, `STATUS.md` 12 |

### P2 — fase 2

- Fixar versão da Docker API (caminhos não versionados hoje), TLS/mTLS e `npipe://`.
- Postgres/idempotência distribuída e auditoria com retenção (`STATUS.md` 4).
- Medir RSS e p99 de `/healthz` contra as metas do ADR (`STATUS.md` 7).
- Tratar `previews.db` legado no cutover (`STATUS.md` 10).

## 6. O que mudou nesta validação

Somente testes e documentação deste módulo. **Nenhum** arquivo de produção, `go.mod`, outro agente ou segredo foi alterado.

| Arquivo | Mudança |
|---|---|
| `internal/preview/service_test.go` | import de `internal/engine`; +5 testes (imagem inexistente, porta ausente, falha de listagem, proxy não-running, 3xx) |
| `internal/preview/normalize_test.go` | import de `encoding/json`; +2 testes (float rejeitado, defaults legados) |
| `internal/preview/probe_test.go` | **novo** — 4 testes de `HTTPProbe` |
| `internal/httpapi/server_test.go` | +3 testes e o helper `failingStore` (500 genérico, HEAD/no-store, `/health?query`) |
| `internal/state/state_test.go` | +1 teste (`File.ListExpired` + `File.Path`) |
| `README.md`, `STATUS.md` | contagem 70 → 85 testes e áreas cobertas |
| `VALIDATION.md` | **novo** — este documento |

## 7. Como reproduzir

```bash
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/multiservice-preview-executor
export GOCACHE="C:/Users/aluno/AppData/Local/hermes/cache/gocache"
export GOTMPDIR="C:/Users/aluno/AppData/Local/hermes/cache/gotmp"
gofmt -l .
go vet ./...
go test -count=1 ./...
go test -count=1 -race ./...
go test -count=1 -shuffle=on ./...
go test -count=1 -coverpkg=./... -coverprofile=cover.out ./... && go tool cover -func=cover.out | tail -1
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o /tmp/mpe ./cmd/multiservice-preview-executor
file /tmp/mpe
```

Smoke: exportar `CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST=127.0.0.1`, `..._PORT=18397`, `CLOUDIF_PREVIEW_EXECUTOR_TOKEN=smoke-token`, `CLOUDIF_PREVIEW_EXECUTOR_STATE=<tmp>/previews.json` e `DOCKER_HOST=tcp://127.0.0.1:1`; subir o binário e chamar `/healthz`, `/health`, `/readyz`, `/metrics`, `POST /v1/previews` sem token (401) e uma rota inexistente com token (404).

## 8. Condições para GO pleno

1. Fechar P0 1–3 (escopo do release real decidido pelo operador) e repetir este gate.
2. Rodar a Fase 1 do `MIGRATION.md` em laboratório com payloads reais gravados do broker (sem segredos): replay 3x, crash no meio, Docker parado, proxy, TTL.
3. Corrigir os P1 5–8 e adicionar os testes correspondentes.
4. Medir RSS/p99 e ajustar `MemoryMax` (hoje 256M proposto).
5. Cutover da unit systemd com rollback ensaiado, mantendo o Python como rollback.

Enquanto 1 e 2 não acontecerem, o veredito permanece **GO condicional para laboratório/shadow, NO-GO para produção**.

---

Assinatura: validação executada em 2026-12-14 por subagente Hermes; comandos e saídas acima foram reproduzidos neste host, sem acesso à forja e sem ler segredos.

---

# 9. Sessão 2026-12-14 — fechamento do P0 possível, shadow e gate

Escopo: fechar o que tem contrato, provar equivalência contra o Python, deixar o
cutover gateado e registrar o que depende do host. **Nenhum** acesso a produção,
SSH, segredo ou container; nenhuma alteração fora deste módulo.

## 9.1 Veredito atualizado

| P0 | Estado |
|---:|---|
| 1 `POST /v1/workspace-bridges` | **bloqueado** — sem contrato no material local (`BLOCKED-HOST.md` §2) |
| 2 Mongo/env-file/segredos efêmeros | **bloqueado** — idem |
| 3 `runtime_variables`/`generated_secrets`/`dependencies` | **bloqueado** — idem |
| 4 Equivalência/shadow com o Python | **fechado** — 67 casos, 0 falhas (`shadow/out/report.md`) |

Novo fato que explica o bloqueio: o release do host é medido em **659 linhas /
53,2 KB** (`forja-code.md` §2.3) e a cópia local tem **362 linhas / 26 385 B**,
sem nenhuma das funcionalidades atribuídas ao `u47`. A afirmação anterior do
README de que a cópia local *era* o release `u47` foi corrigida.

Gate de qualidade desta sessão:

| Gate | Resultado |
|---|---|
| `gofmt -l .` | limpo |
| `go vet ./...` | exit 0 |
| `go test -count=1 ./...` | **97 testes, 0 falhas** (era 85) |
| `go test -race ./...` | OK neste toolchain (a nota anterior de "Windows sem race" estava errada) |
| `go test -shuffle=on ./...` | OK |
| Cobertura `-coverpkg=./...` | **83,8 %** (era 83,5 %) |
| Build estático amd64 / arm64 | 7 200 930 B / 6 684 834 B, both stripped |
| `go list -m all` | só o módulo local |
| Shadow Go × Python | **67 casos, 0 falhas** — 53 `MATCH`, 12 `DECLARED-DIFF`, 1 `GO-ONLY`, 1 `DECLARED-NO-DIFF` |

## 9.2 O que o shadow prova

Harness em [`shadow/`](shadow/README.md): o binário Go e o Python de referência
**sem patch** rodam contra a mesma matriz, cada um com um Docker falso em
processo (Engine API + `docker.exe` shim), e o resultado é comparado em três
níveis:

1. **fio** — status, `content-type`/`cache-control`/`nosniff`/`server`/
   `content-length`, corpo JSON normalizado (timestamps viram `<timestamp>`);
2. **expectativa de contrato** fixada por caso no Go (pega o caso "os dois erram
   igual");
3. **efeitos Docker** — nome, imagem, labels, rede (`internal`, labels), alias,
   porta de loopback, `read_only`, `cap_drop`, `security_opt`, `pids`, `memory`,
   `nano_cpus`, `restart`, `tmpfs`.

Cobertura: 1/2/16/17/0 serviços, todas as gramáticas e limites (TTL 299/300/7200/
7201, portas, digests, rotas, healthcheck), prova de imagem (label, root,
inexistente), idempotência e conflito, proxy (filtros, strip, maior prefixo,
HEAD, 3xx, 2 MiB, 410), reconciliação de container morto, delete (inclusive de
preview falho e duas vezes), TTL com fast-forward e falha do Engine no `run`.

## 9.3 Diferenças novas descobertas pelo shadow

Três divergências reais que não estavam no CONTRACT §9 anterior e foram
declaradas em vez de silenciadas:

| Item | Python (362 linhas) | Go | Impacto |
|---|---|---|---|
| `image_not_found` (§9.14) | 502 `docker_operation_failed` — o `docker image inspect` falha antes do check de lista vazia, o 404 era código morto | 404 `image_not_found`, sem efeito colateral | o broker precisa tratar 404 como "imagem não existe" (antes via 502) |
| `unauthorized`/`not_found` (§9.15) | objeto `error` sem `documentation` | com `documentation` | chave aditiva; contrato §5 manda incluir |
| Replay após reconciliação (§9.16) | 201 com `status=failed` e `idempotent=true` | 409 `preview_id_conflict` | cliente não recebe mais "sucesso" de preview morto |

Também foi documentado o comportamento do header `Server`: o Python emite
`CloudIFFPreviewExecutor/1 Python/3.11.15` (banner do interpretador); o Go emite
exatamente o valor do contrato. Divergência deliberada, registrada no relatório.

## 9.4 P1 fechados nesta sessão

| # (VALIDAÇÃO §5) | Correção | Teste |
|---:|---|---|
| 5 | `DELETE` continua funcionando com o Docker fora (reconciliação best-effort; 400/404 preservados) | `TestDeleteSucceedsWhenDockerListingFails` |
| 6 | `containersRemoved` só conta remoções concluídas | `TestDeleteCountsOnlySuccessfulRemovals` |
| 7 | replay idempotente não devolve preview rebaixado (409) | `TestIdempotentReplayRejectsPreviewThatStoppedRunning` |
| 8 | proxy com `HostPort==0` → 502 `preview_port_unavailable` | `TestProxyRejectsPreviewWithoutLoopbackPort` |

O P1 9 (`RunExpiry` sem teste) e o 10 (unit systemd) continuam abertos: o
primeiro é teste de timing (risco de flake), o segundo é cutover.

## 9.5 Gate de deriva de contrato (novo)

`internal/preview/extensions.go` detecta os campos do release do host no payload
e, com `CLOUDIF_PREVIEW_STRICT_PAYLOAD=1`, responde `422 unsupported_contract_field`
com `detail.fields` **antes de qualquer efeito Docker**; no modo default apenas
conta em `cloudiff_executor_unsupported_payload_fields_total{field}` e loga — ou
seja, o comportamento de fio continua idêntico ao legado. Testes:
`extensions_test.go` (5 casos) e `config/strict_test.go` (3 casos).

Isso é o que permite o caminho condicional do `CUTOVER.md` §4: substituir o
Python sem o contrato do `u47` **desde que** o canary prove deriva zero.

## 9.6 Como reproduzir

```bash
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/multiservice-preview-executor
export GOCACHE="C:/Users/aluno/AppData/Local/hermes/cache/gocache"
export GOTMPDIR="C:/Users/aluno/AppData/Local/hermes/cache/gotmp"
gofmt -l . && go vet ./... && go test -count=1 ./...
go test -count=1 -race ./... && go test -count=1 -shuffle=on ./...
go test -count=1 -coverpkg=./... -coverprofile=cover.out ./... && go tool cover -func=cover.out | tail -1
cd shadow && python shadow.py        # 67 casos; exit 0 = gate verde
```

O shadow precisa de `python` (3.11+) no PATH e da cópia de referência em
`CLOUDIF_PREVIEW_REFERENCE`. Não usa daemon Docker, imagem, registry ou rede
externa.

---

# 10. Sessão 2026-12-14 (retomada) — P0 restantes: só o que é local

## 10.1 Veredito

**BLOCKED para produção** (P0 1–3 sem contrato do host); **PRONTO localmente**
(strict payload, validação, unit e scripts de cutover condicional/rollback).
Nenhum contrato `u47` foi inventado; nenhum acesso a produção/SSH/segredo.

## 10.2 Mudanças

| Arquivo | Mudança |
|---|---|
| `internal/preview/extensions.go` | `UnsupportedRoute` (só `/v1/workspace-bridges` e subcaminhos, label constante); `applications` aceita `[]any` e `[]map[string]any`; detecção por presença (inclusive `null`). |
| `internal/preview/service.go` | Deriva detectada **antes** de `Normalize`: strict recusa com 422 mesmo com outro campo inválido; default conta/loga deriva e devolve o erro legado; `rawPreviewID` só loga id que casa com a gramática. |
| `internal/preview/normalize.go` | `float64` fracionário rejeitado (CONTRACT §9.7) para chamadores programáticos; integral continua aceito. |
| `internal/metrics/metrics.go` | `cloudiff_executor_unsupported_route_requests_total{route}` (label = rota constante, nunca caminho cru). |
| `internal/httpapi/server.go` | Rota u47-only: 404 legado + contador + warn; `op="unsupported_route"`; auth antes (401 não conta). |
| `cmd/.../main.go` | Flag `-version` (uso operacional; não toca o contrato HTTP). |
| `internal/preview/extensions_test.go` | +6 testes: strict antes da validação, default conta em payload inválido, log só com preview_id válido, `[]map`, presença com `null`, `UnsupportedRoute`. |
| `internal/preview/normalize_test.go` | +1 teste: `float64` fracionário rejeitado / integral aceito. |
| `internal/httpapi/server_test.go` | +1 teste: `/v1/workspace-bridges` 404 + contadores + `op=unsupported_route`, 401 sem contar, sem vazar input nos labels. |
| `deploy/` | unit systemd, env example, `preflight.sh`, `cutover.sh`, `rollback.sh`, `host-readonly-evidence.sh`, `README.md`. |
| `CONTRACT.md` §8/§11, `BLOCKED-HOST.md` §6, `CUTOVER.md` §4/§11, `STATUS.md` §7 | documentação correspondente. |

## 10.3 Evidência bruta (Windows 11, Go 1.26.3, `GOCACHE`/`GOTMPDIR` em C:)

```text
gofmt -l .                              -> sem saída
go vet ./...                            -> exit 0
go test -count=1 ./...                  -> ok (config, dockerapi, httpapi, preview, state) · 105 testes
go test -count=1 -race ./...            -> ok
go test -count=1 -shuffle=on ./...      -> ok
cobertura (-coverpkg=./...)             -> 84.0 %
CGO_ENABLED=0 GOOS=linux GOARCH=amd64  -> ELF 64-bit statically linked, stripped, 7 233 698 B
  sha256 c382e8e71e9454fce23b64fc0e7b37deb31a5810ab35a7bb859fdeb71b4bbd14
CGO_ENABLED=0 GOOS=linux GOARCH=arm64  -> sha256 a9293f41367823aabcada2535ecafcb67f16404b7b070df3150abb4202fb0251
go run ./cmd/multiservice-preview-executor -version -> multiservice-preview-executor 0.1.0-go.1
bash -n deploy/{preflight,cutover,rollback,host-readonly-evidence}.sh -> OK
```

`shadow/` (67 casos) não foi reexecutado nesta retomada; a mudança de fio é
nula para payloads legados (sem extensões, `Normalize` é a primeira coisa que
roda, como antes) e o smoke do gate (`smoke_strict.py`) deve ser reexecutado
antes do cutover (`CUTOVER.md` G8).

## 10.4 Bloqueios que permanecem (host)

1. `POST /v1/workspace-bridges`: handler, schema de entrada/saída, efeitos
   Docker, TTL, idempotência e caller (broker `:18228` ou workspace-broker).
2. MongoDB efêmero, `env-file` por serviço, segredos efêmeros e
   `runtime_variable_collision`: nomes das env injetadas, formato/limpeza do
   env-file, algoritmo/tamanho dos segredos, imagem/digest e limites do Mongo,
   contagem no teto de 1–16 e forma exata do 409.
3. `runtime_variables`/`generated_secrets`/`dependencies`: schema JSON, regra de
   colisão, redação/`secrets_included` e o que o broker realmente envia.

Ler no host (read-only, sem segredo): `deploy/host-readonly-evidence.sh` (ver
`BLOCKED-HOST.md` §4). Só depois disso P0 1–3 podem ser implementados com
contrato congelado + testes + casos novos de shadow.
