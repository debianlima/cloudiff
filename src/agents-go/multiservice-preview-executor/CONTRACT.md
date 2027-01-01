# CONTRACT — multiservice-preview-executor v1 (Go)

Status: **congelado para a migração**. Fonte de verdade do fio: código Python de
referência em
`E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/multiservice-preview-executor-current/cloudif-multiservice-preview-executor.py`
(362 linhas), confrontado com `forja-code.md` §2.3/§10 e as sondas de `forja-rea.md`
§10. Os brokers/portal **não mudam** nesta fase.

## 1. Transporte

- HTTP/1.1, corpo JSON compacto UTF-8 (`ensure_ascii=False`); respostas sem
  indentação e sem escape HTML.
- Headers em toda resposta JSON: `Content-Type: application/json`,
  `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`,
  `Server: CloudIFFPreviewExecutor/1`.
- `X-Request-Id`: ecoado do pedido quando presente (≤128 chars) ou gerado; vai
  no header de resposta e nos logs. Aditivo, sem efeito no contrato antigo.
- Autenticação: `Authorization: Bearer <CLOUDIF_PREVIEW_EXECUTOR_TOKEN>`,
  comparação em tempo constante. Token vazio ⇒ endpoints protegidos respondem
  sempre `401 unauthorized` (fail-closed).
- Exceções sem auth: `GET /health`, `GET /healthz`, `GET /readyz`, `GET /metrics`.
- Corpo máximo: **2 MiB (2 097 152 bytes)** por requisição e por resposta de
  upstream; excedente ⇒ `413 request_too_large` (entrada) ou
  `502 preview_response_too_large` (saída).
- Todo ID é validado por regex antes de qualquer efeito.

## 2. Endpoints legados

| Método | Rota | Sucesso | Observação |
|---|---|---|---|
| GET | `/health` | 200 | sem auth; contagem por status |
| POST | `/v1/previews` | 201 | cria; replay idempotente também 201 |
| GET | `/v1/previews/{preview_id}` | 200 | status + reconciliação |
| DELETE | `/v1/previews/{preview_id}` | 200 | status terminal `deleted` |
| GET/HEAD | `/v1/proxy/{preview_id}[/subpath]` | status do upstream | query preservada |
| POST/PUT/PATCH/DELETE | `/v1/proxy/{preview_id}[/subpath]` | status do upstream | corpo repassado (≤2 MiB) |
| POST | `/v1/workspace-bridges` | 201 | ponte W1 do preview; replay idempotente também 201 (§2.1) |

Rotas desconhecidas (inclusive método não suportado em rota existente):
`404 {"ok":false,"error":{"code":"not_found",...}}`. Auth é verificada antes do
roteamento: qualquer rota protegida sem token ⇒ 401, mesmo que não exista.

### 2.1 `POST /v1/workspace-bridges` (ponte pública W)

Portada do release do host (u47, `ensure_workspace_bridge`). Bearer obrigatório;
corpo máximo 2 MiB. O payload é um objeto com **exatamente** estas quatro chaves
(chave ausente ou extra ⇒ 400 `invalid_workspace_bridge_request`):

| Campo | Tipo | Regra |
|---|---|---|
| `preview_id` | string | `pv_<24 hex>` de um preview `running` do mesmo projeto |
| `project_slug` | string | slug do preview; normalizado para minúsculas |
| `public_number` | inteiro | 1..999999999 |
| `workspace_number` | inteiro | 1..999999 |

Efeito: renderiza `nginx.conf` a partir dos `services`/`routes` persistidos e
garante o container `cloudif-p<public>-w<workspace>-preview-web` com a imagem
`nginx@sha256:65645c…` (o digest é aceito no `Id` local ou em `RepoDigests`),
usuário `101:101`, root somente leitura, `/tmp` em tmpfs, `cap-drop ALL` +
`cap-add NET_BIND_SERVICE`, `no-new-privileges`, 128 pids, 128 MiB, 0.25 CPU,
`unless-stopped`, `nginx.conf` montado read-only e **nenhuma porta publicada**.
O container entra em `cloudif-publications` e na rede interna do preview; ao
assumir um W que servia outro preview, as redes `cloudif-pv-*` antigas são
desconectadas. `preview.json` no diretório da ponte guarda o último
`preview_id` servido. A ponte não tem TTL próprio (o TTL é o do preview) e o
`DELETE /v1/previews/{id}` desconecta as pontes da rede interna antes de
removê-la.

