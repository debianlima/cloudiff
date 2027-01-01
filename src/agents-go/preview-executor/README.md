# preview-executor (Go)

Substituto em Go do `cloudif-preview-executor.py` (64 linhas, ciclo
`cycle119-preview-artifact-runtime-20260728`) do host Forja. Mantém a porta
**18215**, a autenticação Bearer, as rotas, os códigos e os corpos JSON do
serviço Python. Não toca em produção nesta fase: é um binário separado, com
estado próprio, pronto para shadow e cutover documentado.

## O que faz

- `POST /v1/previews` — valida `preview_id`, `project_slug`, TTL, imagem de
  artefato (`sha256:…`) e `immutable_source_digest`; prova que a imagem é
  rootless; sobe **um** container read-only na rede `cloudif-publications`.
- `GET /v1/previews/{id}` — estado do registro e `container_running` via API
  Docker.
- `POST /v1/previews/{id}/remove` — remove o container e marca o registro como
  `removed`; idempotente quando o registro não existe.
- `GET /health` — health legado, byte a byte compatível.
- `GET /healthz`, `GET /readyz`, `GET /metrics` — superfícies novas exigidas
  pelo ADR/README de migração.
- Contrato GitOps `X-CloudIFF-Source-Commit`: aceita, valida, vincula e
  devolve o commit de origem do preview.

## Layout

```
go.mod
cmd/preview-executor/main.go   # serve | import-legacy
internal/preview/
  config.go     # env + flags + validação
  contract.go   # tipos de fio, regexes, validação, URLs
  errors.go     # vocabulário de erro (APIError)
  docker.go     # Docker Engine API atrás da interface Docker
  service.go    # casos de uso, idempotência, semáforo
  store.go      # Store (memória/JSON), import do SQLite legado
  http.go       # rotas, auth, headers, métricas de request
  metrics.go    # registro Prometheus sem dependências
  server.go     # montagem e shutdown gracioso
  *_test.go
README.md CONTRACT.md MIGRATION.md
```

Sem dependências externas: apenas biblioteca padrão. `CGO_ENABLED=0`.

## Build e verificação

```sh
CGO_ENABLED=0 go build -trimpath \
  -ldflags '-s -w -X cloudiff.local/agents/preview-executor/internal/preview.Version=0.1.0' \
  -o bin/preview-executor ./cmd/preview-executor

go test ./...
go test -race ./...
go vet ./...
```

Binário estático Linux amd64 medido nesta fase: **7,2 MB** (stripped).

## Execução

```sh
CLOUDIF_PREVIEW_EXECUTOR_TOKEN=… \
CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE=/var/lib/cloudif/preview-executor/previews.json \
./bin/preview-executor -addr 10.62.91.2:18215
```

Sem argumentos o comando é `serve` (compatível com o `ExecStart` atual).
`import-legacy` converte o export `sqlite3 -json` no estado JSON do Go:

```sh
preview-executor import-legacy -dry-run -from previews-export.json
preview-executor import-legacy -from previews-export.json \
  -state /var/lib/cloudif/preview-executor/previews.json
```

## Configuração

| Variável | Default | Uso |
|---|---|---|
| `CLOUDIF_PREVIEW_EXECUTOR_TOKEN` | — | Bearer legado (uma letra F); obrigatório para rotas protegidas |
| `CLOUDIFF_PREVIEW_EXECUTOR_TOKEN` | — | alias novo, usado se o legado estiver vazio |
| `CLOUDIFF_PREVIEW_EXECUTOR_ADDR` | `10.62.91.2:18215` | bind |
| `CLOUDIFF_PREVIEW_EXECUTOR_DOCKER_ENDPOINT` | `unix:///var/run/docker.sock` | API Docker |
| `CLOUDIFF_PREVIEW_EXECUTOR_NETWORK` | `cloudif-publications` | rede dos previews |
| `CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL` | `https://cloudiff.duckdns.org` | base da URL pública |
| `CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE` | vazio | estado JSON; vazio = memória |
| `CLOUDIFF_PREVIEW_EXECUTOR_PROJECTS` | 3 slugs legados | allowlist separada por vírgula |
| `CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT` | `8` | creates simultâneos; excedente = 503 + `Retry-After` |
| `CLOUDIFF_PREVIEW_EXECUTOR_MAX_BODY_BYTES` | `65536` | limite de corpo |
| `CLOUDIFF_PREVIEW_EXECUTOR_*_TIMEOUT` | `30s`/`5s`/`90s`/`10s` | shutdown, header, create, query |

Detalhes de fio, catálogo de erros e diferenças: [CONTRACT.md](CONTRACT.md).
Build, state, systemd, shadow, cutover e rollback: [MIGRATION.md](MIGRATION.md).
