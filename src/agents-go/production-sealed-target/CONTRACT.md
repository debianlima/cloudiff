# CONTRACT — production-sealed-target

Contrato de fio congelado a partir do serviço Python de produção
(`testdata/legacy/cloudif-production-sealed-target.py`, 19 linhas,
sha256 `eaa9faec…d1c4a`). O oráculo é copiado verbatim:
`internal/sealed/contract_test.go` falha se o arquivo mudar.

Identidade:

| Item | Valor |
|---|---|
| Serviço | `production-sealed-target` |
| Slug fixo | `atalhos-cloudif-iff1860746` |
| Bind padrão | `10.62.91.2:18218` |
| Estado | `/var/lib/cloudif/production-sealed-target/state.json` (somente leitura) |
| Efeitos | nenhum: sem Docker, sem SQLite, sem escrita, sem credenciais |

## 1. Rotas (contrato congelado)

Corpo sempre JSON compacto, sem newline, com as chaves nesta ordem.
Headers em toda resposta JSON:

```
Content-Type: application/json
Cache-Control: no-store
X-Content-Type-Options: nosniff
Content-Length: <bytes>
```

Sem `Retry-After` (o Python também não enviava).

### `GET /health` → 200

```json
{"ok":true,"service":"production-sealed-target","project_slug":"atalhos-cloudif-iff1860746","sealed":true,"activation_allowed":false,"secrets_exposed":false}
```

157 bytes. Resposta idêntica byte a byte à do Python.

### `GET /v1/status` → 200

```json
{"ok":true,"state":<state.json compactado>,"secrets_exposed":false}
```

- `state` é o documento do arquivo, **na ordem de chaves do arquivo**, compactado
  (`json.Compact`), sem escape de HTML — o Python fazia `json.load` +
  `json.dumps(separators=(",",":"))`, que preserva ordem e não escapa `<`, `>`, `&`.
- Arquivo ausente, ilegível ou JSON inválido → documento default (abaixo). Nunca 5xx.
- Estado default, exatamente como o literal Python:

```json
{"project_slug":"atalhos-cloudif-iff1860746","sealed":true,"activation_allowed":false,"production_effects_enabled":false,"active_release_id":null,"artifact_alias_attached":false,"published_ports":[],"created_at":<unix>}
```

`created_at` é recalculado a cada requisição no fallback (o Python fazia
`int(time.time())` dentro de `state()`), então o corpo do fallback varia no tempo.

### Qualquer outro `GET` → 503

```json
{"ok":false,"error":"production_target_sealed","project_slug":"atalhos-cloudif-iff1860746","sealed":true,"activation_allowed":false,"retry_after_seconds":0,"secrets_exposed":false}
```

Inclui `/`, `/health/`, `/healthz` e `/metrics` **no Python original**, além de
qualquer query string: o Python comparava `self.path` (caminho + query) por
igualdade exata, então `/health?probe=1` caía aqui. O Go replica essa comparação
contra o request target cru (`r.RequestURI`), depois da única normalização que o
CPython aplica antes de comparar — abaixo.

#### Normalização de `//` (CPython)

`BaseHTTPRequestHandler.parse_request` reduz um alvo que começa com `//` a uma
única barra **antes** de `do_GET` rodar:

```python
# http/server.py, BaseHTTPRequestHandler.parse_request (CPython 3.11 e 3.12)
if self.path.startswith('//'):
    self.path = '/' + self.path.lstrip('/')  # Reduce to a single /
```

Logo `GET //health`, `///health` e `////health` respondiam **200** no serviço de
produção, e `//v1/status` também. `normalizeRequestTarget` reproduz a regra,
aplicada uma única vez e antes do corte da query: `//health?probe=1` vira
`/health?probe=1` e continua **503**; `/health//` (barras no fim) não é tocado e
continua **503** — igual ao Python. A ausência dessa normalização era a
divergência `//health` 200 → 503 registrada como RC-1 na validação; está
corrigida e coberta por teste.

Medido contra o oráculo em Windows/Python 3.11 e Linux/Python 3.12: as 9 formas
com barra são idênticas (`//health`, `///health`, `////health`, `//v1/status`,
`//health?probe=1`, `//nope`, `//`, `//health/`, `/health//`).

### Qualquer `POST` → 405

