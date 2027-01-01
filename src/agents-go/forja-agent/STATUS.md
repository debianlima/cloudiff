# STATUS — forja-agent (Go)

Última atualização: **2026-12-14** (implementação local, Windows).
Nada foi executado no host `forja`; nenhuma unidade, container ou arquivo de
produção foi tocado. Nenhum segredo foi lido ou copiado.

## 1. Entregue

| Item | Situação |
|---|---|
| `go.mod` (módulo `cloudiff.local/agents/forja-agent`, Go 1.26.3, zero dependências) | pronto |
| `cmd/forja-agent/main.go` — config, wiring, servidor, SIGTERM/SIGINT, shutdown 30 s | pronto |
| `cmd/contract-replay` — grava e reexecuta o contrato read-only (JSONL) | pronto |
| `internal/config` — env file + ambiente, defaults legados, validação, `FORJA_FILEOPS_DIR`, `FORJA_IMPORT_MAX_BYTES`, modo `rest` | pronto |
| `internal/domain` — regexes, slugs, caminho/branch seguros, digest canônico do change set | pronto |
| `internal/state` — documentos JSON por projeto, eventos, escrita atômica | pronto |
| `internal/fileops` — ledger append-only por projeto (JSONL), IDs monotônicos, idempotência | pronto |
| `internal/forgejo` — cliente REST + interfaces por capacidade, `CreateFile`, `UpdateDefaultBranch` | pronto |
| `internal/gitcli` — runner git injetável, auth efêmera por env, redação de credenciais | pronto |
| `internal/komodo` — Komodo API e komodo-agent atrás de interfaces | pronto |
| `internal/identity` — `ak shell`, **REST do Authentik**, `disabled`, provisionamento Forgejo | pronto |
| `internal/agent` — ensure, rollback, archive, release, propostas, change set, artefatos, webhooks, identidade, **fileops**, **import-bundle** | pronto |
| `internal/httpapi` — rotas v118–v122, auth, envelope, métricas, aliases | pronto |
| `internal/replay` — comparador de contrato (status, chaves, tipos) | pronto |
| `internal/obs` — log JSON, registro Prometheus | pronto |
| `scripts/import-fileops.py` — migra `fileops.db` → JSONL preservando IDs | pronto |
| `scripts/record-contract.sh`, `scripts/verify-cutover.sh` | prontos |
| `README.md`, `CONTRACT.md`, `MIGRATION.md`, `VALIDATION.md`, `CUTOVER.md`, `STATUS.md` | prontos |

Testes: `config_test.go`, `store_test.go` (state), `changeset_test.go`,
`client_test.go` (forgejo e komodo), `directory_test.go`, `authentik_test.go`,
`service_test.go`, `fileops_test.go`, `importbundle_test.go`, `fakes_test.go`,
`server_test.go`, `fileops_test.go` (httpapi), `obs_test.go`, `store_test.go`
(fileops), `git_test.go`, `replay_test.go`. Oráculo Python do digest:
`internal/domain/testdata/canonical_digest_oracle.py`.

## 2. Verificação executada (real)

Ambiente: Windows 11, `go version go1.26.3 windows/amd64`, Python 3.11.15
(apenas importador e oráculo). Detalhe completo em `VALIDATION.md`.

| Comando | Resultado |
|---|---|
| `go test ./... -count=1` | **PASS** — 12 pacotes ok, 145 testes; `cmd` sem testes |
| `go test -race ./... -count=1` | **PASS** — 12 pacotes ok, sem races |
| `go vet ./...` | **PASS** — saída vazia |
| `gofmt -l .` | **PASS** — saída vazia |
| build estático Linux (`CGO_ENABLED=0`, `-trimpath -s -w`) | **PASS** — 7.876.770 bytes, ELF64 estático, stripped |
| build Windows de smoke | **PASS** — 8.117.248 bytes |
| `forja-agent -version` | `forja-agent 0.2.0-smoke` |
| smoke HTTP (porta 28095) | **PASS** — ver `VALIDATION.md` §2 |
| `scripts/verify-cutover.sh` contra o binário + release | **PASS** — `cutover verification passed` com replay 12/12; **FAIL** correto com `EXPECT_SERVICE` errado (exit 1) |
| `scripts/build-release.py --version 0.2.0` | **PASS** — pacote Linux amd64 com binários, scripts, testdata, docs e `SHA256SUMS` |
| `scripts/import-fileops.py --dry-run` | **PASS** — não cria o diretório de destino |
| `contract-replay` contra o Go | **PASS** — 12/12 casos read-only |
| `scripts/import-fileops.py` em SQLite sintético | **PASS** — 2 eventos, IDs preservados |
| vetores do digest canônico | **PASS** — 5 casos calculados pela função Python original |

