# CONTRACT — forja-agent (Go)

Contrato HTTP observável do `forja-agent`. Fonte de verdade:
`components/runtime/current-apps/forja-agent-current/cloudif-forja-agent.py`
(lido em 2026-12-13; 3.634 linhas) e os relatórios
`forja-code.md` / `forja-rea.md`. Onde a documentação e o código divergem,
**o código vence** e a divergência está anotada aqui.

Porta: **18095** (`FORJA_AGENT_HOST`/`FORJA_AGENT_PORT`). Protocolo HTTP/1.1.
Nenhuma rota usa TLS: o bind é interno (`10.62.91.2`) e a borda é o NPM.

## 1. Convenções de fio

| Item | Valor |
|---|---|
| `Content-Type` (resposta JSON) | `application/json; charset=utf-8` |
| `Cache-Control` | `no-store` |
| Corpo | JSON indentado com 2 espaços, UTF-8 sem escape ASCII |
| Ordem das chaves | **não garantida** (Go ordena por chave; o Python preserva inserção) |
| `X-Content-Type-Options` | **não enviado** em JSON (o Python também não envia; o relatório afirmava que sim) |
| Resposta de erro | `{"ok": false, "error": "<slug>"}` (+ campos auxiliares) |
| `HEAD` | responde cabeçalhos, sem corpo |

### Autenticação

- Cabeçalho `X-CloudIF-Token: <token>` **ou** `Authorization: Bearer <token>`
  (o primeiro vence).
- Token esperado: `FORJA_AGENT_TOKEN` (ambiente vence o env file).
- Comparação em tempo constante (`crypto/subtle`).
- **Allowlist de cliente antes do token**: `127.0.0.1`, `::1` e o que estiver em
  `FORJA_ALLOWED_CLIENT` (separadores `,`, `;`, `|`). Qualquer outro IP recebe
  403 mesmo com token válido (comportamento de `_cloudif_v110_auth_result`).
- Token não configurado ⇒ todas as rotas autenticadas respondem 403
  (`server_token_not_configured` no Python; o corpo é o mesmo `invalid_token`).
- Falha de autenticação: **403** `{"ok":false,"error":"invalid_token"}`.
  O agente nunca responde 401.

Rotas **sem** autenticação de token: `GET/HEAD /health`, `GET /healthz`,
`GET /readyz`, `GET /metrics`, e os dois webhooks (que têm autenticação própria).

### Limites de corpo

| Rota | Limite | Resposta ao exceder |
|---|---:|---|
| JSON em geral | `FORJA_MAX_BODY_BYTES` (1 MiB) | 413 `body_too_large` |
| `/project/proposal/change-set/create` | `FORJA_ARTIFACT_MAX_BYTES` (64 MiB) | 413 `body_too_large` |
| `/project/file/commit` | `FORJA_ARTIFACT_MAX_BYTES` (64 MiB) | 413 `body_too_large` |
| `/project/proposal/artifact/stage` | `FORJA_ARTIFACT_MAX_BYTES` (64 MiB) | 413 `artifact_too_large` |
| `/project/import-bundle` (corpo cru) | `FORJA_IMPORT_MAX_BYTES` (256 MiB) | 413 `invalid_bundle_size` (+ `max_bytes`) |
| Webhooks | 8 × `FORJA_MAX_BODY_BYTES` (8 MiB) | 413 `body_too_large` |

O `/project/import-bundle` exige `Content-Length` (é o tamanho declarado que o
Python lia); corpo chunked/ausente ⇒ 413 `invalid_bundle_size`.

O Python não limitava corpo JSON (exceto o stage, 64 MiB). O limite é
endurecimento declarado em §11 (D8, D26).

### Timeouts

| Rota | Deadline |
|---|---|
| `FORJA_REQUEST_TIMEOUT` (30 s) | default |
| `/project/ensure`, `/project/release/*`, `/project/membership/reconcile`, `/project/rollback`, `/project/archive`, `/project/file/commit`, `/project/file/rollback` | mínimo 2 min |
| `/project/proposal/change-set/create` | 5 min |
| `/project/import-bundle` | 10 min (bundle de até 256 MiB + verify + clone + push) |

## 2. Tabela de rotas

| Método | Caminho | Auth | Status possíveis |
|---|---|---|---|
| GET, HEAD | `/health` | pública | 200, 404 (HEAD fora de `/health*`) |
| GET | `/healthz` | pública | 200 |
| GET | `/readyz` | pública | 200, 503 |
| GET | `/metrics` | pública | 200 |
| GET | `/status` | token | 200, 403 |
| GET | `/projects` | token | 200, 403 |
| GET | `/project/status?slug=` | token | 200, 403, 404 |
| GET | `/project/archive?slug=&ref=` | token | 200 (gzip), 400, 403, 404, 409, 413, 502, 503 |
| GET | `/project/proposals?slug=&state=&limit=` | token | 200, 400, 403, 404, 502 |
| GET | `/project/proposal?slug=&number=` | token | 200, 400, 403, 404, 502 |
| POST | `/project/ensure` | token | 200, 403, 503 |
| POST | `/project/rollback` | token | 200, 400, 403, 500 |
| GET | `/project/file/history?project_slug=&path=` | token | 200, 400, 403, 500 |
| POST | `/project/file/commit` | token | 200, 400, 403, 409, 413, 422, 502, 503 |
| POST | `/project/file/rollback` | token | 200, 400, 403, 404, 409, 502, 503 |
| GET | `/project/file/debug?project_slug=&path=&branch=` | token | 200, 403 |
| POST | `/project/import-bundle` | token | 200, 201, 400, 403, 404, 409, 413, 422, 500, 502, 503 |
| POST | `/forgejo/ensure-repo` | token | 200, 403, 503 |
| POST | `/forgejo/ensure-webhook` | token | 200, 403, 503 |
| POST | `/komodo/ensure-webhook` | token | 200, 403, 503 |
| POST | `/komodo/trigger` | token | 200, 403, 503 |
| POST | `/project/release/prepare` | token | 200, 201, 400, 403, 404, 422, 502 |
| POST | `/project/release/finalize` | token | 200, 400, 403, 404, 502 |
| POST | `/identity/lookup` | token | 200, 403, 502 |
| POST | `/project/membership/reconcile` | token | 200, 403, 422 |
| POST | `/project/proposal/create` | token | 201, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/ready-for-review` | token | 200, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/close` | token | 200, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/delete-branch` | token | 200, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/action` | token | 200, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/merge` | token | 200, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/change-set/create` | token | 201, 400, 403, 404, 409, 502 |
| POST | `/project/proposal/artifact/stage` | token | 200, 201, 400, 403, 404, 409, 413, 422, 503 |
| POST | `/webhook/forgejo/{slug}` | HMAC | 200, 202, 400, 403, 404, 413 |
| POST | `/webhook/komodo/{slug}` | token do projeto | 200, 403, 404, 413 |
| qualquer outra | — | token (exceto webhooks) | 403 (sem token) / 404 `not_found` |
| PUT/DELETE/PATCH/... | — | — | 501 `method_not_allowed` |

