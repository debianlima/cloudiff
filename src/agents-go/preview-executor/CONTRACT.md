# CONTRACT — preview-executor

Contrato de fio do `preview-executor` Go. Fonte de comparação:
`cloudif-preview-executor.py` (64 linhas, host Forja, porta 18215), relatórios
`forja-code.md` §2/§4.3/§10 e `forja-rea.md` §10 e o ADR-0001.

Status: **contrato congelado para shadow**. Nenhuma rota existente muda de
nome, código ou chave JSON. Superfícies novas e diferenças estão marcadas
como `DR-n` e resumidas no fim.

## 1. Identidade e transporte

| Item | Valor |
|---|---|
| Serviço | `preview-executor` |
| Porta / bind legado | `10.62.91.2:18215` |
| Rede dos containers | `cloudif-publications` |
| Auth | `Authorization: Bearer <token>` de env |
| Comparação do token | tempo constante (`subtle.ConstantTimeCompare`) |
| Token vazio | todas as rotas protegidas respondem 401 (como no Python) |
| Body máximo | 64 KiB por default (`CLOUDIFF_PREVIEW_EXECUTOR_MAX_BODY_BYTES`) |

Toda resposta JSON usa exatamente:

```
Content-Type: application/json
Cache-Control: no-store
X-Content-Type-Options: nosniff
Content-Length: <n>
```

O corpo é JSON compacto, sem newline final (equivalente a
`json.dumps(..., separators=(',',':'))`).

## 2. Rotas

### 2.1 `GET /health` (sem auth) — legado

```json
{"ok":true,"service":"preview-executor","mode":"immutable-artifact","listen_port":8080,"secrets_exposed":false}
```

`listen_port: 8080` é o valor **literal** do Python (porta interna do
container), não a porta de escuta 18215. Preservado para não quebrar leitores
existentes.

### 2.2 `GET /healthz` (sem auth) — novo

```json
{"ok":true,"service":"preview-executor","version":"0.1.0"}
```

Liveness puro: não consulta Docker, estado ou rede.

### 2.3 `GET /readyz` (sem auth) — novo

Sucesso (200):

```json
{"ok":true,"checks":{"docker":"ok"}}
```

Falha (503):

```json
{"ok":false,"dep":"docker","error":"docker_unreachable"}
```

O `error` é sempre o identificador fixo `docker_unreachable`; detalhes do
socket não vazam para o cliente.

### 2.4 `GET /metrics` (sem auth) — novo

Prometheus text exposition (`text/plain; version=0.0.4; charset=utf-8`).
Métricas:

| Métrica | Tipo | Labels |
|---|---|---|
| `cloudiff_preview_executor_requests_total` | counter | `route`, `code` |
| `cloudiff_preview_executor_request_duration_seconds` | histogram | — |
| `cloudiff_preview_executor_inflight` | gauge | — |
| `cloudiff_preview_executor_previews` | gauge | `status=active\|removed` |
| `cloudiff_preview_executor_idempotent_replays_total` | counter | — |
| `cloudiff_preview_executor_docker_ops_total` | counter | `op`, `result` |
| `cloudiff_jobs_total` | counter | `role="preview"`, `result` |
| `cloudiff_preview_executor_info` | gauge | `version`, `go_version` |
| `cloudiff_preview_executor_uptime_seconds` | gauge | — |

`route` é o padrão do roteador (`GET /health`, `POST /v1/previews`, …), nunca
o caminho cru. Cardinalidade limitada por desenho.

### 2.5 `GET /v1/previews/{id}` (auth)

- `id` deve casar `^prv_[0-9a-f]{20}$`; fora disso → 404 `not_found`.
- Registro inexistente → 404 `preview_not_found`.
- Sucesso → 200:

```json
{"ok":true,"preview":{
  "id":"prv_0123456789abcdef0123",
  "project_slug":"atalhos-cloudif-iff1860746",
  "container_name":"cloudif-prv-0123456789abcdef0123",
  "url":"https://cloudiff.duckdns.org/preview/prv_0123456789abcdef0123/",
  "created_at":1700000000,
  "expires_at":1700003600,
  "status":"active",
  "site_digest":"<64 hex>",
  "artifact_image_id":"sha256:<64 hex>",
  "immutable_source_digest":"<64 hex>",
  "source_commit":"<40–64 hex ou \"\">",
  "container_running":true,
  "secrets_exposed":false
}}
```