## 3. Cobertura por comportamento

- **Auth**: token ausente/errado → 403; `X-CloudIF-Token` e `Bearer` aceitos;
  allowlist de IP antes do token; token vazio nega tudo e `/health` continua.
- **Contrato**: `Content-Type`, `Cache-Control`, envelope `ok/error`, HEAD sem
  corpo, 501 para verbos não suportados, 404 `not_found`.
- **Provisão**: org/repo, reparo de prefixo duplicado, webhook HMAC, webhook
  Komodo local, trigger sem URL, `forja_agent_status ok|attention`.
- **Webhooks**: assinatura SHA-256/SHA-1, evento não-push, push em `main`
  enfileirado, token Komodo por projeto, fila saturada (`queued:false`).
- **Release**: validação de versão/commit, commit inexistente, dry-run,
  criação 201, finalização 200/404.
- **Rollback de projeto**: dry-run, confirmação obrigatória, `skip_komodo`,
  DELETE no Forgejo, chamada `/komodo/project/rollback`, remoção do estado.
- **Archive**: slug/ref, gzip inválido, upstream 404, limite, digest entregue.
- **Propostas**: validação de query, mergeability, campos exatos, merge com
  SHA 40 + `apr_`, ready-for-review remove `WIP: `.
- **Change set**: 17 casos negativos + digest + idempotência de artefato.
- **FileOps**: commit create/update/fallback de sha, histórico 50/100,
  rollback (restaurar/apagar/ignorar `failed`), debug sem conteúdo, ledger
  append-only com linha truncada, idempotência por chave e por alvo.
- **Import bundle**: validação de cabeçalhos e tamanho, projeto/repo, digest e
  truncamento, fluxo git com backup de branch e PATCH do default branch,
  idempotência por HEAD, redação de credenciais.
- **Identidade**: `ak shell`, REST (usuário/grupo/`groups_obj`/UUID), modos
  `disabled`, membership adiciona/remove e persiste `managed_collaborators`.
- **Estado**: merge preservando campos desconhecidos, quarentena de JSON
  corrompido, listagem ordenada, evento, readiness sem resíduo.
- **Clientes**: cabeçalhos legados, fallback de commit, base64 com newline,
  mergeable tri-estado, retry só em GET, paths com escape.

## 3.1 Correção da retomada

- Ledger JSONL: `Append` agora verifica o último byte do arquivo e, se uma
  linha truncada por `kill -9` não terminou em `\n`, insere um separador antes
  do próximo evento. O fragmento continua no disco (append-only, não é
  reescrito) e o evento novo permanece legível. Teste:
  `TestAppendAfterTornLineWithoutNewlineStartsOnNewLine`.
- Pacote de cutover autocontido (`scripts/build-release.py`) com
  `forja-agent`, `contract-replay`, scripts (incluindo `verify-rollback.sh`),
  transcrição read-only e docs; `verify-cutover.sh`/`record-contract.sh` usam o
  `contract-replay` da release sem exigir Go no host.
- `CUTOVER.md`: janela inclui `sha256sum -c SHA256SUMS`, `chown -R
  cloudif-forja:cloudif-forja /var/lib/cloudif/forja-agent` antes de subir o Go
  e replay 12/12 no gate; rollback usa `scripts/verify-rollback.sh`.

## 4. Pendências e bloqueios