## 3. Rotas de leitura

### `GET /health`

```json
{ "ok": true, "service": "cloudif-forja-agent-v4", "time": "2026-12-13T23:40:07" }
```

`HEAD /health` (ou qualquer caminho iniciado por `/health`) responde
`{"ok":true,"service":"cloudif-forja-agent-v4"}` sem `time`. `HEAD` fora de
`/health*` responde 404 `{"ok":false}`.

### `GET /status`

Probe síncrono; nunca falha a requisição quando o upstream está fora.

```json
{
  "ok": true,
  "forgejo": { "ok": true, "message": "Forgejo API respondeu.", "data": {"version": "15.0.0"} },
  "komodo":  { "ok": false, "message": "Komodo não respondeu nos endpoints testados. Último status 503." }
}
```

- `FORGEJO_URL` vazio → `{"ok":false,"message":"FORGEJO_URL vazio."}`.
- Falha → `{"ok":false,"message":"Forgejo API falhou. Status <n>.","detail":{"ok":false,"status":<n>,"data":{}}}`.
- `KOMODO_URL` vazio → `{"ok":false,"message":"KOMODO_URL vazio."}`.
- Komodo ok → `{"ok":true,"message":"Komodo respondeu em /health.","data":{...}}`.

### `GET /projects`

```json
{ "ok": true, "projects": [ { "project_slug": "…", "forgejo": {…}, "…": "…" } ] }
```

Lista todos os `projects/*.json` ordenados por nome. Documento corrompido é
ignorado e registrado no log.

### `GET /project/status?slug=<slug>`

`200 {"ok":true,"project":{...}}` ou `404 {"ok":false,"project":null}`.
Slug inválido ou ausente ⇒ 404.

### `GET /project/archive?slug=&ref=`

Baixa o `tar.gz` do repositório no `ref` (default `main`) e o devolve como
stream, com os cabeçalhos de proveniência do Python.

- 400 `invalid_request`: slug fora de `^[a-z0-9][a-z0-9._-]{0,62}$`, `ref` fora
  de `^[A-Za-z0-9._/-]{1,128}$`, `ref` com `..` ou começando/terminando em `/`.
- 404 `project_not_found`; 409 `invalid_repo_mapping`; 503
  `forgejo_not_configured` (URL/token ausentes).
- 413 `archive_too_large` acima de `CLOUDIF_ARCHIVE_MAX_BYTES`
  (default 1 GiB, clamp 64 MiB–2 GiB); 404/502 `archive_unavailable`
  (+ `upstream_status` quando o Forgejo responde); 502 `invalid_archive`
  quando o corpo não começa com o magic gzip `1f 8b`.
- 200: `Content-Type: application/gzip`, `Cache-Control: private, no-store`,
  `X-Content-Type-Options: nosniff`, `X-CloudIF-Project`, `X-CloudIF-Ref`,
  `X-CloudIF-SHA256` (sha256 do arquivo) e `Content-Length`.

O corpo é recebido em arquivo temporário dentro de `FORJA_ARTIFACT_STAGE_DIR`
para permitir o cálculo do digest e a checagem de tamanho antes dos cabeçalhos;
o arquivo é removido ao fim do stream.

### `GET /project/proposals?slug=&state=&limit=`

- Query permitida: `slug`, `state` (`open|closed|all`, default `open`),
  `limit` (1–50, default 20). Qualquer outra chave ⇒ 400 `invalid_query`.
- `404 project_not_found`; `502 forgejo_unavailable` (+ `upstream_status`).

```json
{
  "ok": true,
  "project_slug": "projeto-a",
  "repo": "cloudif/cloudif-projeto-a",
  "state": "open",
  "count": 1,
  "proposals": [{
    "number": 5, "title": "WIP: ajuste", "state": "open", "draft": true,
    "merged": false, "head": "cloudif-proposal-x", "head_branch": "cloudif-proposal-x",
    "head_sha": "…", "base": "main", "base_branch": "main", "base_sha": "…",
    "author": "ana", "created_at": "…", "updated_at": "…", "html_url": "…",
    "mergeable": true, "mergeable_state": "draft",
    "merge_block_reason": "proposal_is_draft", "controlled": true
  }],
  "read_only": true
}
```

`mergeable_state`: `merged | closed | draft | conflict | blocked | ready | unknown`,
com `merge_block_reason` correspondente (`already_merged`, `proposal_not_open`,
`proposal_is_draft`, `proposal_has_conflicts`, `proposal_not_mergeable`, `null`,
`mergeability_unknown`).

### `GET /project/proposal?slug=&number=`

`200 {"ok":true,"project_slug","repo","proposal":{…},"read_only":true}`;
400 `invalid_query`; 404 `project_not_found`/`proposal_not_found`;
502 `forgejo_unavailable`.

## 4. Provisão de projeto

### `POST /project/ensure`

Corpo livre (o documento do projeto). Obrigatório `project_slug` compatível com
`^[a-z0-9][a-z0-9._-]{1,62}$`.

Fluxo: garante org/repo no Forgejo → webhook Forgejo → webhook/token Komodo →
trigger Komodo → grava estado.

