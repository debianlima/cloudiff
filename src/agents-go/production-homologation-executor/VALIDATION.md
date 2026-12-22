# VALIDATION — production-homologation-executor (Go)

**Data:** 2026-12-14 (BRT), janela 02:15–03:50 (RC-1) e 09:00–11:00 (RC-2)
**Módulo:** `C:/Users/aluno/pgh-work/cloudiff-go/agents/production-homologation-executor`
**Base:** `ADR-0001-GO-AGENTS.md`, `CONTRACT.md`, `MIGRATION.md`, `CUTOVER.md`,
`E:/pgh-work/reports/cloudiff-agents-20261213/forja-code.md` (§2.3, §4.4, §9),
`forja-rea.md` (§5, §10) e o código-fonte Python real (88 linhas) em
`E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/production-homologation-executor-current/`.
**Escopo:** validação local e de laboratório. Nenhum host de produção, SSH,
daemon de produção, segredo ou outro módulo foi tocado. O Docker usado é o
engine local da estação de trabalho (Linux 29.10.1, Docker Desktop), com rede,
volume e containers próprios, removidos ao final.

## 1. Veredito

**RC-2 — gates de código e de laboratório fechados; cutover de produção ainda NÃO aprovado.**

O que mudou em relação ao RC-1: a comparação lado a lado com o **Python real**
foi executada contra um daemon Docker real; o comportamento de cancelamento, de
parada (SIGTERM) e de importação de estado foi medido; e a unidade systemd foi
corrigida para o orçamento de parada. Restam **gates de host**: soak de 24 h no
alvo, aplicação da unit e shadow no host, janela aprovada.

| Critério do ADR-0001 | Resultado | Evidência |
|---|---|---|
| contrato e mensagens equivalentes | **PASS** — 31 passos, 0 divergência não documentada | §4 |
| health/ready e métricas | **PASS** | §4, §5.3 |
| timeouts, retry e shutdown gracioso | **PASS com correção** (G4 fechado) | §5.5 |
| testes unitários e de contrato | **PASS** — 8 pacotes, `-race`, cobertura | §3 |
| comparação com o comportamento documentado | **PASS lado a lado real** | §4 |
| cutover com rollback testado | **parcial**: rollback real testado em lab; rollback de produção pendente de janela | §5.1, `CUTOVER.md` §6 |

## 2. O que esta rodada mudou

| Arquivo | Mudança |
|---|---|
| `internal/cli/cli.go` | `warnShutdownBudget`: avisa no journald quando `SHUTDOWN_TIMEOUT < DEPLOY_TIMEOUT` (a janela que aborta a troca de alias) |
| `internal/cli/cli_test.go` | teste do aviso |
| `internal/httpapi/server_test.go` | `TestWrongJSONTypesFollowDocumentedDifference` (6 tipos errados fixados), `TestQueryStringIsIgnoredInRouting`, e `newHarnessWith` passou a honrar todos os overrides (G13) |
| `deploy/*.service`, `deploy/*.env.example` | unit endurecida com `TimeoutStopSec=210s`, `KillMode=mixed`, limites de restart e orçamento coerente |
| `scripts/*` | harness de laboratório (`lab-real-docker.sh`, `scenario.sh`, `diff.py`), `preflight.sh`, `soak.sh`, `rollback-drill.sh` e fixture do artefato |
| `CUTOVER.md`, `BLOCKED-HOST.md` | registro de gates, janela, rollback em 3 camadas e comandos de host |
| `CONTRACT.md` §5/§9 | notas operacionais (smoke em 2 s, containers não coletados, dupla rede) e a diferença 6a |
| `MIGRATION.md` §2/§4–§7 | gates, unit real, sequência, rollback e resultados medidos |

## 3. Evidência estática

`GOCACHE`/`GOTMPDIR`/`GOPATH` em `C:/Users/aluno/AppData/Local/hermes/cache`.

| Comando | Resultado |
|---|---|
| `go version` | `go1.26.3 windows/amd64` |
| `gofmt -l .` | vazio |
| `go vet ./...` | limpo |
| `go test ./...` | **8 pacotes `ok`** (`cmd` e `testkit` sem testes) |
| `go test -race ./internal/homologation ./internal/httpapi` | `ok` |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w"` | ELF 64-bit estático, 7.291.042 bytes |
| `go list -deps ./...` | stdlib + pacotes internos |

### Cobertura

