# VALIDATION — artifact-executor (Go)

Data: **2026-12-14** · Módulo: `C:/Users/aluno/pgh-work/cloudiff-go/agents/artifact-executor`
Contrato: `CONTRACT.md` (congelado) · Porta: `18216` · ADR: `ADR-0001-GO-AGENTS.md`
Referências da forja: `forja-code.md`, `forja-rea.md` (§8 artefatos/build).

Escopo: validação e correção **apenas deste módulo**. Nenhum comando de
produção, sessão SSH, leitura de segredo, escrita em Docker/Komodo/Forgejo de
produção ou edição de outro módulo. Os containers e imagens citados são de
laboratório local (Windows + WSL2), criados a partir de registries públicos
apenas para provar o pipeline.

## 1. Ambiente

| Item | Valor |
|---|---|
| Build host | Windows 11, `go version go1.26.3 windows/amd64` |
| Cache usada | `GOCACHE=C:/Users/aluno/AppData/Local/hermes/cache/go-build-cloudiff`, `GOTMPDIR=…/go-tmp-cloudiff` |
| Linux de execução | WSL2 `Ubuntu-24.04`, kernel `6.18.33.2-airgap-solana-module-wsl2+`, x86_64, 28 vCPU, 19 GiB |
| Docker (lab) | server `29.1.3` (dockerd Linux nativo do WSL), `overlayfs` |
| Dependências Go | **nenhuma** (`go list -m all` retorna só `github.com/cloudiff/artifact-executor`); somente stdlib |
| Scanners usados | `anchore/syft@sha256:e97e20b6…fc4b2a` · `aquasec/trivy@sha256:6c905f47…f54a36` (pull público de laboratório; **não** são os digests de produção) |
| Base de contrato | `cgr.dev/chainguard/nginx@sha256:e4ff9570…d72b7` (baixada e usada de verdade) |
| DB Trivy | cache local `/tmp/cloudiff-trivy-cache` (DB de 2026-12; `--download-db-only`) |

## 2. Gates obrigatórios

Executados na raiz do módulo, nesta ordem.

| # | Gate | Comando | Resultado |
|---:|---|---|---|
| 1 | Formatação | `gofmt -l .` | **PASS** (vazio) |
| 2 | Análise estática | `go vet ./...` | **PASS** (sem saída) |
| 3 | Testes de unidade/contrato | `go test -count=1 ./...` | **PASS** — 4 pacotes |
| 4 | Race detector | `go test -race -count=1 ./...` | **PASS** |
| 5 | Build nativo | `go build ./...` | **PASS** |
| 6 | Build estático Linux | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath …` | **PASS** |

Saída do gate 3:

```text
?   	github.com/cloudiff/artifact-executor/cmd/artifact-executor	[no test files]
ok  	github.com/cloudiff/artifact-executor/cmd/state-migrate	3.662s
ok  	github.com/cloudiff/artifact-executor/internal/artifact	5.193s
ok  	github.com/cloudiff/artifact-executor/internal/config	3.267s
ok  	github.com/cloudiff/artifact-executor/internal/legacy	3.248s
```

Saída do gate 4: todos os pacotes `ok`, sem `DATA RACE`.

### Artefatos Linux (sha256 registrado)

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=0.1.0-rc1" \
  -o bin/artifact-executor-linux-amd64 ./cmd/artifact-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
  -o bin/state-migrate-linux-amd64 ./cmd/state-migrate
```

```text
bin/artifact-executor-linux-amd64  ELF 64-bit LSB executable, x86-64, statically linked, stripped
  size   7,741,602 bytes
  sha256 35a4008c31954095fd86fbf8a352a5cb6b554004940eb401dbf13c4d19f0d770
bin/state-migrate-linux-amd64     ELF 64-bit LSB executable, x86-64, statically linked, stripped
  size   4,350,114 bytes
  sha256 eaa03f88a0806e43d25ca84dc26685388c0420c2397396fb9d15abf62b17e6d7
```

## 3. Inventário de testes

**66 funções `Test*`**, 0 benchmarks, 0 fuzz targets; todas PASS no Windows e no
binário Linux (integração).

| Pacote | Testes | Cobre |
|---|---:|---|
| `internal/artifact` | 42 | saúde/rotas/auth, `static-v1`, `classic-static-v2`, multiservice/toolchain, archive, store, segurança, goldens do Python |
| `cmd/state-migrate` | 7 | import, idempotência sem `-force`, drift, dry-run, snapshot inválido, export vazio, round-trip SQL/JSON |
| `internal/legacy` | 7 | validação estrita, compactação de `result_json`, SQL com escape, export/import idênticos, sumário |
| `internal/config` | 4 | defaults legados, env file, erros de configuração |

