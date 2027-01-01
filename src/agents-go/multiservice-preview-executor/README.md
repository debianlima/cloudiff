# multiservice-preview-executor (Go)

Reescrita em Go do `cloudif-multiservice-preview-executor` (Python) da forja, na
porta **18227**, com contrato de fio preservado. Fase de migração: **sem tocar em
produção**.

- Referência de contrato: `E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/multiservice-preview-executor-current/cloudif-multiservice-preview-executor.py`
  (362 linhas). **Não é o release `u47-w1-durable-network-20260904` do host**
  (659 linhas): o que o release do host tem e essa cópia não tem está fora do
  contrato implementado — ver [BLOCKED-HOST.md](BLOCKED-HOST.md).
- Autorização da exceção C++: `../ADR-0001-GO-AGENTS.md`.
- Contrato congelado: [CONTRACT.md](CONTRACT.md).
- Cutover gateado e rollback: [CUTOVER.md](CUTOVER.md).
- Plano de migração: [MIGRATION.md](MIGRATION.md).
- Equivalência Go × Python: [shadow/README.md](shadow/README.md).
- Pendências: [STATUS.md](STATUS.md) · bloqueios de host: [BLOCKED-HOST.md](BLOCKED-HOST.md).

## O que faz

Sobe **1 a 16 serviços** por preview, cada um em container read-only, em rede
Docker `--internal` dedicada, sem publicar portas (somente loopback efêmero), com:

- validação de `plan_digest`, `archive_sha256` e `config_revision` aprovados;
- prova de que cada imagem é imutável (`sha256:...`) e não roda como root;
- bind das labels `org.cloudiff.*` ao projeto, serviço, revisão e archive;
- health probe HTTP de até 75 s (qualquer status < 500 é saudável);
- TTL (300–7200 s) com limpeza automática e reconciliação contra o Docker;
- proxy reverso `/v1/proxy/<preview>/...` com filtro de cookies e `Authorization`;
- idempotência por `preview_id` + `plan_digest`.

## Requisitos

- Go 1.26.3
- Docker Engine acessível por `unix:///var/run/docker.sock` ou `DOCKER_HOST`
- Linux para execução real (o cliente Docker usa socket Unix; há suporte a
  `tcp://`/`http://`)

## Build e testes

```bash
go test ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' \
  -o multiservice-preview-executor ./cmd/multiservice-preview-executor
```

Verificado nesta migração: `go test ./...` (97 testes), `go vet ./...`, `-race`,
`-shuffle=on`, cobertura 83,8 %; binário Linux estático de 7,20 MB (amd64) e
6,68 MB (arm64); nenhuma dependência externa (`go.mod` sem requires). O shadow
diferencial contra o Python (`cd shadow && python shadow.py`) roda 67 casos com
Docker falso em processo.

## Execução local (sem produção)

```bash
export CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST=127.0.0.1
export CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT=18227
export CLOUDIF_PREVIEW_EXECUTOR_TOKEN='<token-aleatorio>'
export CLOUDIF_PREVIEW_EXECUTOR_STATE=/tmp/cloudiff-previews.json
./multiservice-preview-executor
```

O token nunca é gravado em disco nem em log; sem token, os endpoints protegidos
falham fechados com 401.

## Configuração

| Variável | Default | Uso |
|---|---|---|
| `CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST` | `10.62.91.2` | bind |
| `CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT` | `18227` | porta |
| `CLOUDIF_PREVIEW_EXECUTOR_TOKEN` | vazio | Bearer interno (obrigatório fora de health/metrics) |
| `CLOUDIF_PREVIEW_EXECUTOR_STATE` | `/var/lib/cloudif/multiservice-preview-executor/previews.json` | estado local (JSON, 0600) |
| `CLOUDIF_PREVIEW_EXECUTOR_DB` | — | legado; se só ele existir, deriva `previews.json` no mesmo diretório (SQLite **não** é criado) |
| `DOCKER_HOST` | socket Unix | endpoint do Docker |
| `CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES` | `4` | semáforo de criações; `0` desliga |
| `CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS` | `75` | deadline do health probe |
| `CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS` | `10` | varredura de TTL |
| `CLOUDIF_PREVIEW_STATE_RETENTION_HOURS` | `168` | poda de linhas terminais |