Resposta 201 (criação e replay):

```json
{"ok":true,"bridge":"cloudif-p1026-w1-preview-web","preview_id":"pv_...","previous_preview_id":"","project_slug":"project-a","public_number":1026,"workspace_number":1,"published_ports":[],"read_only":true,"user":"101:101","capabilities":["NET_BIND_SERVICE"],"idempotent":false,"secretValuesIncluded":false}
```

`idempotent=true` somente quando o `preview.json` já apontava para o mesmo
`preview_id`; `previous_preview_id` é o preview anterior do W. Erros: 400
`invalid_workspace_bridge_request` / `invalid_workspace_bridge_number`; 404
`preview_not_found`; 409 `workspace_bridge_preview_mismatch`,
`workspace_bridge_image_mismatch`, `workspace_bridge_conflict`,
`workspace_bridge_contract_invalid`, `workspace_bridge_route_invalid`,
`workspace_bridge_reload_failed`, `workspace_bridge_health_failed`; 502
`docker_operation_failed`.

Desvio do u47: um `public_number`/`workspace_number` não numérico responde 400
`invalid_workspace_bridge_request`; o Python deixava o `ValueError` virar 500.

## 3. Payload de `POST /v1/previews`

Objeto JSON. Campos desconhecidos são ignorados (comportamento legado).

| Campo | Tipo | Regra |
|---|---|---|
| `preview_id` | string | `^pv_[a-f0-9]{24}$` |
| `project_slug` | string | `^[a-z0-9][a-z0-9-]{0,62}$` |
| `build_job_id` | string | `^build_[a-f0-9]{24}$` |
| `plan_digest` | string | `^[a-f0-9]{64}$` (normalizado para minúsculas) |
| `config_revision` | inteiro | `>= 1` (aceita string numérica) |
| `archive_sha256` | string | `^[a-f0-9]{64}$` (normalizado para minúsculas) |
| `applications` | array | `1..16` itens |
| `routes` | array | ≥1, prefixos únicos, raiz `/` obrigatória |
| `ttl_seconds` | inteiro | `300..7200` (aceita string numérica) |

Campos obrigatórios ausentes ⇒ `400 required_field_missing` com
`detail.missing` ordenado.

### 3.1 `applications[]`

| Campo | Tipo | Regra |
|---|---|---|
| `service` | string | `^[a-z][a-z0-9-]{0,31}$`, único |
| `image_id` | string | `^sha256:[a-f0-9]{64}$` |
| `application_digest` | string | `^[a-f0-9]{64}$` |
| `port` | inteiro | `1024..65535` |
| `healthcheck` | string | caminho iniciado por `/`, sem `..`, ≤256; default `/` |

### 3.2 `routes[]`

| Campo | Tipo | Regra |
|---|---|---|
| `pathPrefix` | string | começa com `/`, sem `//`, sem `..`, ≤128; trailing `/` removido (exceto raiz) |
| `service` | string | deve existir em `applications[]` |
| `stripPrefix` | bool | default `false` |

Após validação as rotas são ordenadas por comprimento de prefixo (desc). O proxy
escolhe o **maior prefixo** que casa; com `stripPrefix`, o prefixo é removido do
caminho antes do upstream (vazio vira `/`).

### 3.3 Labels obrigatórias na imagem

Inspecionadas via Docker; qualquer divergência ⇒ `409 image_label_mismatch` antes
de criar rede/containers:

