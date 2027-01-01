# artifact-executor (Go)

Reescrita em Go do `cloudif-artifact-executor.py` (75 linhas + helpers
`cloudif_multiservice_artifact.py` / `cloudif_toolchain_policy.py`) da forja.
Recebe a solicitação de build, valida o plano, executa o pipeline estático
(`docker build` → prova de runtime → Syft → Trivy), assina a proveniência e
publica o resultado. **Nada aqui toca produção**: não há SSH, não há segredos no
código e não há escrita em `/etc/cloudif` ou em containers de produção.

- Porta/endereço herdados: `10.62.91.2:18216` (configuráveis, defaults iguais).
- Contrato congelado: [`CONTRACT.md`](CONTRACT.md).
- Migração, import do estado legado e rollback: [`MIGRATION.md`](MIGRATION.md).
- Gate de cutover, soak e BLOCKED-HOST: [`CUTOVER.md`](CUTOVER.md).
- Evidência real (Docker, Linux, import/export): [`VALIDATION.md`](VALIDATION.md).
- Situação e pendências: [`STATUS.md`](STATUS.md).
- ADR que autoriza Go: `../../ADR-0001-GO-AGENTS.md`.

## Layout

```
agents/artifact-executor/
  go.mod
  cmd/artifact-executor/main.go      # bootstrap, timeouts, shutdown gracioso
  cmd/state-migrate/main.go          # import SQLite→JSON e export SQL/JSON
  internal/artifact/                 # núcleo (HTTP, validação, pipeline, store)
  internal/legacy/                   # snapshot legado (sqlite3 -json) ↔ evidência
  internal/config/                   # configuração por ambiente (sem segredos)
  internal/artifact/testdata/        # fixtures + golden do Python original
  deploy/                            # unit systemd endurecida + env de exemplo
  scripts/                           # smoke Linux, stub Forja, fixture SQLite, gate
  evidence/                          # logs das execuções reais de validação
  bin/                               # artefatos de build (não versionados)
```

## Build, teste e verificação

```bash
go test ./...
go vet ./...
gofmt -l .

# binário estático para a forja (linux/amd64)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=$(git rev-parse --short HEAD)" \
  -o bin/artifact-executor ./cmd/artifact-executor

# comando operacional de migração do estado legado
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w" -o bin/state-migrate ./cmd/state-migrate
```

Não há dependências externas: apenas a biblioteca padrão (Ed25519 em
`crypto/ed25519`, tar/gzip/bzip2 em `archive/*`, métricas em texto Prometheus).

### Integração real com Docker (opt-in)

Os testes de integração constroem, provam, escaneiam e assinam de verdade; só
rodam com opt-in explícito e scanners fixados por digest:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/artifact-integration.test ./internal/artifact
# em um host Linux com Docker:
CLOUDIF_ARTIFACT_DOCKER_INTEGRATION=1 SYFT_IMAGE=… TRIVY_IMAGE=… \
  CLOUDIF_DOCKER_TRIVY_CACHE=/caminho/com/trivy-db \
  ./bin/artifact-integration.test -test.run TestDockerIntegration -test.v
```

O cache do Trivy precisa existir porque o pipeline sempre usa
`--skip-db-update` (offline). Evidência da última execução em
[`VALIDATION.md`](VALIDATION.md) §4 e `evidence/integration-docker.log`.

## Rotas

| Método | Rota | Autenticação | Papel |
|---|---|---|---|
| GET | `/health` | não | health legado (contrato idêntico) |
| GET | `/v1/artifacts/{build_id}` | Bearer | estado + artefato persistido |
| POST | `/v1/artifacts` | Bearer | build estático `static-v1` |
| POST | `/v1/build` | Bearer | `static-v1` (legado) ou `classic-static-v2` (token clássico) |
| POST | `/v1/multiservice/build` | Bearer | `multiservice-v1` (estático) |
| POST | `/v1/toolchain/validate` | Bearer | validação sem efeitos |
| POST | `/v1/toolchain/build` | Bearer | toolchains estáticas + assinatura |
| GET | `/healthz`, `/readyz`, `/metrics` | não | aditivos (liveness/readiness/Prometheus) |

`build_id` é o UUID de 36 caracteres do contrato (`[0-9a-f-]{36}`); a
idempotência é por `build_id` (resultado `succeeded` ⇒ `idempotent: true`).

## Configuração

Tudo por ambiente; nenhum valor secreto mora no repositório.

| Variável | Default | Observação |
|---|---|---|
| `CLOUDIF_ARTIFACT_EXECUTOR_BIND` | `10.62.91.2` | endereço de escuta |
| `CLOUDIF_ARTIFACT_EXECUTOR_PORT` | `18216` | porta herdada |
| `CLOUDIF_ARTIFACT_EXECUTOR_TOKEN` | — | Bearer padrão; vazio ⇒ 401 em tudo autenticado |
| `CLOUDIFF_ARTIFACT_CLASSIC_TOKEN` | — | Bearer só de `classic-static-v2` |
| `SYFT_IMAGE` / `TRIVY_IMAGE` | — | obrigatórios, fixados por digest |
| `CLOUDIF_SCANNER_ENV` | `/srv/cloudif/scanners/images.env` | imagens usadas pelo pipeline multiservice |
| `CLOUDIF_TRIVY_CACHE` | `/srv/cloudif/scanners/trivy-cache` | cache offline do Trivy |
| `CLOUDIF_ARTIFACT_ROOT` | `/srv/cloudif/artifacts` | contexto/resultados do build clássico |
| `CLOUDIF_MULTISERVICE_ARTIFACT_ROOT` | `/srv/cloudif/artifacts/multiservice` | jobs multiservice |
| `CLOUDIF_ARTIFACT_EXECUTOR_STATE` | `/var/lib/cloudif/artifact-executor` | evidência JSON (substitui o SQLite) |
| `CLOUDIF_TOOLCHAIN_CATALOG` | `/etc/cloudif/toolchain-catalog-v2.json` | aceita versão 1 ou 2 |
| `CLOUDIF_ARTIFACT_SIGNING_KEY` / `_PUBLIC_KEY` | `/etc/cloudif/artifact-signing.{key,pub}` | Ed25519 (PKCS#8/PKIX) |
| `CLOUDIF_FORJA_LOCAL_URL` | `http://127.0.0.1:18095` | origem do `/project/archive` |
| `FORJA_AGENT_TOKEN` | — | Bearer interno do forja |
| `CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON` | 3 slugs legados | mapa slug→diretório do site |
| `CLOUDIF_ARTIFACT_EXECUTOR_TAG_PREFIX` | `cloudif-static` | prefixo da tag da imagem |
| `CLOUDIF_ARTIFACT_EXECUTOR_MAX_BODY_BYTES` | `1048576` | limite de corpo (413 acima) |
| `CLOUDIF_ARTIFACT_EXECUTOR_MAX_CONCURRENT_BUILDS` | `0` | 0 = sem limite; >0 ⇒ 429 `artifact_busy` |
| `CLOUDIF_ARTIFACT_EXECUTOR_FETCH_ATTEMPTS` | `2` | tentativas do archive (só rede/5xx) |
| `CLOUDIF_ARTIFACT_EXECUTOR_REQUEST_TIMEOUT_SECONDS` | `1800` | deadline por requisição |
| `CLOUDIF_ARTIFACT_EXECUTOR_SHUTDOWN_TIMEOUT_SECONDS` | `30` | shutdown gracioso |