| Pacote | RC-1 | RC-2 |
|---|---:|---:|
| `internal/metrics` | 90.8% | 90.8% |
| `internal/httpapi` | 83.0% | **85.0%** |
| `internal/config` | 83.1% | 83.1% |
| `internal/domain` | 77.1% | 77.1% |
| `internal/homologation` | 72.1% | 72.1% |
| `internal/runtime` | 69.6% | 69.6% |
| `internal/state` | 66.1% | 66.1% |
| `internal/cli` | 42.2% | **47.3%** |

## 4. Lado a lado: Python real × Go, mesmo daemon

Montagem (efêmera, fora do repositório):

- rede `cloudif-publications` com `--subnet 10.62.91.0/24`; o executor roda em
  container com IP **10.62.91.2**, então o Python roda **sem alteração**
  (bind, DB e rede originais).
- socket Docker montado; volume próprio em `/var/lib/cloudif/production-homologation`.
- artefato `phe-health` (imagem `scratch`, `USER 65532:65532`) servindo
  `GET /__cloudif_health` → `{"ok":true}` (sha256 `4062ed…50f93`, 11 bytes).
- 31 passos idênticos nos dois executores; capturas de status, headers e corpo.

| Resultado | Passos |
|---|---|
| `IDENTICAL` (corpo byte a byte) | 22 |
| `SAME` (só `created_at`/`activated_at`/`removed_at`) | 3 (`deploy_1_replay`, `status_two_releases`, `status_after_rollback`) |
| `DIFF` documentada | 6 |

Corpos **byte-idênticos** (não só equivalentes): `health`, `deploy_1`,
`deploy_2`, `rollback_ok`, `deploy_image_missing`, `deploy_bad_exec`,
`deploy_wrong_slug`, `rollback_prev_stopped`, `rollback_twice`,
`status_empty`, `unauthorized`, `not_found`, `invalid_json`.

As 6 diferenças, todas já previstas em `CONTRACT.md` §9:

| Passo | Python | Go | Regra |
|---|---:|---:|---|
| `deploy_null` (`null`) | 502 | 400 `invalid_request` | §9 #6 |
| `deploy_array` (`["project_slug",…]`) | 502 | 400 `invalid_request` | §9 #6 |
| `deploy_numeric_image` (`artifact_image_id: 4242`) | 502 | 400 `invalid_image_id` | §9 #6a |
| `deploy_oversized` (86 KB) | 400 `invalid_json` | **413** `payload_too_large` | §9 #5 |
| `put_health` (`PUT /health`) | **501 HTML** | 405 JSON + `Allow` | §9 #7 |
| `status_query` (`/v1/status?probe=1`) | 404 | 200 | §9 #8 |

Nenhuma diferença aparece no tráfego real do broker: ele envia sempre o objeto
com as três chaves string, em rotas sem query string, com corpos pequenos e
GET/POST.

### Efeitos no Docker (idênticos)

`docker inspect` do candidato após o deploy, nos dois executores:

```
ReadonlyRootfs=true  User=65532:65532  CapDrop=["ALL"]  Memory=134217728
PidsLimit=128  Tmpfs={"/tmp":"rw,noexec,nosuid,size=16m,mode=1777"}
SecurityOpt=["no-new-privileges"]  PortBindings={}  PublishedPorts={"8080/tcp":null}
Networks: cloudif-publications aliases=["cloudif-prod-homologation"], bridge (sem alias)
```

Depois do rollback: alias de volta no container do release 1, `running=true`.
Após o replay: `idempotent=true`, linha armazenada ecoada, **nenhum** container
novo (`docker ps` inalterado).

## 5. Comportamento com Docker real

### 5.1 Deploy, replay, segundo deploy, rollback

- deploy 1 → 200, `release_id=1`, `rollback_ready=false`, smoke pré/pós 200.
- replay → 200 `idempotent=true`, sem efeito.
- deploy 2 → 200, `previous_release_id=1`, `rollback_ready=true`, release 1 `standby`.
- rollback com o container anterior **parado** → 502 `operation_failed`, alias intacto.
- rollback com o anterior no ar → 200 `from=2 to=1`, alias movido e smoke pós 200.
- segundo rollback → 400 `previous_release_missing`.
- imagem com `Config.User` vazio (root) → 400 `image_not_rootless` nos dois.

### 5.2 Artefato lento (G14)

Artefato que só escuta depois de 45 s → falha no **smoke pré-switch** em ~2,8 s
(502, código interno `candidate_smoke_failed`), estado intocado. É idêntico ao
Python: o contrato espera 2 s e faz **um** smoke antes da troca. Artefatos
precisam expor `/__cloudif_health` em ~2 s.

### 5.3 Soak de fumaça (20 min, Docker real, com deploy churn)