| Label | Valor esperado |
|---|---|
| `org.cloudiff.kind` | `application` |
| `org.cloudiff.project` | `project_slug` |
| `org.cloudiff.service` | `service` |
| `org.cloudiff.config-revision` | `config_revision` (decimal) |
| `org.cloudiff.archive-sha256` | `archive_sha256` |
| `org.cloudiff.application-digest` | `application_digest` |

`Config.User` vazio, `0`, `root` ou `0:0` ⇒ `409 image_user_policy_failed`.

## 4. Respostas

### 4.1 Criação (201)

```json
{
  "ok": true,
  "preview_id": "pv_0123456789abcdef01234567",
  "project_slug": "project-a",
  "build_job_id": "build_222222222222222222222222",
  "status": "running",
  "services": [
    {
      "service": "web",
      "image_id": "sha256:...",
      "application_digest": "...",
      "port": 8080,
      "healthcheck": "/",
      "container_name": "cloudif-pv-0123456789abcdef01234567-web",
      "container_id": "..."
    }
  ],
  "routes": [{"pathPrefix": "/", "service": "web", "stripPrefix": false}],
  "health": {"web": {"ok": true, "status": 200, "path": "/"}},
  "created_at": 1760000000,
  "expires_at": 1760000900,
  "ttl_seconds": 900,
  "network_internal": true,
  "ports_loopback_only": true,
  "read_only": true,
  "capabilities_dropped": true,
  "secrets_included": false,
  "idempotent": false
}
```

Nunca aparecem `host_port` nem `image_validation` (campos internos do estado).

### 4.2 Status (200)

Inclui `plan_digest`, `config_revision`, `archive_sha256`, `error` (objeto vazio
em preview saudável) e `updated_at`; não inclui `ttl_seconds` nem
`read_only`/`capabilities_dropped`/`idempotent`. Preview em `running` é
reconciliado contra containers **em execução**: se algum sumiu/parou, passa a
`failed` com `error.code=preview_container_missing` (persistido).

### 4.3 Remoção (200)

```json
{"ok":true,"preview_id":"pv_...","status":"deleted","containersRemoved":2,"networkRemoved":true,"deleted_at":1760000000}
```

TTL vencido remove com `status:"expired"`. Remover preview inexistente ⇒
`404 preview_not_found`. `containersRemoved` conta apenas remoções concluídas
(um `rm` recusado pelo Engine não entra na conta). Remover um preview já terminal
devolve `200` com o `status` terminal pedido, sem novo efeito.

### 4.4 Health (200)

```json
{"ok":true,"service":"cloudif-multiservice-preview-executor","previews":{"running":1},"networkInternal":true,"portsLoopbackOnly":true,"ttlCleanup":true}
```

### 4.5 Idempotência e conflito

- Mesmo `preview_id` + mesmo `plan_digest` + status `running` ⇒ devolve o status
  atual com `"idempotent": true`, HTTP **201**, sem novo efeito.
- Qualquer outro caso com o mesmo `preview_id` (plano diferente, status
  `failed`/`deleted`/`expired`) ⇒ `409 preview_id_conflict`.
- A linha `failed` é persistida antes da resposta de erro e permanece terminal
  para aquele `preview_id`.

## 5. Catálogo de erros

Envelope: `{"ok":false,"error":{"code","message","documentation":"multiservice-preview-v1","detail"?}}`.
Erros internos inesperados usam
`{"ok":false,"error":{"code":"preview_executor_failed","message":"O executor de preview falhou."}}`
**sem** `documentation` (igual ao legado).