| ID | Pendência | Situação |
|---|---|---|
| P1 | Rotas `/project/file/{history,commit,rollback,debug}` e `/project/import-bundle` | **RESOLVIDO** no código e nos testes; falta replay contra o Python e git real (**BLOCKED-HOST**) |
| P2 | `GET/POST /auth/debug` removido (D13) | decisão de segurança mantida |
| P3 | Adaptador REST do Authentik | **IMPLEMENTADO** (`FORJA_IDENTITY_MODE=rest`); equivalência com `ak shell` **BLOCKED-HOST** |
| P4 | Replay de contrato contra o Python real | **FERRAMENTA PRONTA** (`cmd/contract-replay`, `scripts/record-contract.sh`); execução **BLOCKED-HOST** |
| P5 | Unit systemd endurecida não instalada | documentada em `MIGRATION.md` §4 e `CUTOVER.md` §5 |
| P6 | SIGTERM/drenagem em Linux | **BLOCKED-HOST** (Windows não envia SIGTERM) |
| P7 | RSS ≤ 25 MB e p99 `/healthz` ≤ 20 ms | **BLOCKED-HOST** (alvo, não medido) |
| P8 | Fallback git CLI para arquivo no change set/commit | ausente por decisão (ADR §10.3; D5/D21) |
| P9 | Contrato GraphQL do Komodo | não exercitado; o agente só fala `/komodo/*` |
| P10 | Valores reais de `FORJA_ALLOWED_CLIENT`, `FORJA_AGENT_PRIVATE_URL`, `KOMODO_API_BASE` | não lidos (config de produção); conferir no cutover |
| P11 | `docker exec` de identidade/provisionamento | **BLOCKED-HOST** (binário/containers/permissões) |
| P12 | `/metrics` público no bind interno | confirmar no cutover se exige token/allowlist |
| P13 | Fila de push limitada a 4 | mudança de comportamento declarada; requer aceite |
| P14 | Limites de corpo JSON (1 MiB / 64 MiB) | endurecimento declarado (D8, D26) |
| P15 | `detail.data` vazio em erros tipados (D2) | cosmético; nenhum consumidor localizado |
| P16 | `fileops.db` real não importado/testado | **BLOCKED-HOST**; dry-run obrigatório no cutover |
| P17 | `git` real no `import-bundle` | **BLOCKED-HOST**; runner fake cobre o fluxo |
| P18 | Store Postgres para FileOps | **substituído** por ledger JSONL (D17); Postgres não é dependência do módulo |

## 5. Divergências que exigem aprovação explícita

D3 (missing `project_slug` em `/forgejo/*`), D4 (release recusa migração com
falha de leitura), D6 (409 `invalid_repo_mapping`), D7 (400 para corpo
não-objeto), D8 (limites de corpo/fila), D9 (`queued:false`), D13
(`/auth/debug`), D14 (retry em GET) e D17–D27 (ledger JSONL, resolução de
repo, validação estrita, debug sem conteúdo, git/auth do bundle, Authentik
REST, campos de idempotência, limite de 64 MiB, novas variáveis). Todas em
`CONTRACT.md` §11.

## 6. Lacunas de informação (não inventadas)

- Valores de configuração de produção não foram lidos; qualquer afirmação
  sobre token/URL efetiva é **[LACUNA]**.
- Papel dos hosts `10.62.91.3` e `10.62.91.5` nas URLs default dos brokers não
  foi provado (`forja-code.md` §12).
- A porta 18097 citada pela hospedagem continua sem listener/unidade.
- Não há telemetria histórica de latência de `ensure`/release; as metas são alvo.
- O contrato exato da API do Authentik foi implementado a partir da API pública
  v3 (`/api/v3/core/{users,groups}/`), não de uma instância real; a semântica do
  filtro `search` precisa ser confirmada no lab (D24, BLOCKED-HOST).
- O formato real do `fileops.db` de produção foi inferido do DDL no código
  Python (linhas 1176–1200); a importação só será provada com o arquivo real
  (BLOCKED-HOST).
- `cloudif-project-ensure.py` aponta hooks do Supabase para
  `POST http://10.62.91.2:18095/webhook/supabase/<projeto>`, rota que **não
  existe** no agente Python nem no Go (ambos respondem 403 por falta de token).
  Integração já quebrada, fora do escopo.

## 7. Próximo passo recomendado

1. Revisão independente do diff desta pasta (nenhum outro diretório foi alterado).
2. Fase 1 do `MIGRATION.md` em host de laboratório: replay de contrato,
   importação do `fileops.db`, git/bundle real, Authentik REST, falhas
   induzidas e medição de RSS/p99.
3. Executar `VALIDATION.md` §6 e registrar os resultados; só então abrir a
   janela do `CUTOVER.md`.
