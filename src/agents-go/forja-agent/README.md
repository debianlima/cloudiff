# forja-agent (Go)

Implementação em Go do `cloudif-forja-agent` (Python, 3.634 linhas) do host
**forja** (`10.62.91.2:18095`). Preserva o contrato HTTP do original: mesmos
caminhos, códigos de status, chaves JSON, cabeçalhos, autenticação e documentos
de estado. **Não está implantado em produção** — ver `MIGRATION.md` e
`STATUS.md`.

Base de comparação: `E:/pgh-work/reports/cloudiff-agents-20261213/forja-code.md`
e `forja-rea.md`; código de referência em
`E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/forja-agent-current/cloudif-forja-agent.py`.
ADR que autoriza Go: `C:/Users/aluno/pgh-work/cloudiff-go/ADR-0001-GO-AGENTS.md`.

## O que o agente faz

- **Git/Forgejo por projeto**: garante organização e repositório
  (`cloudif-<slug>`), repara o prefixo duplicado de releases antigas, cria o
  webhook do Forgejo com segredo HMAC e o webhook/token do Komodo.
- **Release**: valida `vMAJOR.MINOR.PATCH[-sufixo]`, confirma o commit na API do
  Forgejo, extrai `supabase/migrations` (limite de 200 arquivos / 4 MiB),
  cria release draft e finaliza.
- **Propostas (PRs)**: lista, detalhe, create com `find/replace` e hash
  esperado, ready-for-review, close, delete-branch, action/merge com
  `expected_head_sha` e `approval_id`.
- **Change set**: até 100 arquivos, 256 KiB por arquivo, artefatos staged até
  64 MiB, digest canônico idêntico ao `_change_set_canonical_digest` do Python
  (vetores golden em `internal/domain/changeset_test.go`).
- **Identidade**: lookup no Authentik (`FORJA_IDENTITY_MODE=docker-exec`, `rest`
  ou `disabled`) e reconciliação de colaboradores do Forgejo (usuário criado no
  Forgejo quando o diretório já o conhece).
- **Rollback/exclusão de projeto**: `POST /project/rollback` em dry-run ou
  execute com confirmação `ROLLBACK <slug>`; remove o repositório, aciona o
  komodo-agent e apaga o estado local.
- **Arquivos (FileOps v118–v122)**: `GET /project/file/history`,
  `POST /project/file/{commit,rollback}` e `GET /project/file/debug`, com
  ledger append-only por projeto (JSONL, sem SQLite), escrita pela Contents API
  (POST cria, PUT atualiza) e webhook `file_event` para o Komodo.
- **Importação de bundle**: `POST /project/import-bundle` aplica um Git bundle
  no repositório com verificação de HEAD, branch de backup, troca/restauração do
  default branch e credencial efêmera fora da URL/argv.
- **Archive**: `GET /project/archive?slug=&ref=` entrega o `tar.gz` do Forgejo
  com `X-CloudIF-SHA256`, limite de tamanho e verificação de gzip.
- **Webhooks**: Forgejo (HMAC SHA-256/SHA-1) e Komodo (token por projeto);
  push em `main` enfileira `project/ensure → stack/pull → stack/deploy` e
  acompanha o status por até 420 s.

## Layout

```
cmd/forja-agent/            main: config, wiring, servidor, shutdown gracioso
cmd/contract-replay/        grava/reexecuta o contrato read-only (JSONL)
internal/config/            leitura do env file + variáveis (FORJA_/FORGEJO_/KOMODO_/CLOUDIF_)
internal/domain/            regexes, slugs, caminho/branch, digest canônico do change set
internal/state/             documentos JSON por projeto (formato do Python) e eventos
internal/fileops/           ledger append-only por projeto (JSONL) das rotas de arquivo
internal/forgejo/           cliente REST + interfaces por capacidade
internal/gitcli/            git para import-bundle: auth efêmera e redação de credenciais
internal/komodo/            Komodo API + komodo-agent (interfaces)
internal/identity/          Authentik via `ak shell` ou REST, provisionamento Forgejo
internal/agent/             casos de uso: ensure, release, propostas, fileops, bundle, identidade
internal/httpapi/           rotas, autenticação, envelope JSON, métricas
internal/replay/            comparador de contrato (status, chaves, tipos)
internal/obs/               logs JSON e registro Prometheus
scripts/                    import-fileops.py, record-contract.sh, verify-cutover.sh
testdata/                   transcrição read-only do contrato
```

## Build e testes

```bash
# binário estático (Linux, alvo de produção)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X cloudiff.local/agents/forja-agent/internal/config.Version=$(git describe --tags --always || echo dev)" \
  -o bin/forja-agent ./cmd/forja-agent

# gates locais (executados nesta implementação)
go test ./...
go vet ./...
gofmt -l .

# ferramenta de replay do contrato (Linux, estático)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/contract-replay ./cmd/contract-replay

# pacote de cutover completo (binários + scripts + testdata + docs + SHA256SUMS)
python3 scripts/build-release.py --version 0.2.0
```

O binário não tem dependências externas: só biblioteca padrão.

## Execução

```bash
FORJA_AGENT_TOKEN='<token>' \
FORGEJO_URL='https://cloudiff.duckdns.org/git' \
FORGEJO_TOKEN='<token>' \
KOMODO_URL='https://komodoiff.duckdns.org' \
KOMODO_TOKEN='<token>' \
./bin/forja-agent
```