| code | HTTP | Quando |
|---|---:|---|
| `invalid_request` / `invalid_json` | 400 | corpo não-objeto / JSON inválido |
| `required_field_missing` | 400 | campo obrigatório ausente |
| `invalid_preview_id` / `invalid_project_slug` / `invalid_build_job_id` | 400 | gramática de ID |
| `invalid_digest` / `invalid_config_revision` / `invalid_ttl` | 400 | digest/revisão/TTL |
| `invalid_applications` / `invalid_application` | 422 | lista/itens de serviços |
| `invalid_service_name` / `invalid_image_id` / `invalid_application_digest` | 422 | metadados de serviço |
| `invalid_container_port` / `invalid_healthcheck` | 422 | porta/healthcheck |
| `configuration_required` | 422 | `config_revision < 1` |
| `routes_required` / `invalid_route` / `invalid_route_prefix` | 422 | rotas |
| `route_service_not_found` / `duplicate_route` / `root_route_required` | 422 | rotas |
| `image_label_mismatch` / `image_user_policy_failed` | 409 | prova de imagem |
| `preview_id_conflict` | 409 | replay com plano/estado incompatível |
| `preview_healthcheck_failed` | 409 | serviço não ficou pronto |
| `image_not_found` | 404 | imagem inexistente no Docker |
| `preview_not_found` | 404 | preview desconhecido |
| `preview_not_running` | 404 | proxy/status de preview não-`running` |
| `preview_route_not_found` / `preview_service_not_found` | 404 | rota sem alvo |
| `not_found` | 404 | rota HTTP desconhecida |
| `preview_expired` | 410 | proxy após TTL (remove antes de responder) |
| `request_too_large` | 413 | corpo > 2 MiB |
| `unauthorized` | 401 | Bearer ausente/errado |
| `docker_operation_failed` | 502 | falha da Engine API |
| `preview_port_unavailable` / `preview_response_too_large` | 502 | porta loopback ausente / resposta grande |
| `preview_capacity_exhausted` | 503 | semáforo de criações cheio; `Retry-After: 5` |
| `preview_executor_failed` | 500 | erro interno inesperado |

`detail` segue o legado: `missing` (campos), `index`/`service` (validação),
`mismatch` (labels), `operation`/`error` (Docker), mapa de health por serviço.

## 6. Efeitos Docker (invariantes)

Por preview:

- rede `cloudif-pv_<24hex>` → nome `cloudif-pv-<24hex>`;
  `--internal`, driver bridge, label `org.cloudiff.preview=<preview_id>`;
- container `cloudif-pv-<24hex>-<service>`; labels `org.cloudiff.preview` e
  `org.cloudiff.service`; alias de rede = nome do serviço;
- `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges`,
  `--pids-limit 256`, `--memory 512m`, `--cpus 1.0`, `--restart no`,
  tmpfs `/tmp` = `rw,noexec,nosuid,size=64m`;
- publicação **somente** `127.0.0.1::<porta>` (porta efêmera de loopback), sem
  `0.0.0.0`; `ports_published=false` na prática;
- health probe `GET http://127.0.0.1:<hostport><healthcheck>` a cada 1 s,
  deadline de 75 s; status <500 = pronto;
- qualquer falha após a criação da rede ⇒ remove containers do prefixo e a rede
  antes de responder erro;
- antes de recriar um preview, containers remanescentes com o prefixo
  `cloudif-pv-<24hex>-` são removidos (retry após crash, sem conflito de nome);
- `GET` de status consulta apenas containers **em execução**; `DELETE`/cleanup
  consulta todos (`ps -a`) e remove forçado.

Timeouts internos: inspect de imagem 30 s, criar rede 30 s, run 90 s, inspect de
container 30 s, listar 60 s, remover 30 s, proxy 30 s, health 75 s.

## 7. Proxy

- Encaminha para o host loopback e porta atribuída ao serviço escolhido.
- Cabeçalhos de requisição permitidos: `accept`, `accept-encoding`,
  `accept-language`, `content-type`, `if-match`, `if-none-match`,
  `if-modified-since`, `if-unmodified-since`, `range`, `user-agent`.
  `cookie` e `authorization` **nunca** são repassados.
- Injeta `X-Forwarded-Prefix: /cloudiff/portal/preview/<preview_id>`.
- Cabeçalhos de resposta permitidos: `content-type`, `content-encoding`,
  `cache-control`, `etag`, `last-modified`, `accept-ranges`, `content-range`,
  `location`, `vary`. `set-cookie` e hop-by-hop são descartados.