```json
{
  "ok": true,
  "message": "Projeto processado.",
  "project": {
    "project_slug": "projeto-a",
    "forgejo": {"ok": true, "created": true, "owner": "cloudif",
                 "repo": "cloudif-projeto-a", "url": "https://…", "message": "Repositório criado."},
    "forgejo_webhook": {"ok": true, "message": "Webhook Forgejo configurado.",
                         "url": "http://127.0.0.1:18095/webhook/forgejo/projeto-a",
                         "id": 11, "type": "forgejo"},
    "komodo_webhook": {"ok": true, "created_local": true, "created_remote": false,
                        "message": "Webhook/token CloudIF-Komodo gerado. API administrativa do Komodo não configurada.",
                        "url": "http://127.0.0.1:18095/webhook/komodo/projeto-a?token=…"},
    "komodo_trigger": {"ok": true, "executed": false,
                        "message": "KOMODO_WEBHOOK_URL não configurado. Estado do projeto atualizado.",
                        "payload_preview": {…}},
    "forja_agent_status": "ok",
    "finished_at": "2026-12-13T23:40:07",
    "updated_at": "2026-12-13T23:40:07"
  }
}
```

- `project_slug` inválido ⇒ **HTTP 200** com
  `{"ok":false,"message":"project_slug inválido."}` (legado).
- Falha de repositório ⇒ `ok:false`, `forja_agent_status:"attention"` e
  `forgejo_webhook.message = "Webhook não criado porque repositório Forgejo falhou."`.
- `503 state_write_failed` (novo): não foi possível persistir o estado.
- `ensure_forgejo_repo` determina o namespace:
  `forgejo_owner`/`owner_user`/`access.owner` e `forgejo_owner_kind`
  (`user` default, `org` cria a organização). Sem owner, cria em `/user/repos`.
  Nome canônico `FORGEJO_REPO_PREFIX` + slug; repo legado com prefixo duplicado é
  renomeado (campo `repaired: true`).
- Os segredos `forgejo_webhook_secret` e `komodo_webhook_token` são gerados com
  32 bytes aleatórios (base64url) e persistidos no documento.

### `POST /forgejo/ensure-repo`, `POST /forgejo/ensure-webhook`

Mesmo corpo livre; respondem `200 {"ok":<bool>,"project":{…}}` e gravam o estado.
`/forgejo/ensure-repo` também garante o webhook quando o repo está ok.

### `POST /komodo/ensure-webhook`, `POST /komodo/trigger`

`200 {"ok":<bool>,"project":{…}}`. `/komodo/trigger` envia o payload de
`trigger_komodo` para `KOMODO_WEBHOOK_URL` com `Authorization: Bearer`.

### `POST /project/rollback` (v117)

Usada pelo fluxo de exclusão de projeto do Portal. `dry-run` é o padrão;
`execute` exige confirmação literal.

```json
{ "project_slug": "projeto-a", "execute": false,
  "owner": "cloudif", "repo": "cloudif-projeto-a",
  "repo_url": "https://…/git/cloudif/cloudif-projeto-a",
  "owner_kind": "user", "skip_komodo": false, "confirm": "ROLLBACK projeto-a" }
```

- 400 `{"ok":false,"error":"project_slug inválido"}` se o slug normalizado é vazio.
- 400 `{"ok":false,"error":"confirmacao_invalida","expected_confirm":"ROLLBACK <slug>"}`
  quando `execute` é verdadeiro e `confirm` difere.
- `execute` é literal: `payload.execute is true` ou `mode == "execute"`
  (strings `"true"` **não** ativam).
- `forgejo`: `DELETE /repos/{owner}/{repo}`. 200/202/204 ⇒ `deleted:true`;
  404 ⇒ `deleted:true,status:"already_absent"`; token ausente ⇒
  `status:"missing_forgejo_token"` (não bloqueia o rollback).
- `komodo`: `POST <KOMODO_AGENT_URL|http://10.62.91.2:18098>/komodo/project/rollback`
  com `{"project_slug","execute","confirm","source":"forja-agent-v117"}`, sem
  token (igual ao Python); 200/201/202 conta como ok. `skip_komodo:true` pula
  com `{"attempted":false,"skipped":true,"reason":"runtime_already_destroyed_by_caller"}`.
- `local_state`: `{path,present,removed}`; em `execute` com `ok:true` o
  documento `projects/<slug>.json` é removido.
- 200 quando `ok`; 500 com o mesmo corpo quando o Forgejo (fora de
  `already_absent`/`missing_forgejo_token`) ou o Komodo falha.

## 5. Release

### `POST /project/release/prepare`

```json
{ "project": "projeto-a", "version": "v1.2.3", "commit": "abcdef1",
  "dry_run": false, "notes": "opcional até 12000 chars" }
```

- 400 `invalid_project` | `invalid_version` (com `expected`) | `invalid_commit`
- 404 `commit_not_found` (`{"project","repo"}`)
- 422 `migration_bundle_failed` (`detail` com `migration_list_failed`,
  `too_many_migrations`, `migration_bundle_too_large` ou `migration_decode_failed`)
- 200 `dry_run:true` ou release já existente (`existing:true`)
- 201 release criada (`release_id`, `release_url`, `draft:true`, `existing:false`)
- 502 `release_create_failed`

```json
{
  "ok": true, "dry_run": false, "project": "projeto-a",
  "owner": "cloudif", "repo": "cloudif-projeto-a",
  "version": "v1.2.3", "commit": "abcdef1",
  "migrations": {"ok": true, "items": [
    {"name": "0001_init.sql", "size": 123, "sha256": "…", "content_b64": "…"}
  ], "count": 1, "total_bytes": 123},
  "release_id": 7, "release_url": "https://…/releases/7", "draft": true, "existing": false
}
```

Limites: 200 migrações, 4 MiB decodificados, nome `^[0-9][0-9A-Za-z_.-]*\.sql$`.

### `POST /project/release/finalize`

```json
{ "project": "projeto-a", "version": "v1.2.3", "release_id": "7", "notes": "opcional" }
```