## Estado

Não há SQLite novo (ADR + contrato `sqlite_allowed=false`). Cada build grava uma
evidência imutável `state/results/<build_id>.json` com `status`, `result_json` e
o log sanitizado (20 000 caracteres, `token|password|secret|authorization|api_key`
redigidos). O arquivo é escrito de forma atômica (tmp + rename, modo 0600) e é
**evidência de teste**, não autoridade de produção — a autoridade continua em
PostgreSQL/`BuildBroker` no cutover. Ver diferença D-1 em `CONTRACT.md`.

O estado legado do Python (`artifacts.sqlite3`) pode ser importado sem SQLite no
Go e exportado de volta para rollback:

```bash
sqlite3 -json /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
  'select * from artifacts' > /root/cloudiff-cutover/artifacts.json
bin/state-migrate -rows /root/cloudiff-cutover/artifacts.json \
  -state /var/lib/cloudif/artifact-executor -dry-run
bin/state-migrate -rows /root/cloudiff-cutover/artifacts.json \
  -state /var/lib/cloudif/artifact-executor

bin/state-migrate -state /var/lib/cloudif/artifact-executor -export-sql  # rollback
bin/state-migrate -state /var/lib/cloudif/artifact-executor -export-json # auditoria
```

Import valida `build_id`, `status` (`running|succeeded|blocked|failed`),
timestamps e `result_json`, e verifica cada registro depois de gravar
(`mismatches=0`). `-force` sobrescreve evidência existente — use só após backup.

## Segurança

- builds com `--network=none`, `--read-only`, `--cap-drop ALL`,
  `no-new-privileges`, limites de memória/pids e tmpfs `noexec,nosuid`;
- scanners só por digest; Trivy com cache offline (`--skip-db-update`);
- comparação de token em tempo constante;
- nenhuma variável secreta é devolvida nas respostas (`secrets_exposed: false`);
- logs sanitizados antes de qualquer persistência.

## Smoke

### Rápido, sem Docker real (probes HTTP)

```bash
SYFT_IMAGE="cgr.dev/chainguard/syft@sha256:$(printf '1%.0s' {1..64})" \
TRIVY_IMAGE="cgr.dev/chainguard/trivy@sha256:$(printf '2%.0s' {1..64})" \
CLOUDIF_ARTIFACT_EXECUTOR_TOKEN=dev-token \
CLOUDIF_ARTIFACT_EXECUTOR_BIND=127.0.0.1 \
CLOUDIF_ARTIFACT_EXECUTOR_STATE=/tmp/ae/state \
CLOUDIF_ARTIFACT_ROOT=/tmp/ae/artifacts \
./bin/artifact-executor

curl -s localhost:18216/health
curl -s localhost:18216/readyz
curl -s -H "Authorization: Bearer dev-token" \
  localhost:18216/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef
```

### Completo, Linux + Docker real

`scripts/smoke-linux.sh` sobe o binário, gera tokens/chaves locais, serve um
`/project/archive` por stub e executa build `static-v1`, build
`classic-static-v2` por archive, auth, métricas e `SIGTERM`:

```bash
SYFT_IMAGE=<repo>@sha256:<digest> \
TRIVY_IMAGE=<repo>@sha256:<digest> \
CLOUDIF_DOCKER_TRIVY_CACHE=/caminho/com/trivy-db \
scripts/smoke-linux.sh
```

O cache Trivy pode ser populado (uma vez, com rede) por
`docker run --rm -v <cache>:/root/.cache/trivy <trivy> image --download-db-only`.
Última evidência: `evidence/linux-smoke.log` (`PASS`).

### Gate de cutover

`scripts/cutover-gate.sh` é read-only e imprime apenas nomes de variáveis:

```bash
sudo EXPECTED_SHA256=<sha256 do binário> scripts/cutover-gate.sh
```

Detalhes de gate/soak/rollback: [`CUTOVER.md`](CUTOVER.md).