- `Cache-Control` do upstream é preservado; ausente ⇒ `no-store`.
- `HEAD` não devolve corpo; `Content-Length` é 0.

## 8. Endpoints aditivos (ADR-0001)

| Rota | Semântica |
|---|---|
| `GET /healthz` | 200 se o processo responde; nunca toca dependência |
| `GET /readyz` | 200 só com Docker (`/_ping`) e estado OK; senão 503 com `checks` |
| `GET /metrics` | Prometheus: `cloudiff_executor_requests_total{op,code}`, `..._request_duration_seconds`, `..._inflight`, `..._idempotent_replays_total`, `..._capacity_rejected_total`, `..._unsupported_payload_fields_total{field}` (§11), `..._unsupported_route_requests_total{route}` (§11), `..._previews{status}`, `cloudiff_build_info` |

## 9. Diferenças declaradas em relação ao Python

Todas são intencionais e verificadas por teste; nenhuma muda rota, status de
sucesso ou chaves de resposta do caminho feliz.

1. **JSON inválido** retorna `400 invalid_json` (o Python estourava
   `JSONDecodeError` e devolvia `500 preview_executor_failed`). Código já
   documentado em `forja-code.md` §5.
2. **Health probe concorrente** com um único deadline de 75 s; o Python probava
   sequencialmente (até 16×75 s). Mantém o teto de 75 s por serviço e reduz a
   latência total.
3. **Redirects 3xx do upstream são repassados** (cliente decide), em vez de
   seguidos no servidor; `Location` já estava na allowlist de resposta.
4. **Reconciliação de status** devolve o objeto `error` já na primeira leitura
   após detectar container ausente (o Python só o persistia para a leitura
   seguinte).
5. **Falha ao listar containers durante status** retorna `502
   docker_operation_failed` em vez de marcar o preview como `failed` por um erro
   transitório do Docker.
6. **`detail.operation`** usa nomes de operação (`network/create`, `run`,
   `inspect`) em vez dos argumentos truncados do CLI; `detail.error` é a
   mensagem da Engine API (≤500 chars).
7. **Coerção numérica** de `config_revision`/`ttl_seconds` aceita inteiro ou
   string inteira; floats/valores não numéricos são rejeitados com 400 em vez de
   truncados pelo `int()` do Python.
8. **Estado em JSON atômico** (`0600`) em vez de SQLite (`previews.db`), conforme
   a regra "sem SQLite novo". Chaves internas (`host_port`,
   `image_validation`) são preservadas no arquivo e omitidas do fio.
9. **Semáforo de criações** (`CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES`, default 4)
   com `503` + `Retry-After`; o Python não tinha limite.
10. **Métodos não suportados** devolvem `404 not_found` JSON em vez de `501`
    HTML do `BaseHTTPRequestHandler`.
11. **`/health?query`** também responde health (o Python exigia caminho exato);
    não expõe dado adicional.
12. **Retenção** de linhas terminais (default 168 h) para limitar o arquivo de
    estado; previews `running` nunca são podados.
13. **Retry após crash** remove containers remanescentes com o prefixo do
    preview antes de recriar; o Python falhava com conflito de nome/rede e
    deixava o preview inutilizável até limpeza manual.
14. **`image_not_found` (404) é alcançável.** No Python de referência o
    `docker image inspect` de uma imagem ausente sai com código 1 e o
    `inspect_image` levanta `docker_operation_failed` (502) *antes* de checar a
    lista vazia — o 404 do catálogo §5 era código morto. O build Go devolve o
    erro documentado `404 image_not_found`, sem efeito colateral. Caso de shadow:
    `image-not-found`.
15. **`unauthorized` e `not_found` carregam `documentation`.** O Python monta
    esses dois objetos inline e omite a chave; o envelope do §5 a inclui. A
    diferença é aditiva (chave extra no objeto `error`). Casos de shadow:
    `unauthorized-create`, `not-found`, `status-bad-id`, `unsupported-method`,
    `options-request`.