400 `invalid_release_identity`; 404 `release_not_found`; 502
`release_finalize_failed`; 200
`{"ok":true,"project","version","release_id","release_url","draft":false}`.

## 6. Propostas (pull requests)

Todas exigem `project_slug` válido e que o projeto exista (404
`project_not_found`). O repositório vem de `forgejo.owner/repo` do documento,
com fallback para `FORGEJO_OWNER` e `FORGEJO_PREFIX`.

### `POST /project/proposal/create`

Campos permitidos: `project_slug`, `base_branch` (default `main`; precisa ser
`main`), `path` (`^site/(…)*\.html$`), `expected_sha256` (64 hex), `find`
(1–512), `replace` (≤1024), `title` (4–160), `body` (≤4000), `trace_id`,
`approval_id`, `requested_by`.

`400 invalid_request`; `404 file_not_found`; `409 hash_mismatch` (+
`actual_sha256`) ou `match_count`; `502 commit_failed`/`pull_request_failed`
(+ `branch_cleaned`); `201`:

```json
{ "ok": true, "project_slug": "projeto-a", "repo": "cloudif/cloudif-projeto-a",
  "base_branch": "main", "branch": "cloudif-proposal-<20hex>", "path": "site/index.html",
  "before_sha256": "…", "after_sha256": "…", "commit_sha": "…",
  "pull_request": {"number": 1, "title": "WIP: …", "draft": true, "state": "open", "html_url": "…"},
  "approval_id": "…", "requested_by": "…", "trace_id": "…", "main_modified": false }
```

### `POST /project/proposal/ready-for-review`

Conjunto exato: `project_slug`, `number`, `requested_by`, `trace_id`.
400 `invalid_request`; 409 `proposal_not_controlled`, `proposal_already_merged`,
`proposal_not_open`; 502 `proposal_ready_failed`. Remover o prefixo `WIP: ` é a
condição para sair de draft. Resposta 200 com `already_ready`, `main_modified:false`.

### `POST /project/proposal/close`

Conjunto exato: `project_slug`, `number`, `trace_id`, `requested_by`.
200 inclui `state:"closed"`, `branch`, `base`, `already_closed`, `branch_deleted:false`.
409 `proposal_not_controlled` | `proposal_not_open`; 502 `proposal_close_failed`
| `proposal_close_not_confirmed`.

### `POST /project/proposal/delete-branch`

Mesmo conjunto de campos. 409 `proposal_not_controlled` |
`proposal_must_be_closed_or_merged`; 200 com `branch_deleted` e
`already_absent`; 502 `branch_lookup_failed` | `branch_delete_failed` |
`branch_delete_not_confirmed`.

### `POST /project/proposal/action`

Conjunto exato: `project_slug`, `proposal_number`, `action`
(`close|delete-branch|merge`), `trace_id`, `approval_id`, `requested_by` e,
somente em `merge`, `expected_head_sha` (40 hex). `approval_id` de merge:
`^apr_[a-f0-9]{20}$`.

- `close`: 200 com `state`, `draft`, `head`, `base`, `already_closed`,
  `main_modified:false`.
- `delete-branch`: 409 `proposal_still_open`; 200 com `branch_deleted`.
- `merge`: 409 `head_sha_mismatch` (+ `actual_head_sha`), `proposal_not_open`,
  `proposal_is_draft`; 502/409 `proposal_merge_failed` (+ `upstream_status`);
  502 `proposal_merge_not_confirmed`; 200 com `merged`, `merged_at`,
  `merge_commit_sha`, `main_modified:true`.

### `POST /project/proposal/merge`

Conjunto exato: `project_slug`, `number`, `expected_head_sha`, `approval_id`,
`requested_by`, `trace_id`; normaliza para `action=merge`.

## 7. Change set e artefatos

### `POST /project/proposal/artifact/stage`

Cabeçalhos obrigatórios:

| Cabeçalho | Regra |
|---|---|
| `X-CloudIF-Artifact-Id` | `^art_[a-f0-9]{24}$` |
| `X-CloudIF-Project-Slug` | slug válido |
| `X-CloudIF-Artifact-Sha256` | 64 hex minúsculo |
| `X-CloudIF-Artifact-Size` | 0–64 MiB, igual ao corpo |
| `X-CloudIF-Artifact-Expires` | unix; > agora e ≤ agora+24 h |

Respostas: 400 `invalid_artifact_headers` | `invalid_artifact_metadata` |
`invalid_artifact_expiry`; 422 `artifact_sha256_mismatch`; 404
`project_not_found`; 200 `{"ok":true,"artifact_id","status":"staged","idempotent":true,"size","sha256"}`
quando idêntico; 409 `artifact_stage_conflict`; 201 quando novo; 503
`artifact_stage_failed`.

### `POST /project/proposal/change-set/create`

Conjunto exato de 12 campos: `project_slug`, `base_branch` (`main`),
`workspace_id` (`^ws_[a-f0-9]{24}$`), `change_set_digest` (64 hex),
`archive_sha256` (64 hex), `ref` (`main`), `title` (4–160), `description`
(≤4000), `changes` (1–100), `trace_id`, `approval_id` (`^apr_[a-f0-9]{20}$`),
`requested_by`.