`source_commit` é aditivo (DR-11). `container_running` vem de
`GET /containers/{name}/json` (`State.Running`); falha de inspeção vira
`false` com log, nunca erro de resposta.

Se `source_commit` não for vazio, a resposta inclui
`X-CloudIFF-Source-Commit: <commit>`.

### 2.6 `POST /v1/previews` (auth)

Request:

```json
{
  "preview_id":"prv_0123456789abcdef0123",
  "project_slug":"atalhos-cloudif-iff1860746",
  "ttl_seconds":3600,
  "artifact_image_id":"sha256:<64 hex>",
  "immutable_source_digest":"<64 hex>",
  "source_commit":"<40–64 hex, opcional>"
}
```

Regras (na ordem do Python):

1. `preview_id` casa `^prv_[0-9a-f]{20}$` → senão `invalid_preview_id`.
2. `project_slug` na allowlist (default: os 3 slugs de `PROJECTS`) → senão
   `project_not_allowed`.
3. `ttl_seconds` default 3600 quando ausente/null/0; aceita número ou string
   numérica; faixa **300–86400** → senão `ttl_not_allowed`
   (`invalid_ttl` quando não é numérico).
4. `immutable_source_digest` casa `^[0-9a-f]{64}$` → senão
   `invalid_immutable_source_digest`.
5. `artifact_image_id` casa `^sha256:[0-9a-f]{64}$` → senão
   `invalid_artifact_image_id`.
6. Prova de imagem via `GET /images/{id}/json`: `Config.User` é rootless
   quando o segmento antes de `:` não é `""`, `0` ou `root`. Erros:
   `artifact_image_not_found` (404 do Docker) e `artifact_image_not_rootless`.
7. Registro existente com mesmo `artifact_image_id` e
   `immutable_source_digest` → replay idempotente (201). Qualquer divergência
   → `preview_artifact_mismatch` (400).
8. Caminho novo: verifica a rede (`network_not_found` se ausente), remove
   container homônimo, cria e inicia o container.

**D3 (fechado):** corpo vazio, só whitespace ou `null` no create é
interpretado como o objeto vazio `{}` — comportamento literal do Python — e a
primeira regra responde `invalid_preview_id`. `invalid_json` fica reservado a
JSON sintaticamente inválido ou a um valor que não é objeto (array, string,
número, booleano). `TestCreateInvalidInputs` fixa esse caso.

Criação (201):

```json
{"ok":true,"idempotent":false,
 "preview_id":"prv_0123456789abcdef0123",
 "url":"https://cloudiff.duckdns.org/preview/prv_0123456789abcdef0123/",
 "status":"active","expires_at":1700003600,
 "site_digest":"<64 hex>",
 "artifact_image_id":"sha256:<64 hex>",
 "immutable_source_digest":"<64 hex>",
 "image_user":"65532:65532",
 "published_ports":[],"network":"cloudif-publications",
 "secrets_exposed":false}
```

Replay (também **201**, subconjunto exato do Python):

```json
{"ok":true,"idempotent":true,
 "preview_id":"prv_0123456789abcdef0123",
 "url":"https://cloudiff.duckdns.org/preview/prv_0123456789abcdef0123/",
 "status":"active","expires_at":1700003600,
 "artifact_image_id":"sha256:<64 hex>",
 "immutable_source_digest":"<64 hex>",
 "secrets_exposed":false}
```

`published_ports` é sempre `[]` (nunca `null`). `expires_at` é
`now + ttl_seconds` em segundos Unix.

### 2.7 `POST /v1/previews/{id}/remove` (auth)

O corpo é lido e validado como JSON (o Python fazia `json.loads` antes de
rotear; `{}` é o corpo normal do broker). Corpo inválido → `invalid_json`.

Registro existente (200):