Flags: `-addr`, `-env-file`, `-state-dir`, `-event-dir`, `-artifact-dir`,
`-fileops-dir`, `-log-level`, `-version`. Variáveis de ambiente vencem o arquivo
`/etc/cloudif/forja-agent.env`, como no Python.

### Configuração

| Variável | Default | Uso |
|---|---|---|
| `FORJA_AGENT_HOST` / `FORJA_AGENT_PORT` | `0.0.0.0` / `18095` | bind |
| `FORJA_AGENT_TOKEN` | — | token do agente (falha fechada se vazio) |
| `FORJA_ALLOWED_CLIENT` | — | IPs extras (`;`/`,`/`|`); loopback sempre permitido |
| `FORJA_AGENT_PRIVATE_URL` | `http://127.0.0.1:<porta>` | URL usada nos webhooks |
| `FORJA_ENVFILE` | `/etc/cloudif/forja-agent.env` | arquivo de ambiente |
| `FORJA_STATE_DIR` | `/var/lib/cloudif/forja-agent/projects` | estado por projeto |
| `FORJA_EVENT_DIR` | `/var/lib/cloudif/forja-agent/events` | eventos |
| `FORJA_ARTIFACT_STAGE_DIR` | `/var/lib/cloudif/forja-agent/artifacts` | artefatos staged |
| `FORJA_FILEOPS_DIR` | `<pai de FORJA_STATE_DIR>/fileops` | ledger JSONL do FileOps |
| `FORJA_IMPORT_MAX_BYTES` | `268435456` (256 MiB) | teto do corpo de `/project/import-bundle` |
| `FORJA_GIT_BINARY` | `git` | binário git do `import-bundle` |
| `FORJA_IDENTITY_MODE` | `docker-exec` | `docker-exec`, `rest` ou `disabled` |
| `FORJA_IDENTITY_CONTAINER` | `authentik-server-1` | container do Authentik (`docker-exec`) |
| `FORJA_AUTHENTIK_URL` / `FORJA_AUTHENTIK_TOKEN` | — | API do Authentik (`rest`) |
| `FORJA_AUTHENTIK_TIMEOUT` | `20s` | deadline do lookup REST |
| `FORJA_REQUEST_TIMEOUT` | `30s` | deadline por requisição |
| `CLOUDIF_INTEGRATION_TIMEOUT` | `8s` | probes de `/status` |
| `FORJA_SHUTDOWN_TIMEOUT` | `30s` | drenagem no SIGTERM |
| `FORJA_MAX_BODY_BYTES` | `1048576` | corpo JSON (change set usa 64 MiB) |
| `FORJA_ARTIFACT_MAX_BYTES` | `67108864` | upload de artefato |
| `CLOUDIF_ARCHIVE_MAX_BYTES` | `1073741824` | teto do `/project/archive` (clamp 64 MiB–2 GiB) |
| `FORGEJO_URL` / `FORGEJO_TOKEN` / `FORGEJO_OWNER` / `FORGEJO_REPO_PREFIX` | — / — / `cloudif` / `cloudif-` | Forgejo |
| `FORGEJO_PRIVATE` / `FORGEJO_AUTO_INIT` | `true` / `true` | criação de repo |
| `FORGEJO_SERVICE_USER` | `cloudif-bot` | usuário do Basic auth efêmero do `import-bundle` |
| `KOMODO_URL` / `KOMODO_TOKEN` | — | API direta (status e webhook) |
| `KOMODO_API_BASE` | — | base administrativa do webhook Komodo |
| `KOMODO_WEBHOOK_URL` | — | acionamento manual (`/komodo/trigger`) |
| `KOMODO_AGENT_URL` / `KOMODO_AGENT_TOKEN` | — | komodo-agent (`/komodo/*` no push) |

Nenhum segredo é embutido no código; os valores vêm de ambiente/arquivo 0600.

## Observabilidade

- `GET /health` (contrato legado) e `GET /healthz` (liveness sem dependência).
- `GET /readyz`: verifica escrita no diretório de estado.
- `GET /metrics`: `cloudiff_forja_agent_up`, `_build_info`, `_requests_total{route,code}`,
  `_request_duration_seconds_{sum,count}`, `_inflight_requests`,
  `_idempotent_replays_total`.
- Logs JSON com `trace_id` por requisição; corpo de requisição nunca é logado.

## Estado e rollback

O estado continua em `projects/<slug>.json` com o mesmo formato do Python:
campos desconhecidos são preservados, `updated_at` é reescrito. Escritas são
atômicas (tmp + rename, 0600) e serializadas por slug. Voltar ao Python no
mesmo diretório não perde dados. Não há SQLite novo.

## Documentos

- `CONTRACT.md` — contrato HTTP completo, diferenças declaradas (D1–D27) e as
  rotas de arquivo/bundle (§12).
- `MIGRATION.md` — fases, unit systemd endurecida, cutover, rollback e gates.
- `VALIDATION.md` — o que foi verificado, com comando e evidência; gates
  BLOCKED-HOST com o comando exato.
- `CUTOVER.md` — procedimento da janela: instalação, env, portas, gate,
  verificação e rollback.
- `STATUS.md` — o que foi entregue e o que é pendência declarada.