Cada change: `operation` (`create|update|delete|mkdir`), `path`,
`effective_path?`, `expected_sha256` (obrigatório em update/delete),
`content_base64`/`content_sha256`/`size` **ou** `artifact_id` (com
`content_sha256`/`size`). `mkdir` exige `content_base64: ""`. Caminhos:
relativos, sem `..`, sem `.git`, sem `\` ou controle.

O digest é `sha256` do JSON canônico
(`{"version":1,"project_slug","ref","archive_sha256","title","description","changes"}`,
chaves ordenadas, separadores compactos, UTF-8 sem escape ASCII). Vetores
golden: `internal/domain/changeset_test.go`.

Erros 400 (um por regra): `invalid_request_fields`,
`invalid_project_or_base`, `invalid_workspace_or_digest`,
`invalid_approval_identity`, `invalid_title_or_description`, `invalid_changes`,
`invalid_change`, `invalid_change_path_or_operation`, `duplicate_change_path`,
`expected_sha256_required`, `invalid_mkdir_content`,
`multiple_content_sources`, `invalid_artifact_metadata`, `invalid_content_base64`,
`invalid_content`, `invalid_content_utf8`, `content_metadata_mismatch`,
`change_set_too_large`, `change_set_digest_mismatch`; e os do artefato
(`artifact_not_staged`, `artifact_binding_mismatch`, `artifact_stage_expired`,
`artifact_integrity_failed`).

Outros: 404 `project_not_found`; 409
`proposal_branch_exists_without_pr` | `path_already_exists` | `hash_mismatch`
(+ `path`, `actual_sha256`) | `file_not_found`; 502 `branch_lookup_failed`,
`file_lookup_failed`, `branch_create_failed`, `change_commit_failed`,
`pull_request_failed` (com `branch_cleaned`); 200 idempotente quando a branch e
o PR já existem (`idempotent:true`); 201 com `files`, `commits`, `pull_request`,
`main_modified:false`, `secret_values_in_event:false`.

## 8. Identidade

### `POST /identity/lookup`

```json
{ "q": "ana", "type": "all|user|group" }
```

- `q` com menos de 2 ou mais de 120 caracteres ⇒ `200 {"ok":true,"query","type","items":[]}`.
- Sucesso ⇒ `200 {"ok":true,"query","type","items":[{…}],"secrets_exposed":false}`.
- Falha do diretório ⇒ `502 {"ok":false,"error":"authentik_lookup_failed","error_type":"…"}`.
- `FORJA_IDENTITY_MODE=disabled` ⇒ `502 {"ok":false,"error":"identity_lookup_disabled"}`.

Modos (`FORJA_IDENTITY_MODE`):

| Modo | Mecanismo |
|---|---|
| `docker-exec` (default) | `docker exec <FORJA_IDENTITY_CONTAINER> ak shell -c "<script>"` (igual ao Python) |
| `rest` | API do Authentik: `GET /api/v3/core/users/?search=&is_active=true&page_size=50` e `GET /api/v3/core/groups/?search=&page_size=50`, `Authorization: Bearer <FORJA_AUTHENTIK_TOKEN>` em `FORJA_AUTHENTIK_URL` |
| `disabled` | nega tudo |

O modo `rest` não precisa do socket do Docker e é o indicado para a unit
endurecida. `error_type` no modo REST: `not_configured`, `transport`,
`http_<status>`, `invalid_response`. No modo `rest` o provisionamento de
usuário no Forgejo continua via `docker exec` (D24).

Item de usuário: `type`, `principal`, `username`, `label`, `full_name`, `mail`,
`email`, `groups[]`, `source:"authentik"`. Grupo: mesmos campos com `groups:[]`.

### `POST /project/membership/reconcile`

```json
{ "project_slug": "projeto-a",
  "access": { "owner": "cloudif", "acl": [ {"type":"user","subject":"ana"},
                                            {"type":"group","subject":"devs"} ] } }
```

- 422 `invalid_project` | `repo_owner_missing` | `forgejo_credentials_missing`.
- 200 quando não há erros:

```json
{ "ok": true, "pending": false, "project": "projeto-a",
  "repo": "cloudif/cloudif-projeto-a", "owner": "cloudif",
  "desired_users": ["ana"], "added": ["ana"], "existing": [], "removed": ["old"],
  "pending_users": [], "ignored_groups": ["devs"], "errors": [] }