```json
{"ok":true,"removed":true,"preview_id":"prv_0123456789abcdef0123","secrets_exposed":false}
```

Registro ausente (200):

```json
{"ok":true,"removed":false,"idempotent":true,"secrets_exposed":false}
```

Enquanto o registro existir, removê-lo de novo responde `removed:true` outra
vez — comportamento literal do Python.

### 2.8 Rotas desconhecidas

- GET/POST desconhecido: auth primeiro (401 sem token), JSON válido no POST,
  depois 404 `{"ok":false,"error":"not_found"}`.
- Métodos diferentes de GET/POST: 404 JSON `not_found` (o Python respondia
  501 HTML) — DR-10.

## 3. Contrato GitOps `X-CloudIFF-Source-Commit`

O header é o elo de proveniência entre o commit Git do deploy de preview e o
registro do executor. O gateway/portal o injeta e o
`cloudiff_preview_status` o verifica no `/health` público do preview.

| Regra | Comportamento |
|---|---|
| Nome | `X-CloudIFF-Source-Commit` (dois F), case-insensitive por HTTP |
| Valor | `trim` + lowercase; regex `^[a-f0-9]{40,64}$` |
| Ausente | válido; preview sem vínculo de commit (compatível com o broker legado) |
| Inválido | 400 `invalid_source_commit` |
| Fontes no create | header e campo `source_commit` do corpo; o header vence |
| Conflito header × corpo | 400 `source_commit_mismatch` |
| Registro existente com commit diferente | 409 `source_commit_mismatch` |
| Registro existente sem commit, request com commit | replay 201 e o commit é persistido |
| Resposta | header ecoado no 201 do create, no replay 201 (commit do request ou o já gravado) e no 200 do GET quando conhecido |
| Docker | label `org.cloudiff.source-commit` no container |
| Relação com digest | `immutable_source_digest` = SHA-256 da fonte imutável; commit = proveniência Git. Ambos são independentes e ficam gravados lado a lado |

**D4 (fechado):** quando o retry chega sem o header e o registro já tem
`source_commit`, o 201 do replay ecoa `existing.SourceCommit` em
`X-CloudIFF-Source-Commit`. O corpo permanece o subconjunto exato do Python
(não ganha o campo `source_commit`). Coberto por
`TestCreateReplayEchoesStoredCommit` e pelo teste de serviço
`TestSourceCommitBinding`.

O header **não** é exigido no create para não quebrar o
`preview-broker` atual, que não o envia. Quando presente, porém, é validado,
vinculado e devolvido — é esse o contrato GitOps do executor. A resposta
pública do preview (rota/health do app) continua responsabilidade do gateway e
do app; o executor garante que o commit associado está registrado e é
consultável.

## 4. Catálogo de erros

| Status | `error` | Quando |
|---:|---|---|
| 400 | `invalid_json` | JSON sintaticamente inválido, ou valor que não é objeto JSON no create (array/string/número/booleano); JSON inválido no remove. Corpo vazio/whitespace/`null` no create vira `{}` e responde `invalid_preview_id` (D3) |
| 400 | `invalid_preview_id` | `preview_id` fora do regex |
| 400 | `project_not_allowed` | slug fora da allowlist |
| 400 | `ttl_not_allowed` | TTL fora de 300–86400 |
| 400 | `invalid_ttl` | `ttl_seconds` não numérico (novo, DR-5) |
| 400 | `invalid_immutable_source_digest` | digest fora de `[0-9a-f]{64}` |
| 400 | `invalid_artifact_image_id` | imagem fora de `sha256:[0-9a-f]{64}` |
| 400 | `invalid_source_commit` | header/corpo fora de `[a-f0-9]{40,64}` |
| 400 | `source_commit_mismatch` | header ≠ corpo na mesma requisição |
| 400 | `artifact_image_not_found` | Docker 404 no image inspect |
| 400 | `artifact_image_not_rootless` | `Config.User` vazio/0/root |
| 400 | `preview_artifact_mismatch` | replay com imagem ou digest diferente |
| 400 | `network_not_found` | rede `cloudif-publications` ausente (DR-8) |
| 400 | `request_too_large` | corpo acima do limite (DR-13) |
| 401 | `unauthorized` | token ausente/errado ou não configurado |
| 404 | `not_found` | rota ou id malformado |
| 404 | `preview_not_found` | id válido sem registro |
| 409 | `source_commit_mismatch` | commit do request ≠ commit gravado |
| 500 | `container_create_failed` | create/start do Docker falhou |
| 500 | `state_error` | falha ao gravar estado após criar container (DR-7) |
| 500 | `internal_error` | falha inesperada de leitura/estado |
| 503 | `busy` + `Retry-After: 1` | semáforo de creates esgotado (DR-5) |
| 503 | `docker_unavailable` + `Retry-After: 1` | daemon inacessível (DR-6) |