```json
{"ok":false,"error":"effects_not_supported","sealed":true,"activation_allowed":false,"secrets_exposed":false}
```

Vale para qualquer caminho: o `do_POST` do Python não olhava o path.

### Métodos que não GET/POST → 501

O Python não define `do_PUT`/`do_DELETE`/`do_HEAD` e o `BaseHTTPRequestHandler`
responde `501 Unsupported method`. O Go preserva **o código** e troca o corpo HTML
por JSON:

```json
{"ok":false,"error":"unsupported_method","secrets_exposed":false}
```

## 2. Adições operacionais (não substituem nada)

O `README.md` do workspace e o ADR-0001 exigem `/healthz`, `/readyz` e `/metrics`.
O Python não os tinha (`/healthz` caía no 503). São aditivos:

| Rota | Resposta |
|---|---|
| `GET /healthz` | 200 `{"ok":true,"service":"production-sealed-target","live":true,"version":"0.1.0","secrets_exposed":false}` — liveness puro, sem I/O |
| `GET /readyz` | 200 `{"ok":true,"service":"production-sealed-target","ready":true,"state_source":"file","secrets_exposed":false}` (ou `"state_source":"fallback"` quando o arquivo não existe); 503 `{"ok":false,…,"ready":false,"state_source":"fallback","error":"state_unreadable",…}` quando o arquivo existe e está ilegível ou inválido. Arquivo ausente = pronto (o alvo nasce selado) |
| `GET /metrics` | texto Prometheus (`text/plain; version=0.0.4`), cardinalidade limitada a `route`+`code` |

As três rotas aditivas são as **únicas** que casam pelo caminho e ignoram a query
string (`/metrics?format=prometheus` → 200). Sem isso, um `params:` no scrape
config do Prometheus viraria 503 `production_target_sealed` — falha de scrape
silenciosa. A comparação é com o caminho cru, sem decodificar `%XX`: `/healthz%2F`
continua 503. As rotas congeladas (`/health`, `/v1/status`) seguem com comparação
exata do alvo, query incluída.

Nenhuma dessas rotas existia no Python e não há chamada a elas no código lido. O
`/health` legado continua sendo o liveness dos consumidores existentes.

## 3. Autenticação

O serviço Python **não tem autenticação**: a proteção é de rede
(`IPAddressDeny=any` + allowlist `localhost`, `10.62.91.2/32`, `10.62.91.3/32`,
`172.23.0.0/16` no drop-in `network.conf`).

O Go preserva isso por padrão. Existe um token **opt-in**
(`CLOUDIFF_SEALED_TOKEN`, mínimo 16 bytes) que, quando configurado, exige
`Authorization: Bearer <token>` **apenas em `GET /v1/status`**, com comparação em
tempo constante. Sem token configurado, o contrato é o legado, sem auth.

## 4. Diferenças conscientes (Python → Go)

| # | Item | Python | Go | Impacto |
|---|---|---|---|---|
| 1 | Protocolo HTTP | HTTP/1.0, fecha por resposta (`BaseHTTPRequestHandler` default) | HTTP/1.1 com keep-alive | benigno; mesmos status/corpo/headers |
| 2 | Header `Server` | `BaseHTTPRequestHandler` envia `Server: …` | Go não envia `Server` | benigno |
| 3 | Ordem de chaves em `state` | ordem do dict carregado | ordem do arquivo | idêntica na prática |
| 4 | Chaves duplicadas no JSON | `json.load` colapsa (última vence) | `json.Compact` preserva as duas | borda documentada; JSON duplicado não é produzido pela plataforma |
| 5 | Não-ASCII | `ensure_ascii=True` (`\uXXXX`) | UTF-8 cru | semanticamente igual |
| 6 | JSON inválido/arquivo grande | fallback silencioso | fallback + `Err` interno (log/`readyz`) | mesmo corpo 200; observabilidade extra |
| 7 | Tamanho do estado | sem limite | 256 KiB | proteção; o documento real é um objeto pequeno |
| 8 | `PUT/DELETE/HEAD` | 501 com HTML | 501 com JSON | código preservado |
| 9 | Timeouts | nenhum | `ReadHeaderTimeout` 5 s, leitura/escrita 10 s, idle 60 s | hardening |
| 10 | Shutdown | thread derrubada no restart | SIGTERM drena até 30 s | hardening (ADR) |
| 11 | Log | nenhum (`log_message` vazio) | JSON estruturado por requisição, sem corpo/token | observabilidade |
| 12 | Auth | nenhuma | nenhuma por padrão; token opt-in | contrato preservado |
| 13 | Query string em rota aditiva | rota não existia | `/healthz`, `/readyz`, `/metrics` casam só o caminho | aditivo; evita scrape silenciosamente quebrado. `/health` e `/v1/status` seguem exatos |
| 14 | Normalização de número e escape no `state` | `json.load` + `dumps`: `1e3`→`1000.0`, `\/`→`/`, `NaN`→`NaN` | `json.Compact` verbatim: `1e3`, `\/`; `NaN` → fallback | borda: o arquivo real é escrito por `json.dumps` com `ensure_ascii`, que não emite `1e3`, `\/` nem `NaN` — nesse caso o corpo é idêntico |