Novos testes desta rodada:

- `TestFileStoreImportRecordAndList`, `TestFileStoreImportRejectsInvalidRecords`,
  `TestFileStoreRecordsRejectCorruptEvidence`;
- `internal/legacy`: 7 testes (round-trip, SQL, JSON, validação, sumário);
- `cmd/state-migrate`: 7 testes de CLI;
- `TestDockerIntegrationClassicPipeline`, `TestDockerIntegrationToolchainAndMultiservice` (reais, opt-in).

## 4. Integração real com Docker (2 testes, PASS)

Comando (binário de teste Linux para rodar no WSL, sem depender de Go no host Linux):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/artifact-integration.test ./internal/artifact
# no WSL, dentro de internal/artifact:
CLOUDIF_ARTIFACT_DOCKER_INTEGRATION=1 \
SYFT_IMAGE=anchore/syft@sha256:e97e20b6…fc4b2a \
TRIVY_IMAGE=aquasec/trivy@sha256:6c905f47…f54a36 \
CLOUDIF_DOCKER_TRIVY_CACHE=/tmp/cloudiff-trivy-cache \
../../bin/artifact-integration.test -test.run TestDockerIntegration -test.v
```

Saída (log completo em [`evidence/integration-docker.log`](evidence/integration-docker.log)):

```text
=== RUN   TestDockerIntegrationClassicPipeline
    docker server 29.1.3, syft=anchore/syft@sha256:e97e20b6…fc4b2a, trivy=aquasec/trivy@sha256:6c905f47…f54a36
    built cloudif-static/validacao-botao-cloudif-iff1860746:build-2816dd43-6cf
    scanner counts: map[CRITICAL:36 HIGH:34 MEDIUM:28] blocked=true status=blocked
--- PASS: TestDockerIntegrationClassicPipeline (39.37s)
=== RUN   TestDockerIntegrationToolchainAndMultiservice
--- PASS: TestDockerIntegrationToolchainAndMultiservice (60.44s)
PASS
```

O primeiro teste executa o pipeline clássico de verdade e verifica:

- `docker build --pull=false --network=none` com o Dockerfile do contrato;
- `docker image inspect <tag> --format {{.Id}}` igual a `artifact_image_id`;
- prova de runtime (`docker run -d` com `--read-only`, `--user 65532:65532`,
  `--cap-drop ALL`, `--pids-limit`, `--memory`, tmpfs) e `State.Running`;
- Syft e Trivy reais; `sbom_sha256`/`scanner_sha256` conferidos contra os
  arquivos gravados em `<artifact_root>/<slug>/<build_id>/`;
- conteúdo publicado lido da imagem (`docker cp` de
  `/usr/share/nginx/html/index.html`) — prova que o site foi copiado;
- consistência `scanner_blocked` × `ok` × `production_ready` × status
  persistido; replay idempotente apenas em `succeeded` (contrato §9);
- log persistido contém os comandos reais (`$ docker build`, `docker run`).

O segundo teste serve um `.tar.gz` por um stub HTTP de `/project/archive`
(`scripts/smoke-forja.py` não é usado aqui; o stub é `httptest` interno), aponta
o catálogo para uma base de laboratório `FROM scratch` **pinned por image ID**
(as demais regras do catálogo v2 são as reais) e verifica:

- `/v1/toolchain/build` real: build + Syft + Trivy + proveniência Ed25519
  assinada e verificada; `toolchain-result.json` 0600 persistido;
- `/v1/multiservice/build` real: 2 serviços, 2 aplicações, `USER 65532:65532`,
  `containerPort 8080`, `healthcheck /__cloudif_health`, conteúdo publicado
  correto por `docker cp`;
- **reuso**: a segunda execução encontra as tags imutáveis e retorna
  `built:false, reused:true` para as toolchains;
- replay do job retorna `idempotent:true` sem novo build.

> A base de laboratório é usada **somente** no teste de toolchain porque o
> digest de produção está bloqueado pelo DB atual (achado F1). O pipeline
> clássico é exercitado com o digest real do contrato.

## 5. Smoke Linux do binário real

[`scripts/smoke-linux.sh`](scripts/smoke-linux.sh) sobe o binário
`artifact-executor-linux-amd64` em `127.0.0.1:19216` com tokens gerados
localmente, site local, chaves Ed25519 efêmeras e um stub de `/project/archive`
([`scripts/smoke-forja.py`](scripts/smoke-forja.py)). Saída completa em
[`evidence/linux-smoke.log`](evidence/linux-smoke.log):

```text
POST /v1/artifacts (classic static-v1, real docker build)
  status=blocked image=cloudif-static/validacao-botao-cloudif-iff1860746:build-99aed5d8-04e counts={'CRITICAL': 36, 'HIGH': 34, 'MEDIUM': 28}