## 5. Efeito Docker (equivalência de `docker run`)

O Python executava:

```
docker run -d --name cloudif-prv-<20hex> --network cloudif-publications \
  --read-only --user 65532:65532 \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777 \
  --memory 128m --pids-limit 128 --cap-drop ALL \
  --security-opt no-new-privileges <artifact_image_id>
```

O Go usa a Engine API (`POST /containers/create` + `/start`) com
`HostConfig` equivalente. A versão da API é **negociada** em `GET /version`
(sem prefixo) e o cliente usa a máxima anunciada pelo daemon, exigindo no
mínimo **1.43** e validando o `MinAPIVersion` do próprio daemon. Motivo: o
laboratório com Docker 29.10.1 mostrou que um cliente fixado em `v1.43` é
rejeitado (`client version 1.43 is too old. Minimum supported API version is
1.44`).

| Opção | Campo da API |
|---|---|
| `--network` | `HostConfig.NetworkMode` |
| `--read-only` | `HostConfig.ReadonlyRootfs=true` |
| `--user` | `Config.User="65532:65532"` |
| `--tmpfs` | `HostConfig.Tmpfs{"/tmp":"rw,noexec,nosuid,size=16m,mode=1777"}` |
| `--memory 128m` | `HostConfig.Memory=134217728` |
| `--pids-limit 128` | `HostConfig.PidsLimit=128` |
| `--cap-drop ALL` | `HostConfig.CapDrop=["ALL"]` |
| `--security-opt` | `HostConfig.SecurityOpt=["no-new-privileges"]` |
| restart default | `HostConfig.RestartPolicy={"Name":"no"}` |
| portas | nenhuma publicada |

Nenhum `subprocess`, nenhum shell, nenhum `docker compose`.

Labels aditivas (DR-3), para reconciliação e limpeza:

```
org.cloudiff.kind=preview
org.cloudiff.project=<slug>
org.cloudiff.preview-id=<prv_…>
org.cloudiff.artifact-image-id=sha256:…
org.cloudiff.immutable-source-digest=<64 hex>
org.cloudiff.source-commit=<40–64 hex>   # quando presente
```

Nomenclatura preservada: `cloudif-prv-<pid[4:]>`, URL
`<base>/preview/<id>/`.

## 6. Idempotência e estado

- Chave de idempotência: `preview_id`; o payload só é idempotente se
  `artifact_image_id` **e** `immutable_source_digest` coincidirem. Commit
  diferente → 409.
- O estado legado (`previews.sqlite3`) permanece intocado e é o rollback.
  O Go não abre SQLite: usa `Store` (memória por default; JSON atômico quando
  `CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE` é definido) e importa o export
  `sqlite3 -json` com `import-legacy`.
- O JSON é cache de identidade, nunca fonte de verdade da plataforma. A fonte
  de verdade continua sendo Docker (nome/labels/estado) + banco do portal.
- Operações por `preview_id` são serializadas por lock em processo; creates
  são limitados pelo semáforo global.

## 7. Invariantes preservados (testados)

1. `GET /health` com o corpo exato, incluindo `listen_port: 8080`.
2. `POST /v1/previews` responde **201** também no replay idempotente.
3. Corpo do replay é o subconjunto exato do Python (sem `site_digest`,
   `image_user`, `published_ports`, `network`).