As linhas 4, 5 e 14 são a mesma família: o Python **decodifica e recodifica** o
documento, o Go **preserva os bytes** e só remove espaço. Para todo arquivo
escrito por `json.dumps(..., separators=(",",":"))` — o único escritor real — o
resultado é byte a byte igual, inclusive `\uXXXX`.

## 5. Invariantes testados

`go test ./...` cobre, em `internal/sealed` (27 testes de topo, 90,2% de
cobertura):

- `TestLegacyWireContract` — status, corpo **literal** e headers de 17
  combinações rota/método, incluindo query string, barra final, `//health`,
  `///health` e POST em `/health`.
- `TestDoubleSlashTargetsMatchLegacy` — **regressão do RC-1**: envia o alvo
  literal por socket cru (o `http.Client` do Go repassa `//health`, mas o teste
  não depende disso) e cobre 12 formas com barra, das quais 5 devem ser 200 e 7
  devem continuar 503.
- `TestAdditiveRoutesTolerateQuery` — `/healthz`, `/readyz` e `/metrics` com
  query respondem 200; `/health?x=1` e `/v1/status?x=1` continuam 503;
  subcaminhos e `%2F` continuam 503.
- `TestAdditiveRouteLabelsCoverQueryTargets` — `/metrics?x=1` é contado como
  `route="metrics"`, não como `other`.
- `TestBodiesAreDerivedFromLegacyLiterals` — os payloads canônicos são
  re-derivados do dict literal do Python (não de uma cópia manual).
- `TestLegacyOracleIsFrozen` — sha256 e 19 linhas do Python de produção.
- `TestContractConstantsMatchOracle` — porta, slug e caminho de estado iguais ao oráculo.
- `TestStatusEchoesStateFileVerbatim` — ordem preservada, sem escape HTML.
- `TestProblemStateFileStillAnswersLegacyStatus` — JSON inválido ainda responde 200 com fallback.
- `TestOperationsEndpoints` — `/healthz` e os três estados de `/readyz`.
- `TestMetricsExposeBoundedLabels` — sem path cru nos labels.
- `TestOptionalBearerToken` — 401/200 e nenhum vazamento do token.
- `TestConcurrentStatusReads` — 640 leituras concorrentes, corpo constante.
- `TestServeDrainsAndStops` — shutdown gracioso e porta fechada.
- `TestConfigDefaultsMatchLegacy` / `TestConfigRejectsInvalidValues`.
- `state_test.go` — `TestStoreNeverWrites`, ordem/compactação, fallback para
  arquivo ausente, vazio, inválido, gigante e diretório.

Fora do `go test`:

- `tools/equiv_check.py` roda o Python original (cópia local com bind/estado
  patchados) ao lado do binário Go e compara status, corpo byte a byte,
  `Content-Type`, `Cache-Control`, `X-Content-Type-Options` e `Content-Length`:
  **24/24 casos congelados idênticos**, 4/4 métodos 501 com o mesmo código, 6/6
  rotas aditivas como documentado. Roda em Windows e Linux
  (`--go-binary` usa um ELF já construído, sem precisar de `go`).
- `tools/cutover_rehearsal.py` faz o ensaio de cutover e rollback na **mesma
  porta**: Python → Go → Python, com o contrato re-medido em cada passo.
  Resultado: 7/7 probes reproduzidos no cutover, 7/7 de volta no rollback, 0
  vazamento de rota aditiva. Ver `CUTOVER.md`.