## Endpoints

Contrato legado (inalterado):

| Método | Rota | Semântica |
|---|---|---|
| GET | `/health` | liveness + contagem de previews (sem auth) |
| POST | `/v1/previews` | cria preview (201; replay idempotente também 201) |
| GET | `/v1/previews/{pv_id}` | status + reconciliação de containers |
| DELETE | `/v1/previews/{pv_id}` | remove containers/rede e registra status |
| * | `/v1/proxy/{pv_id}[/...]` | proxy para o serviço da rota mais específica |

Aditivos exigidos pelo ADR (não usados pelos brokers atuais):

| Método | Rota | Semântica |
|---|---|---|
| GET | `/healthz` | processo vivo, sem dependência |
| GET | `/readyz` | Docker + estado; 503 quando indisponível |
| GET | `/metrics` | Prometheus (`cloudiff_executor_*`, `cloudiff_build_info`) |

## Estrutura

```
cmd/multiservice-preview-executor/   entrypoint, sinais, shutdown gracioso
internal/config/                     env parsing (nomes legados preservados)
internal/contract/                   IDs, limites e envelope de erro
internal/preview/                    normalização, criação, TTL, rotas e proxy
internal/engine/                     interface de efeitos (Docker/Komodo)
internal/dockerapi/                  cliente mínimo da Docker Engine API
internal/state/                      Store + Memory + File (JSON atômico, sem SQLite)
internal/httpapi/                    contrato HTTP, auth, métricas, health
internal/metrics/                    registro Prometheus sem dependências
```

## Decisões de projeto

- **Sem SQLite novo.** O estado do executor (`previews.db`, 17 linhas no host) é
  espelhado em um documento JSON atômico (`0600`). Docker continua sendo a fonte
  de verdade; o arquivo guarda apenas metadados/auditoria e é podado por retenção.
- **Sem `subprocess`.** As operações Docker usam a Engine API por HTTP com
  `context` e timeout por operação (inspect 10–30 s, run 90 s, proxy 30 s).
- **Docker atrás de interface.** `internal/engine.Engine` permite testes sem
  daemon e futura implementação via Komodo.
- **Segurança por construção.** Rede `--internal`, bind `127.0.0.1::porta`,
  `--read-only`, `--cap-drop ALL`, `no-new-privileges`, `pids-limit 256`,
  `512m`/`1.0 CPU`, tmpfs de 64 MB, imagem não-root e labels imutáveis.
- **Falha fechada.** Token vazio → 401; imagem divergente → 409 antes de criar
  qualquer recurso; falha no meio → containers e rede removidos.

## Testes

85 testes cobrindo: gramática e limites do payload, labels/`archive`, rotas e
`stripPrefix`, idempotência e conflito, falha de health com cleanup, falha de
container, reconciliação de container parado/removido, retry após crash com
container órfão, TTL/expiração, proxy (filtro de headers, query, 410, resposta
> 2 MiB), contrato HTTP (401/404/409/413/422/500/503), headers legados, semáforo,
métricas, persistência JSON, sonda HTTP real (200/404/503/porta fechada/contexto cancelado), caminho de erro interno 500, repasse de 3xx, falha transitória do Docker no status e expiração no store de arquivo.

## Limitações conhecidas

- `POST /v1/workspace-bridges` foi portado do release do host (`u47`, 659
  linhas) com testes de rota, validação e idempotência; contrato em
  `CONTRACT.md` §2.1.
- MongoDB opcional, env-file por serviço e segredos efêmeros do release de 659
  linhas não estão na cópia local; ver STATUS.md.
- `DOCKER_HOST` HTTPS com mTLS e `npipe://` não são suportados nesta fase.