4. `published_ports` é `[]`, `secrets_exposed` é `false` em toda resposta.
5. `remove` de registro existente → `removed:true`; ausente →
   `removed:false,idempotent:true`.
6. `GET /v1/previews/{id}` inclui todas as colunas legadas +
   `container_running` + `secrets_exposed`.
7. Regex de id, allowlist, TTL, digest, imagem e prova rootless.
8. Headers `Content-Type`, `Cache-Control`, `X-Content-Type-Options`,
   `Content-Length` em toda resposta JSON.
9. Ordem de auth: rotas desconhecidas GET/POST sem token → 401 antes de 404.
10. Token vazio → 401 em tudo que é protegido (serviço não fica aberto).

## 8. Diferenças documentadas (DR)

| ID | Diferença | Motivo / impacto |
|---|---|---|
| DR-1 | Sem SQLite novo; estado JSON opcional + import do legado | regra do workspace; rollback mantém o SQLite Python |
| DR-2 | Docker via Engine API, não CLI | `context`, timeout, sem parse de texto/subprocess |
| DR-3 | Labels `org.cloudiff.*` nos containers | reconciliação/limpeza; não muda nome nem fio |
| DR-4 | `/healthz`, `/readyz`, `/metrics` | exigência do ADR/README; aditivo |
| DR-5 | 503 `busy` + `Retry-After` e 400 `invalid_ttl` | backpressure explícita e erro distinto para TTL não numérico |
| DR-6 | 503 `docker_unavailable` para daemon inacessível | Python confundia com 404 de imagem/500 de create; broker trata qualquer não-2xx como falha |
| DR-7 | Falha de estado → JSON 500 `state_error`/`internal_error` | Python encerrava a conexão |
| DR-8 | Pré-checagem da rede → 400 `network_not_found` | requisito explícito dos testes de equivalência |
| DR-9 | `source_commit` aditivo no GET e header de resposta | contrato GitOps; leitores antigos ignoram chaves novas |
| DR-10 | Métodos não suportados → 404 JSON | Python respondia 501 HTML |
| DR-11 | Rollback best-effort do container em falha de create/estado | evita órfão; Python podia deixar container parado |
| DR-12 | Limite de corpo 64 KiB | proteção contra payload ilimitado |
| DR-13 | Engine API mínima 1.43, versão efetiva negociada em `/version` | Docker 29 rejeita `v1.43` fixo (mínimo 1.44); a negociação preserva o requisito de `PidsLimit`/`Tmpfs` e evita quebra em daemons novos |
| DR-14 | `Config.User` com espaço é normalizado (`trim`) | entrada robusta; regra rootless idêntica |
| DR-15 | `expires_at` do replay é o gravado, não recalculado | igual ao Python (lê a linha) |
| DR-16 | Roteamento compara `URL.Path`; query string é ignorada | Python comparava `self.path` literal (com `?…`); nenhuma chamada real usa query |
| DR-17 | `HEAD` em rotas GET responde como GET (sem corpo) | semântica padrão do `net/http`; Python respondia 501 |
| DR-18 | Replay 201 ecoa `X-CloudIFF-Source-Commit` do registro quando o request não o envia | fecha D4; header aditivo, corpo do replay continua o subconjunto exato do Python |

## 9. Testes de contrato (golden)

`internal/preview/http_test.go` cobre, com conjuntos de chaves exatos:

- `/health` (corpo e headers), `/healthz`, `/readyz` ok/503, `/metrics`;
- 401 em todas as rotas protegidas e ordem auth→404;
- create 201 (chaves completas, `published_ports:[]`, header GitOps);
- replay 201 (subconjunto exato) e replay sem header ecoando o commit gravado (D4);
- JSON inválido, TTL inválido, commit inválido, corpo grande, corpo vazio (D3);
- GET preview (chaves completas, `container_running`, `source_commit`);
- remove existente e idempotente;
- 503 `busy` com `Retry-After`.

`service_test.go` cobre a especificação do container Docker, raiz/não-root,
imagem ausente, rede ausente, falha de create, falha de estado, idempotência,
conflito de commit, TTLs-limite e saturação do semáforo.