```

- 422 com `ok:false` e a lista `errors` quando algum colaborador falha.
- Usuário do diretório ausente do Forgejo é criado via
  `docker exec cloudif-forgejo forgejo admin user create … --random-password`;
  e-mail duplicado no diretório → e-mail placeholder
  `<user>@pending.cloudif.invalid`; conflito de e-mail no Forgejo → `pending`.

## 9. Webhooks

### `POST /webhook/forgejo/{slug}`

- Assinatura HMAC do corpo cru; aceita `X-Forgejo-Signature`,
  `X-Gitea-Signature`, `X-Hub-Signature-256` (`sha256=`) e `X-Hub-Signature`
  (`sha1=`); comparação em tempo constante.
- 404 `project_not_found`; 403 `invalid_webhook_signature`; 400
  `invalid_webhook_json`.
- Evento `push` em `refs/heads/main` ⇒ **202**
  `{"ok":true,"queued":true,"message":"Push validado; deploy automático enfileirado."}`.
- Demais eventos ⇒ 200 `{"ok":true,"queued":false,"message":"Evento validado; nenhuma implantação necessária."}`.
- Registra evento em `events/<slug>/forgejo-<unix>.json` e até 100 entradas de
  `activity` no documento do projeto.

O worker de deploy chama `POST /komodo/project/ensure`, `POST /komodo/stack/pull`,
`POST /komodo/stack/deploy` e consulta `/komodo/project/status` a cada 5 s por
até 420 s, gravando `automation-<unix>.json` e os campos
`last_forgejo_automation_*`.

### `POST /webhook/komodo/{slug}`

Token por projeto em `?token=` ou `X-CloudIF-Komodo-Token`, comparado em tempo
constante com `komodo_webhook_token`. 404 `project_not_found`; 403
`invalid_project_token`; 200 `{"ok":true,"message":"Evento Komodo recebido."}`.

## 10. Endpoints aditivos (não existem no Python)

| Rota | Uso |
|---|---|
| `GET /healthz` | liveness sem dependência: `{"ok":true,"service","version","uptime_seconds"}` |
| `GET /readyz` | escrita no diretório de estado: 200 ou 503 `{"ok":false,"checks":{"state_dir":"…"}}` |
| `GET /metrics` | Prometheus text/plain |
| `GET /proposals`, `GET /proposal` | alias de `/project/proposals`, `/project/proposal` |
| `POST /proposal/*` | alias de `/project/proposal/*` |
| `POST /release/prepare`, `/release/finalize` | alias de `/project/release/*` |

Aliases foram adicionados porque o pedido de migração nomeia as famílias
`/proposal/*` e `/release/*`; o Python só expõe o prefixo `/project/`. São
**aditivos**: nenhuma rota original mudou de lugar.

## 11. Diferenças declaradas

| # | Diferença | Motivo |
|---|---|---|
| D1 | Ordem das chaves JSON | Go ordena mapas; o Python preserva inserção. Semântica idêntica. |
| D2 | `detail.data` de erros tipados do Forgejo/Komodo vem `{}` em vez do corpo do upstream | os clientes tipados não ecoam o corpo; `ok`/`status`/`error` são preservados. |
| D3 | `POST /forgejo/ensure-repo|ensure-webhook|komodo/*` sem `project_slug`: 200 `ok:false` | o Python levantava `KeyError` e devolvia 500 sem JSON. |
| D4 | Migração com falha de leitura por arquivo: 422 `migration_bundle_failed` | o Python emitia migração vazia silenciosamente (risco de release incompleta). |
| D5 | Escrita de arquivo >1 MiB no change set usa só a Contents API | o Python caía para `git clone/commit/push`; o Go não usa git CLI (ADR §10.3). |
| D6 | Mapeamento owner/repo inválido em propostas: 409 `invalid_repo_mapping` | o Python levantava `ValueError` (500). |
| D7 | Corpo JSON não-objeto: 400 `invalid_json` | o Python chamava `.get` em lista e caía em 500. |
| D8 | Limites de corpo e de fila de push | endurecimento; o Python não tinha limite de corpo nem de threads. |
| D9 | Push com fila cheia: 202 `queued:false` | o Python sempre dizia `queued:true`; o Go limita a 4 deploys simultâneos. |
| D10 | Escrita de estado atômica e serializada por slug | evita JSON truncado em crash; formato idêntico. |
| D11 | `PUT/DELETE/...`: 501 com corpo JSON | o Python responde 501 com HTML. |
| D12 | Webhook Komodo grava cabeçalhos como mapa simples | o Python gravava `dict(self.headers)`; nenhum consumidor lê esse arquivo. |
| D13 | `GET /auth/debug` removido | expunha fingerprint (len + sha256) do token; não há chamador no código. |
| D14 | Retry em GET do Forgejo (2 tentativas, 429/5xx/transporte) | exigência do ADR; só leituras, sem risco de efeito duplicado. |
| D15 | Remoção de colaborador aceita 200/204/404 (não 422) | o Python aceitava 422 apenas se o corpo dissesse "user does not exist"; o cliente tipado não ecoa o corpo, então o Go é conservador. |
| D16 | `/project/rollback` inclui `komodo.error` quando a chamada falha | o Python devolvia `{"status":0,"error":...}` em `komodo.response`; o Go separa status/response/error. |
| D17 | Ledger FileOps em JSONL append-only (`FORJA_FILEOPS_DIR/<slug>.jsonl`) em vez de `fileops.db` | ADR §10.3 proíbe SQLite novo e o módulo é stdlib-only. `id` continua crescente por projeto; `scripts/import-fileops.py` importa o histórico antigo preservando IDs. Conteúdo em base64 com flag de presença (o TEXT do Python não distinguia NULL de vazio em binário). |
| D18 | Rollback/debug resolvem `owner`/`repo` pelo documento do projeto, com fallback `FORGEJO_OWNER`/`cloudif-<slug>` | o Python fixava `FORGEJO_OWNER` + `cloudif-<slug>` no rollback e em `/project/file/debug`; projetos em namespace pessoal eram escritos no repositório errado. No caso default o resultado é idêntico. |
| D19 | `repo_url` do webhook `file_event` deriva de `FORGEJO_URL` (fallback `https://cloudiff.duckdns.org/git`) | o Python tinha a URL fixa no payload; com `FORGEJO_URL` configurado o valor é o mesmo. |
| D20 | Validação mais estrita em `/project/file/*`: `branch` validado (caracteres de controle/espaço/`..`/`-` inicial ⇒ 400), `content_b64` decodificado com base64 estrito (⇒ 400 `content_b64 inválido`), `target_event_id` não inteiro ⇒ 400 `invalid_target_event_id` | o Python aceitava qualquer string de branch, ignorava lixo no base64 e levantava exceção (500 sem JSON) em `int()` inválido. |
| D21 | Sem fallback git CLI no commit/rollback de arquivo | igual a D5: o fallback v119 não é reproduzido; recusa do Forgejo é 502 `erro_lendo_arquivo`/`fileops` com `forgejo_status`. |
| D22 | `/project/file/debug` não ecoa `data` do Forgejo nem traceback; inclui `implementation:"go"` e `functions.git_fallback=false` | o Python colocava `dict(current)` em `current_file`, incluindo o conteúdo base64 completo do arquivo dentro de `data`, e devolvia tracebacks. |
| D23 | `/project/import-bundle`: 503 `git_unavailable` sem binário git e 503 `git_auth_unavailable` se `FORGEJO_URL`/`FORGEJO_TOKEN` não servem para o helper HTTPS | o Python falhava com 500 `source_import_internal_error` (exceção capturada) ou 500 `git_auth_unavailable` implícito. |
| D24 | Adaptador REST do Authentik (`FORJA_IDENTITY_MODE=rest`) | `search` delega a semântica ao filtro do Authentik (pode ser superconjunto de username/name/email); grupos vêm de `groups_obj` ou de resolução de UUID com cache de 60 s. Provisionamento de usuário no Forgejo continua via `docker exec`. Equivalência só comprovável no lab (BLOCKED-HOST). |
| D25 | Campos aditivos de idempotência: `idempotency_key` e `expected_before_sha256` no commit; replay de `target_event_id` explícito no rollback | ausentes ⇒ comportamento legado. Replay devolve 200 com `idempotent:true`; chave reutilizada com outro payload ⇒ 409 `idempotency_key_reused`; `expected_before_sha256` divergente ⇒ 409 `hash_mismatch`. |
| D26 | Corpo JSON de `/project/file/commit` aceita até `FORJA_ARTIFACT_MAX_BYTES` (64 MiB) | o Python não tinha limite; 1 MiB rejeitaria arquivos que o Python aceitava. |
| D27 | `FORJA_FILEOPS_DIR` e `FORJA_IMPORT_MAX_BYTES` são novas variáveis; defaults derivam de `FORJA_STATE_DIR` e 256 MiB | precisam existir no cutover; ver CUTOVER.md. |

## 12. Rotas de arquivo e importação de bundle (v118–v122, migradas)

Estas rotas existiam no Python e respondiam 404 no Go até esta entrega. Agora
estão implementadas com o mesmo caminho, autenticação, códigos e chaves. A
única rota legada ainda ausente é `GET/POST /auth/debug`, removida por
segurança (D13).

### `GET /project/file/history?project_slug=<slug>&path=<path>`

Lê o ledger de eventos de arquivo. `slug` é aceito como alias de
`project_slug` e normalizado como `_v118_slug` (não rejeitado: `../bad` vira
`bad`); slug que normaliza para vazio ⇒ 400
`{"ok":false,"error":"project_slug inválido"}`.

```json
{
  "ok": true,
  "project_slug": "projeto-a",
  "path": "site/index.html",
  "events": [{
    "id": 12, "ts": "2026-12-13T23:40:07Z", "project_slug": "projeto-a",
    "repo": "cloudif-projeto-a", "branch": "main", "path": "site/index.html",
    "action": "update", "status": "committed", "commit_sha": "…",
    "before_sha256": "…", "after_sha256": "…",
    "message": "CloudIF: update site/index.html", "source": "portal"
  }]
}
```

- Com `path`: últimas 50 linhas daquele caminho; sem `path`: últimas 100.
- Ordem decrescente de `id` (mais recente primeiro).
- `before_content`/`after_content` **nunca** aparecem na resposta.
- 500 `fileops_unavailable` se o ledger não puder ser lido.

O ledger é `FORJA_FILEOPS_DIR/<slug>.jsonl` (append-only, `id` crescente por
projeto). Uma linha truncada por crash é ignorada na leitura; se não terminar
em `\n`, o próximo `Append` grava um separador antes do novo evento para não
concatenar os dois (o fragmento antigo permanece no arquivo, sem reescrita).
Substitui `fileops.db` (SQLite) por decisão do ADR §10.3; a migração do
histórico antigo é `scripts/import-fileops.py` (D17).

### `POST /project/file/commit`

```json
{ "project_slug": "projeto-a", "owner": "cloudif", "repo_owner": "cloudif",
  "repo": "cloudif-projeto-a", "repo_path": "cloudif/cloudif-projeto-a",
  "path": "site/index.html", "branch": "main",
  "message": "CloudIF: reconciliar estrutura", "source": "project-source-reconcile",
  "content_b64": "…" }
```

- `content_b64` tem precedência sobre `content` (texto puro).
- `owner` ausente depois de `repo_path` ⇒ 422
  `{"ok":false,"error":"repo_owner_required","project_slug":…}`.
- Leitura do arquivo atual falhou (transporte ou status ≠ 200/404) ⇒ 502
  `erro_lendo_arquivo` com `detail`.
- Arquivo novo ⇒ `POST /contents/{path}`; existente ⇒ `PUT` com o blob `sha`
  atual; `POST` recusado com 409/422 ⇒ relê o `sha` e faz `PUT` (v120).
- 200 quando o Forgejo aceita (200/201), 502 quando recusa; nos dois casos o
  evento é registrado (`committed`/`failed`) e a resposta tem:

```json
{ "ok": true, "project_slug": "projeto-a", "owner": "cloudif", "repo": "cloudif-projeto-a",
  "repo_path": "cloudif/cloudif-projeto-a", "path": "site/index.html", "branch": "main",
  "event_id": 12, "commit_sha": "…", "forgejo_status": 201,
  "komodo_trigger": {"ok": true, "executed": true, "status": 200, "response": {…}} }
```

- Em sucesso chama `KOMODO_WEBHOOK_URL` com
  `{"project_slug","slug","repo":"owner/repo","repo_url","branch","source":"forja-agent-fileops-v118","file_event":{"path","commit_sha","action":"commit"}}`;
  sem `KOMODO_WEBHOOK_URL` ⇒ `{"ok":true,"executed":false,"message":"KOMODO_WEBHOOK_URL não configurado."}`.
- 503 `fileops_unavailable` se o evento não puder ser gravado.

Campos **aditivos** (D25, opcionais; ausentes = comportamento legado):

| Campo | Efeito |
|---|---|
| `idempotency_key` | replay com mesmo payload ⇒ 200 com `idempotent:true` e sem novo commit; mesma chave com payload diferente ⇒ 409 `idempotency_key_reused` (+ `event_id`) |
| `expected_before_sha256` | exige que o sha256 do conteúdo remoto seja exatamente esse (`""` = arquivo deve não existir); divergência ⇒ 409 `hash_mismatch` (+ `actual_sha256`) |

### `POST /project/file/rollback`

```json
{ "project_slug": "projeto-a", "path": "site/index.html", "branch": "main",
  "target_event_id": 12, "message": "opcional", "source": "portal" }
```

- Sem `target_event_id`: usa o evento mais recente com status
  `committed`/`rolled_back` (eventos `failed` são ignorados, v119).
- 404 `histórico válido não encontrado` (+ `message`) quando não há alvo.
- Alvo com `before_content` ausente ⇒ `DELETE` do arquivo (400
  `arquivo atual ausente; nada para remover` se ele já não existe).
- Alvo com `before_content` ⇒ `PUT` (ou `POST` se o arquivo não existe mais)
  com o conteúdo anterior.
- 200/502 com:

```json
{ "ok": true, "project_slug": "projeto-a", "repo": "cloudif-projeto-a",
  "path": "site/index.html", "branch": "main",
  "rollback_event_id": 13, "target_event_id": 12, "commit_sha": "…",
  "forgejo_status": 200, "komodo_trigger": {…} }
```

- Dispara o mesmo webhook Komodo com `file_event.action="rollback"`.
- Replay idempotente: repetir o mesmo `target_event_id` depois de um rollback
  concluído devolve 200 com `idempotent:true` e não cria commit (D25).
- 400 `invalid_target_event_id` para valor não inteiro.
- `owner`/`repo` vêm do documento do projeto (`forgejo.owner/repo`,
  `forgejo_owner`, `owner_user`), com fallback `FORGEJO_OWNER` e
  `cloudif-<slug>` (D18).

### `GET /project/file/debug?project_slug=&path=&branch=`

Diagnóstico interno. Mantém as chaves do Python e **não** devolve conteúdo nem
traceback (D22).

```json
{ "ok": true, "project_slug": "projeto-a", "path": "site/index.html", "branch": "main",
  "owner": "cloudif", "repo": "cloudif-projeto-a", "implementation": "go",
  "functions": {"put_file": true, "contents_url": true, "git_fallback": false, "file_commit": true},
  "current_file": {"exists": true, "status": 200, "sha": "…",
                   "content": "***OMITIDO***", "content_preview": "primeiros 300 caracteres"},
  "recent_events": [{"id": 12, "…": "…", "raw_response_preview": "até 1200 caracteres"}] }
```

`current_file`/`recent_events` só aparecem quando `project_slug` e `path` são
informados. `current_file_error`/`events_error` substituem o erro quando a
leitura falha.

### `POST /project/import-bundle`

Corpo cru = Git bundle. Cabeçalhos obrigatórios (mesmos nomes do Python):

| Cabeçalho | Regra |
|---|---|
| `X-CloudIF-Project-Slug` | normalizado e validado por `^[a-z0-9][a-z0-9._-]{1,62}$` |
| `X-CloudIF-Source-Repository` | `^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$` |
| `X-CloudIF-Source-Branch` | `^[A-Za-z0-9._/-]{1,120}$`, sem `..`, sem `/` nas pontas (default `main`) |
| `X-CloudIF-Source-Commit` | 40 hex minúsculo |
| `X-CloudIF-Source-SHA256` | 64 hex minúsculo; precisa bater com o corpo |
| `Content-Length` | 1 B–`FORJA_IMPORT_MAX_BYTES` |

Sequência: valida cabeçalhos → projeto existe → repo do projeto responde 200 →
grava o corpo em arquivo temporário calculando sha256 → `git init --bare` →
`git bundle verify` → `git clone --branch` → `git rev-parse HEAD` (precisa ser
`X-CloudIF-Source-Commit`) → `git ls-remote` do alvo → se o head já é o commit
de origem, 200 idempotente → senão cria branch de backup
`cloudif-import-backup-<commit[:12]>`, aponta o default branch para ela, apaga a
branch alvo, faz push do novo HEAD, restaura o default branch e verifica o
`ls-remote` final.

```json
{ "ok": true, "project_slug": "projeto-a", "source_repository": "origem/repo",
  "source_branch": "main", "source_commit": "…", "target_repo": "cloudif/cloudif-projeto-a",
  "target_before_commit": "…", "target_commit": "…", "idempotent": false,
  "bundle_sha256": "…", "bundle_size": 12345,
  "message": "Git bundle importado no Forgejo com HEAD verificado." }
```

Erros: 400 `invalid_project_slug` | `invalid_source_repository` |
`invalid_source_branch` | `invalid_source_commit` | `invalid_source_sha256`;
413 `invalid_bundle_size` (+ `max_bytes`); 404 `project_not_found`; 409
`target_repository_not_resolved` | `target_repository_not_ready` (+ `status`);
422 `upload_truncated` | `bundle_sha256_mismatch` | `invalid_git_bundle` |
`bundle_clone_failed` | `source_commit_mismatch` (+ `bundle_head`); 502
`target_head_lookup_failed` | `target_backup_fetch_failed` |
`target_backup_ref_failed` | `target_backup_push_failed` |
`target_default_branch_switch_failed` | `target_branch_delete_failed` |
`target_import_push_failed` | `target_default_branch_restore_failed` |
`target_commit_verification_failed`; 503 `git_unavailable` |
`git_auth_unavailable`; 500 `bundle_verify_repository_init_failed` |
`source_import_internal_error`.

Sucesso grava `source_repository`, `source_branch`, `source_commit`,
`source_imported_at` no documento do projeto e um evento
`events/<slug>/source-import-<unix>.json`.

### Autenticação das rotas de arquivo

Todas passam pelo mesmo gate das demais `/project/*`: allowlist de cliente e
`X-CloudIF-Token`/`Bearer`, 403 `invalid_token` antes de qualquer validação.
`HEAD` fora de `/health*` continua 404 e verbos não suportados continuam 501.

## 13. Idempotência

- `POST /project/ensure`, `/forgejo/*`, `/komodo/*`: idempotentes por consulta
  antes de criar (repo, hook e token são reaproveitados).
- `artifact/stage`: mesma chave + mesmo conteúdo ⇒ 200 `idempotent:true`;
  mesma chave + conteúdo diferente ⇒ 409.
- `change-set/create`: branch `cloudif-proposal-<digest[:20]>` + PR existente ⇒
  200 `idempotent:true`; branch sem PR ⇒ 409.
- `release/prepare`: release existente para a tag ⇒ 200 `existing:true`.
- `proposal/action` e `merge`: replay de merge já concluído ⇒ 200
  `already_merged:true`.
- `file/commit`: com `idempotency_key`, replay do mesmo payload ⇒ 200
  `idempotent:true` sem novo commit nem novo evento; payload diferente com a
  mesma chave ⇒ 409 `idempotency_key_reused`; tentativa anterior `failed` com
  a mesma chave/payload é reexecutada (não é replay de falha).
- `file/rollback`: replay com o mesmo `target_event_id` explícito depois de um
  rollback `rolled_back` ⇒ 200 `idempotent:true` sem novo commit.
- `import-bundle`: head do alvo já igual ao `X-CloudIF-Source-Commit` ⇒ 200
  `idempotent:true`, sem push nem branch de backup; o documento do projeto é
  atualizado do mesmo jeito.
- Ledger FileOps: `id` é atribuído sob lock por projeto e nunca reutilizado;
  uma linha truncada por crash é ignorada na leitura e não é reescrita.