POST /v1/artifacts replay
POST /v1/build classic-static-v2 (classic token scope + archive)
  archive build status=blocked
GET /metrics
SIGTERM graceful shutdown
PASS: health, auth, real docker build (static-v1 + classic-static-v2), archive, metrics, SIGTERM
```

Probes verificados (asserções no script, não só status HTTP):

| Probe | Esperado | Observado |
|---|---|---|
| `GET /health` | corpo exato do contrato (`ok`, `service`, `base_image`, `secrets_exposed:false`) | igual |
| `GET /healthz` / `GET /readyz` | 200; `readyz` com `state_writable` e `token_configured` | igual |
| `GET /v1/artifacts/<uuid>` sem token | 401 `{"ok":false,"error":"unauthorized"}` | igual |
| `GET /v1/artifacts/not-a-uuid` com token | 404 `not_found` | igual |
| `POST /v1/artifacts` corpo `{` | 400 `invalid_json` | igual |
| `POST /v1/artifacts` `static-v1` | 200 com `build_id`, `artifact_image_id`, `sbom_sha256`, `scanner_sha256`, `runtime_proof` | igual (status `blocked`, ver F1) |
| `GET /v1/artifacts/<uuid>` | 200 com o resultado persistido | igual |
| replay do mesmo `build_id` | `idempotent:false` em `blocked` (reprocessável) | igual |
| `POST /v1/build` `classic-static-v2` com token padrão | 403 `classic_token_required` | igual |
| `POST /v1/build` `classic-static-v2` com token clássico | 200, `source_mode:"forja-archive"`, `ref`/`archive_sha256` | igual |
| `GET /metrics` | `cloudiff_artifact_executor_builds_total` e `…_requests_total` | presentes |
| `SIGTERM` | saída 0 e log `artifact-executor stopped` | igual |

Evidência de arquivo: resultados em `state/results/<build_id>.json` com modo
**0600** (`stat` no log), `trivy.json`/`sbom.cdx.json` no diretório do build, e
log do servidor com `artifact-executor listening … version=0.1.0-rc1`.

O gate de cutover (`scripts/cutover-gate.sh`) também foi exercitado em
laboratório com overrides de paths e `REQUIRE_FORJA=0`:
`PASS=27 WARN=2 FAIL=0` (log em
[`evidence/cutover-gate-lab.log`](evidence/cutover-gate-lab.log)). Os checks que
dependem do host real (Forja, unidade Python, porta 18216) só rodam lá; ver
`CUTOVER.md` §2/§6.

## 6. Import/export legado (SQLite → Go → SQLite)

Fixture reproduzível: [`scripts/legacy-sqlite-fixture.py`](scripts/legacy-sqlite-fixture.py)
cria o schema exato do Python (`artifacts(build_id, project_slug, status,
created_at, updated_at, result_json, log_text)`) com três linhas: `succeeded`
com `result_json`, `blocked` com `result_json NULL`, `running` com
`result_json NULL`. O JSON de entrada tem o shape de `sqlite3 -json`.

[`scripts/legacy-migration-smoke.sh`](scripts/legacy-migration-smoke.sh)
executa e verifica (log em [`evidence/legacy-migration.log`](evidence/legacy-migration.log)):

```text
rows=3 records=3 statuses=blocked=1,running=1,succeeded=1 with_result=1 oldest=1765000000 newest=1765000400
imported=3 kept=0 verified=3 mismatches=0
  600 …/state/results/01234567-89ab-cdef-0123-456789abcdef.json
  600 …/state/results/11111111-2222-3333-4444-555555555555.json
  600 …/state/results/fedcba98-7654-3210-fedc-ba9876543210.json
round-trip identical: 3 rows
export-json re-import identical
PASS: legacy import, SQL rollback round-trip and JSON re-import
```

O round-trip aplica o SQL de `state-migrate -export-sql` a uma **cópia** do
banco legado e compara as três linhas campo a campo: idênticas (inclusive
`result_json` NULL, log e timestamps). O servidor Go servindo o estado
importado foi verificado por HTTP (`scripts/legacy-http-smoke.sh`):
`succeeded` devolve o artefato persistido, `blocked` e `running` devolvem
`artifact:null`, e o processo encerra com `SIGTERM` código 0.

## 7. Achados

- **F1 — base congelada bloqueada pelo DB atual.** `cgr.dev/chainguard/nginx@sha256:e4ff95…d72b7`
  (ago/2026) tem **36 CRITICAL / 34 HIGH** no DB de dez/2026
  (`nginx-mainline`, `libssl3`, `libcrypto3`, `ca-certificates-bundle`). O
  Python bloquearia igual. Decisão de cutover necessária (re-pinar a base ou
  pinar o DB/catálogo na data de scan). Ver `CUTOVER.md` §6/H5.
- **F2 — replay de `blocked`.** Contrato §9 confirmado: `blocked`/`failed` não
  são idempotentes; `succeeded` é. Coberto nos testes reais.
- **F3 — `runtime_proof.user`.** A prova força `--user 65532:65532`; a config da
  imagem herda `User=65532` da base. Sem divergência de contrato.
- **F4 — reuso de toolchain.** O caminho `docker image inspect` + labels
  `org.cloudiff.*` foi exercitado de verdade e reusou as imagens no segundo job.
- **F5 — `running` importado.** Preservado como `running` (`artifact:null`),
  igual ao Python; `GET` responde 200 com esse estado. Não há reconciliação
  automática (nem no original).

## 8. Limites (não exercitados aqui)

- digests de Syft/Trivy de produção e o cache offline de produção;
- `/project/archive` real do Forja (token interno, Forgejo real);
- chave Ed25519 real de `/etc/cloudif`;
- systemd, soak em `:19216` no host e rollback de produção;
- export real do `artifacts.sqlite3` de produção.

Todos viraram itens **BLOCKED-HOST** com comando exato em
[`CUTOVER.md`](CUTOVER.md) §6.

## 9. Reprodução

```bash
# gates
gofmt -l . && go vet ./... && go test -count=1 ./... && go test -race -count=1 ./...

# integração real (host Linux com Docker e scanners pinados)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/artifact-integration.test ./internal/artifact
CLOUDIF_ARTIFACT_DOCKER_INTEGRATION=1 SYFT_IMAGE=… TRIVY_IMAGE=… \
  CLOUDIF_DOCKER_TRIVY_CACHE=… ./bin/artifact-integration.test -test.run TestDockerIntegration -test.v

# smoke do binário real
SYFT_IMAGE=… TRIVY_IMAGE=… CLOUDIF_DOCKER_TRIVY_CACHE=… scripts/smoke-linux.sh

# import/export legado
scripts/legacy-migration-smoke.sh
```


## 10. Rodada 2 — hardening e revalidacao (2026-12-14)

- Novos hashes dos binarios Linux (reconstruidos apos as mudancas):
  - `artifact-executor-linux-amd64`: 7.749.794 B, sha256
    `35a4008c31954095fd86fbf8a352a5cb6b554004940eb401dbf13c4d19f0d770`
  - `state-migrate-linux-amd64`: 4.350.114 B, sha256
    `eaa03f88a0806e43d25ca84dc26685388c0420c2397396fb9d15abf62b17e6d7`
- Gates executados: `gofmt -l .` vazio, `go vet ./...` limpo,
  `go test -count=1 ./...` PASS (66 testes), `go test -race -count=1 ./...`
  PASS, `go build ./...` PASS.
- Gate de cutover reexecutado em laboratorio com o binario novo:
  `PASS=35 WARN=1 FAIL=0` (`evidence/cutover-gate-lab.log`; o WARN e o skip
  explicito de Forja, e o DB Trivy do lab e fixture sintetico de idade 0d).
  Caso negativo sem `EXPECTED_SHA256` retorna `FAIL=1`/NO-GO.
- Soak check read-only (`scripts/soak-check.sh`) contra o binario real em
  `127.0.0.1:19216`: health/readyz/auth/metrics/SIGTERM PASS
  (`evidence/soak-check.log`).
- Legacy: `legacy-migration-smoke.sh` (round-trip SQL/JSON) e o novo
  `legacy-http-smoke.sh` autocontido PASS no WSL Ubuntu 24.04
  (`evidence/legacy-migration-and-http.log`, `evidence/legacy-http-smoke.log`).
- Nao executado nesta rodada: integracao Docker real (o cache Trivy de `/tmp`
  foi limpo no reboot do WSL), systemd no host, soak 24 h e itens H1–H7.
  O cache Trivy pode ser repopulado antes da janela com o comando de
  `CUTOVER.md` §6/H1–H5.