- 23.996 requisições a `/health` a 20 rps, **0 erros, 0 não-200**.
- p50 0,93 ms · p95 1,38 ms · p99 **1,95 ms** · máx 10,8 ms.
- RSS do processo (só o serviço): **22,7 MiB**, 18 threads. Container inteiro
  durante deploys: ~50–54 MiB (inclui os `docker` CLI filhos).
- 10 deploys + 3 rollbacks, todos 200; estado final 10 releases, corrente 10.
- 10 containers `cloudif-prod-h-*` vivos ao final — **um por deploy**. Não é
  regressão: o Python faz igual (o anterior é o alvo de rollback e nada coleta
  os mais antigos). Ver `CONTRACT.md` §5, nota operacional (G16).

### 5.4 Cancelamento de cliente (correção preservada)

Deploy com cliente que desiste em 2 s (`curl -m 2`, exit 28) enquanto o deploy
leva ~4,3 s:

- `state.json` gravado com release 1 `active` e `post_switch_smoke` presente;
- container com o alias `cloudif-prod-homologation` na rede;
- log do serviço: `POST /v1/deploy status=200 duration_ms=4326`.

Prova que `context.WithoutCancel` mantém a troca de alias mesmo com o cliente
desconectado — e que `TestMutatingOperationsIgnoreClientDisconnect` cobre a
regressão.

### 5.5 Parada (SIGTERM) durante deploy — G4

Deploy artificialmente longo (shim que atrasa `docker create` em 25 s ≈ 29 s de
deploy). SIGTERM 2 s após o início.

| `SHUTDOWN_TIMEOUT` | Resultado |
|---|---|
| 20 s (default antigo) | processo sai em ~20 s com `graceful shutdown: context deadline exceeded`; cliente recebe resposta vazia; **estado não gravado**; container fica em `Created`; alias não chega a ser tocado |
| 120 s | deploy conclui (~29 s), `state.json` grava o release, alias anexado, processo sai 0 |

Conclusão aplicada: `TimeoutStopSec=210s` na unit e
`CLOUDIF_HOMOLOGATION_SHUTDOWN_TIMEOUT=180s` no env file, com aviso de startup
quando o orçamento está invertido. Se a parada cair **no meio** da troca, a
recuperação é `CUTOVER.md` §6 L2 (`docker network connect --alias`).

### 5.6 Importação do `state.sqlite3` real

O Python do laboratório gravou um `state.sqlite3` real (2 releases, um
`rolled_back`, `current=1`, WAL checkpointado). `phe import-state` produziu:

```
imported 2 releases into /tmp/imported.json (current_release_id=1)
```

Conferência campo a campo contra o `/v1/status` do Python no mesmo instante:
`execution_id`, `image_id`, `container_name`, `created_at`, `activated_at`,
`removed_at`, `previous_release_id`, `health_sha256` e o objeto `result`
(compacto) — **todos OK**.

## 6. Registro de gaps