16. **Replay idempotente não devolve preview morto.** Se a reconciliação
    executada dentro do replay rebaixar o preview de `running` para `failed`, a
    resposta é `409 preview_id_conflict` (§4.5, segundo caso), não `201` com
    `status=failed` e `idempotent=true` como o Python fazia.

## 10. Fora deste contrato

O release do host (`u47-w1-durable-network-20260904`, 659 linhas) contém
extensões ausentes na cópia local de referência (362 linhas).
`POST /v1/workspace-bridges` foi portada (§2.1) e deixou de ser deriva; os itens
abaixo continuam **não implementados** aqui. Bloqueio e checklist de
desbloqueio em [`BLOCKED-HOST.md`](BLOCKED-HOST.md):

- MongoDB efêmero por preview, `env-file` por serviço, geração de segredos
  efêmeros e detecção de colisão de variáveis (`runtime_variable_collision`);
- `runtime_variables`/`generated_secrets`/`dependencies` no payload (o broker
  local também não os envia ao executor);
- persistência Postgres/idempotência distribuída e auditoria com retenção;
- Docker sobre TLS/mTLS e `npipe://`.

Enquanto esses itens não têm contrato, o build trata os campos correspondentes
como **deriva** — ver §11.

## 11. Gate de contrato (`CLOUDIF_PREVIEW_STRICT_PAYLOAD`)

O Python ignora chaves desconhecidas. Isso é seguro apenas enquanto o broker não
envia nada do §10: um preview criado sem as variáveis, segredos ou banco
aprovados sobe "com sucesso" e quebra depois, longe da causa.

Para o cutover, o build detecta os campos do release do host — no topo
(`runtime_variables`, `generated_secrets`, `dependencies`, `mongo`, `mongodb`,
`env_file`, `env_files`, `secrets`, `workspace_bridge`, `workspace_bridges`) e
por aplicação (`applications[].env_file`, `.env`, `.mongo`, `.runtime_variables`,
`.generated_secrets`, `.dependencies`, `.profile`, `.image_profile`, `.secrets`)
— e age conforme o modo:

| Modo | Comportamento |
|---|---|
| default (`0`) | idêntico ao legado: ignora, mas incrementa `cloudiff_executor_unsupported_payload_fields_total{field}` e loga `warn` com o `preview_id` |
| `CLOUDIF_PREVIEW_STRICT_PAYLOAD=1` | `422 unsupported_contract_field` com `detail.fields` **antes de qualquer efeito Docker** |

`unsupported_contract_field` só existe nesse modo e não faz parte do catálogo
congelado do §5. `detail.fields` é ordenado e descreve o caminho do campo
(`applications[].env_file`), nunca o valor.

### 11.1 Ordem da detecção e rotas do release do host

- A detecção de extensões roda **antes** da validação do payload. Em `STRICT=1`
  um payload com extensão do `u47` recebe `422 unsupported_contract_field`
  mesmo que outro campo esteja ausente ou inválido; no modo default a resposta
  continua sendo o erro legado de validação, mas o campo é contado e logado.
  Sem essa ordem, um campo obrigatório renomeado no release do host mascararia a
  extensão e o gate de cutover leria um falso "sem deriva".
- `POST /v1/workspace-bridges` é implementado por este build (§2.1) e é
  classificado como `op="workspace_bridge"`; a rota e seus subcaminhos não
  contam mais deriva. `UnsupportedRoute` fica vazio até que outra rota
  exclusiva do u47 seja documentada; subcaminhos e métodos não suportados
  continuam o legado `404 not_found` (op `unknown`). Um label de deriva, quando
  houver, é sempre um nome constante documentado, nunca o caminho cru; auth
  continua antes do roteamento.
- `log` do `422` em modo strict inclui `preview_id` apenas quando ele casa com
  `^pv_[a-f0-9]{24}$`.