| ID | Gap | Sev | Estado |
|---|---|---|---|
| G1 | Docker real (hardening, alias, smoke, troca, rollback) | BLOQ | **FECHADO em lab**; revalidar no host (`BLOCKED-HOST.md` §3) |
| G2 | Diff lado a lado Python × Go | BLOQ | **FECHADO em lab** com o Python real; replay de requests reais é opcional (`BLOCKED-HOST.md` §3) |
| G3 | Soak 24 h | BLOQ | **ABERTO-HOST**; 20 min aprovados (§5.3), `scripts/soak.sh` para 24 h |
| G4 | `ShutdownTimeout` < orçamento de deploy | ALTO | **FECHADO** (unit + env + aviso + A/B §5.5); aplicar no host |
| G5 | Falha de `docker image inspect` → 400 `image_not_found` | ALTO | **FECHADO**: o Python captura qualquer exceção nas linhas 12–13 e devolve 400; o Go é idêntico |
| G6 | Tipos JSON errados | MÉDIO | **FECHADO como diferença documentada** (§4, §9 #6/#6a) e fixado por teste |
| G7 | Corpo vazio → 400 `invalid_request` | BAIXO | **FECHADO**: Python `read(0) or b'{}'` (§4) |
| G8 | `import-state` só contra base sintética | MÉDIO | **FECHADO** com `state.sqlite3` real (§5.6) |
| G9 | Summary sem quantis | BAIXO | aceito; dashboards usam `_sum`/`_count` |
| G10 | Cobertura `cli`/`state` | BAIXO | aceito; `cli` subiu para 47,3% |
| G11 | `go.mod` exige Go 1.26.3 | BAIXO | aceito; binário estático publicado |
| G12 | `/readyz` público chamando Docker | BAIXO | aceito; orçamento 3 s, monitorar |
| G13 | Harness ignorava overrides | BAIXO | **FECHADO** |
| G14 | Artefato precisa escutar em ~2 s | MÉDIO | aceito e documentado (`CONTRACT.md` §5, §5.2) |
| G15 | Releases criados no Go invisíveis ao Python após rollback | ALTO | aceito com mitigação (`CUTOVER.md` §6 L3): janela curta + `state.json` arquivado |
| G16 | Containers de releases antigos não são coletados | MÉDIO | aceito como comportamento do contrato (igual ao Python); higiene de host documentada |

## 7. Preservado / não alterado

- Porta **10.62.91.2:18217**, rede `cloudif-publications`, alias
  `cloudif-prod-homologation`, prefixo `cloudif-prod-h-`, slug
  `atalhos-cloudif-iff1860746`, smoke `:8080/__cloudif_health`.
- Rotas, códigos, envelopes, ordem de chaves, idempotência, limite de 10 no
  histórico.
- Cancelamento de cliente ignorado por deploy/rollback (`context.WithoutCancel`
  + teste que falha sem a correção).
- Nenhum outro agente/módulo, segredo, host ou container de produção.

## 8. Reprodução

```sh
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/production-homologation-executor
export GOCACHE=C:/Users/aluno/AppData/Local/hermes/cache/gocache
export GOTMPDIR=C:/Users/aluno/AppData/Local/hermes/cache/gotmp
export GOPATH=C:/Users/aluno/AppData/Local/hermes/cache/gopath
gofmt -l . && go vet ./... && go test ./... && go test -race ./internal/homologation ./internal/httpapi
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
  -o /tmp/phe-linux-amd64 ./cmd/production-homologation-executor

# equivalência real (qualquer host com Docker Linux + Go + python3)
scripts/lab-real-docker.sh --legacy /caminho/cloudif-production-homologation-executor.py
```

O harness cria rede/volume/containers próprios e os remove ao final; o relatório
sai em `.lab/out/diff-report.txt`.

Nota de ambiente: neste workstation (Docker Desktop, com vários agentes usando
o mesmo daemon em paralelo) o `docker exec` ficou intermitente e o harness
travou na preparação do container de laboratório. A sequência equivalente de
31 passos foi executada manualmente com os resultados da §4; o harness deve ser
rodado em um host de laboratório Linux, onde `docker exec` é estável. As
correções feitas no caminho (cópia do binário sobre si mesma, caminhos
`/c/...` do MSYS, argumentos do cenário e token do executor) estão no script.

## 9. Próximos passos (operador)

1. `scripts/preflight.sh` no host (read-only) — `BLOCKED-HOST.md` §1.
2. Shadow HTTP (porta 18218) e, se desejado, shadow Docker em rede separada —
   §2 e §3.
3. Soak 24 h com `scripts/soak.sh` — §4.
4. Instalar unit/env, `systemd-analyze verify`, provar SIGTERM durante deploy —
   §5.
5. Importar o banco real (cópia) e reconciliar — §6.
6. Aprovar janela e executar `CUTOVER.md` §5; drill de rollback e `CUTOVER.md` §6.

## 10. RC-3 — local host-gate hardening (no production access)

Files changed in this pass: `scripts/{soak,preflight,rollback-drill}.sh`,
`deploy/*.service`, `deploy/*.env.example`, `BLOCKED-HOST.md`, `CUTOVER.md`,
`STATUS.md`, `internal/homologation/failures_test.go`.

Validation actually run on the workstation: `gofmt -l .` (empty), `go vet
./...` (clean), `go test ./...` (8 `ok` packages), `go test -race
./internal/homologation ./internal/httpapi` (`ok`), static Linux build
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 7,291,042 bytes,
`sha256 9b92718e4973a14d4ed867c0f418f9535150a9fc68253e864b23e9603bea8b52`;
all three shell scripts pass `bash -n`; `soak.sh` was exercised against a
local health server for 2-3 s (requests, latency, RSS, floor and exit code
verified; not a 24 h simulation); `rollback-drill.sh` refused production
without `--allow-production` as designed.

Remaining host gates are unchanged: 24 h soak (`BLOCKED-HOST.md` §4), stage
unit/env + `systemd-analyze verify` (§5.1), apply at T+3 inside the window
(§5.2), stop proof on shadow (§5.3), real-state import over a consistent
`.backup` copy (§6), rollback drill (§8), written window (`CUTOVER.md` §7).
**Verdict: BLOCKED for cutover; local gates hardened.**
