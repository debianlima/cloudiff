# VALIDATION — preview-executor (Go)

Data: **2026-12-14** (America/Sao_Paulo)
Módulo: `C:/Users/aluno/pgh-work/cloudiff-go/agents/preview-executor`
Escopo: validação independente do módulo, correção do teste ausente/fraco e
veredito de cutover. Nenhuma alteração em produção, em outros módulos, em
segredos ou no host Forja.

Referências de comparação: `CONTRACT.md` (congelado para shadow),
`MIGRATION.md`, `README.md`, `ADR-0001-GO-AGENTS.md` e os relatórios
`forja-code.md` (§2, §3, §4.3, §10) e `forja-rea.md` (§10).

## 1. Ambiente

| Item | Valor |
|---|---|
| Host de validação | Windows 11, `C:/Users/aluno` (bash/MSYS) |
| Go | `go1.26.3 windows/amd64` |
| `GOCACHE` | `C:/Users/aluno/AppData/Local/hermes/cache/go-build` |
| `GOTMPDIR` | `C:/Users/aluno/AppData/Local/hermes/cache/gotmp` |
| Alvos de build | host, `linux/amd64`, `linux/arm64` |
| Docker daemon | **ausente neste host** — endpoint apontado para `unix:///nonexistent/docker.sock` |
| Estado | JSON em diretório de scratch; nenhum arquivo do módulo é escrito em runtime |

Consequência metodológica: o **efeito Docker real não foi exercitado**. O
caminho de efeito é coberto por `docker_test.go` (stub HTTP que valida o corpo
`POST /v1.43/containers/create` campo a campo) e por `fake_test.go` (fronteira
`Docker` no serviço). A verificação com daemon real é pendência explícita (§7).

Método: suíte Go (`test`, `-race`, `vet`, `gofmt`), build/cross-build e
execução do binário com `curl` em porta efêmera confirmada livre. A primeira
tentativa de smoke usou a porta 18099, que já estava ocupada por outro agente
(`cloudif-komodo-agent`); as respostas foram descartadas e o smoke foi repetido
nas portas 18124/18125, verificadas livres antes de subir o binário.

## 2. Build, testes e estática

| Comando | Resultado |
|---|---|
| `gofmt -l .` | sem saída (formatação limpa) |
| `go vet ./...` | sem saída, exit 0 |
| `go test ./... -count=1 -cover` | `ok` cmd 67,1% · `ok` internal 85,3% · 74 funções de teste, 0 FAIL |
| `go test -race ./... -count=1` | `ok` nos dois pacotes |
| `go test ./... -coverpkg=./... -coverprofile` | total **84,1%** das declarações |
| `go test ./... -shuffle=on` | `ok` nos dois pacotes (sem dependência de ordem) |
| `go test -race ./internal/preview -run Concurrent -count=50` | `ok` — 100 execuções (2 testes × 50), sem flakiness |
| `go tool cover -func` (metrics.go) | **100,0%** em todas as funções |
| `CGO_ENABLED=0 go build` (host) | `preview-executor-windows.exe` 7.397.888 B |
| `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w -X ...Version=0.1.0'` | 7.217.314 B = **7,2 MB** (igual ao README) |
| `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ...` | 6.684.834 B |
| Inspeção do ELF linux/amd64 | ELF64 LSB, `e_type=EXEC`, **sem `PT_INTERP`** → estático |
| `go version -m` do binário linux | `trimpath=true`, `CGO_ENABLED=0`, `GOOS=linux`, `GOARCH=amd64`, `GOAMD64=v1` |

Contagem de testes: 66 em `internal/preview` + 8 em `cmd/preview-executor`.

### 2.1 Latência observada (informativa, não é medição de aceite)

`GET /healthz` no binário Windows, 500 requisições em conexão keep-alive:

```
n=500 p50=0.38ms p95=0.52ms p99=0.58ms max=12.05ms
```

Com conexão nova por requisição (300 amostras): `p50=1.52ms p95=15.90ms
p99=23.77ms max=26.07ms` — o custo é o handshake TCP, não o handler. O alvo do
`forja-code.md` (p99 < 20 ms) é atendido em keep-alive; a medição válida é a do
host Linux (§7).

Memória no Windows: `WorkingSet=54,7 MB`, `Private=53,4 MB`. **Não é
comparável a RSS Linux**; o alvo ≤ 25 MB segue não verificado (§7).

## 3. Equivalência de fio — execução real do binário

Servidor em `127.0.0.1:18124` e `:18125`, token de teste, estado JSON semeado.

| Requisição | Status | Corpo observado |
|---|---:|---|
| `GET /health` | 200 | `{"ok":true,"service":"preview-executor","mode":"immutable-artifact","listen_port":8080,"secrets_exposed":false}` (111 bytes) |
| `GET /healthz` | 200 | `{"ok":true,"service":"preview-executor","version":"0.1.0"}` |
| `GET /readyz` (Docker inacessível) | 503 | `{"ok":false,"dep":"docker","error":"docker_unreachable"}` |
| `GET /v1/previews/{id}` sem token | 401 | `{"ok":false,"error":"unauthorized"}` |
| `GET /v1/previews/xyz` com token | 404 | `{"ok":false,"error":"not_found"}` |
| `GET /v1/previews/prv_0123456789abcdef0123` (sem registro) | 404 | `{"ok":false,"error":"preview_not_found"}` |
| `GET` rota desconhecida **sem** token | 401 | `{"ok":false,"error":"unauthorized"}` (auth antes de 404) |
| `GET` rota desconhecida com token | 404 | `{"ok":false,"error":"not_found"}` |
| `PUT /health` | 404 | `{"ok":false,"error":"not_found"}` (DR-10) |
| `POST /v1/previews` com Docker inacessível | 503 | `{"ok":false,"error":"docker_unavailable"}` + `Retry-After: 1` |
| `POST /v1/previews` com corpo > 64 KiB | 400 | `{"ok":false,"error":"request_too_large"}` |
| `POST /v1/previews/{id}/remove` (registro existe) | 200 | `{"ok":true,"removed":true,"preview_id":"prv_0123456789abcdef0123","secrets_exposed":false}` |
| `POST /v1/previews/{id}/remove` (registro ausente) | 200 | `{"ok":true,"removed":false,"idempotent":true,"secrets_exposed":false}` |
| `GET /v1/previews/{id}` após remove | 200 | `status:"removed"`, `container_running:false` |

Headers de `/health`: `Content-Type: application/json`, `Cache-Control:
no-store`, `X-Content-Type-Options: nosniff`, `Content-Length: 111`.

Com registro persistido e `source_commit=cccc…` no estado: o `GET` devolve
`source_commit` no corpo e `X-Cloudiff-Source-Commit: cccc…` no header
(case-insensitive por HTTP, como o contrato exige). Com Docker inacessível,
`container_running=false` e a resposta continua 200 — a falha de inspeção não
contamina o corpo, apenas o log.

`GET /metrics`: 9 famílias do `CONTRACT.md` §2.4 presentes; labels de rota são
padrões do roteador (`GET /health`, `GET /v1/previews/{id}`,
`POST /v1/previews`), rota não casada vira `route="other"`; histograma
cumulativo com `le="+Inf"` = `_count` (11 = 11 na amostra).

## 4. Auditoria do contrato

| Seção | Verificação | Evidência | Resultado |
|---|---|---|---|
| §1 transporte/auth | headers exatos, comparação em tempo constante, token vazio → 401 | `http_test.go`, smoke | conforme |
| §2.1 `/health` | corpo byte a byte, `listen_port: 8080` | smoke + `TestLegacyHealthWire` | conforme |
| §2.2/2.3 `/healthz` `/readyz` | corpos e 503 `docker_unreachable` | smoke + `TestHealthzAndReadyzWire` | conforme |
| §2.4 `/metrics` | 9 famílias, labels limitados | `metrics_test.go` (6 testes), smoke | conforme |
| §2.5 `GET /v1/previews/{id}` | id malformado 404, ausente `preview_not_found`, chaves completas | `TestGetPreviewWire`, `TestGetPreviewNotFound`, smoke | conforme |
| §2.6 `POST /v1/previews` | ordem de validação, 201 create/replay, subconjunto do replay, `published_ports: []` | `TestCreateGoldenWire`, `TestCreateReplayWire`, `TestCreateInvalidInputs`, `TestCreateValidation` | conforme |
| §2.7 remove | corpo JSON, `removed:true` repetido, `removed:false,idempotent:true` | `TestRemoveWire`, `TestRemovePreview`, smoke | conforme |
| §2.8 rotas desconhecidas | auth → JSON → 404; método não suportado 404 JSON | `TestUnknownRouteAuthOrder`, `TestMethodNotAllowed`, smoke | conforme |
| §3 `X-CloudIFF-Source-Commit` | validação, conflito header×corpo, 409, adoção no replay, label Docker | `TestParseCreateRequestSourceCommit`, `TestSourceCommitBinding`, `TestSourceCommitAdoptedOnReplay`, smoke | conforme, exceto D4 (§6) |
| §4 catálogo de erros | códigos e status exercitados (401/400/404/409/500/503) | suíte `service_test.go`/`http_test.go` | conforme, exceto D3 (§6) |
| §5 efeito Docker | `HostConfig` equivalente (`NetworkMode`, `ReadonlyRootfs`, `Tmpfs`, `Memory=134217728`, `PidsLimit=128`, `CapDrop=["ALL"]`, `SecurityOpt`, `RestartPolicy=no`), nome `cloudif-prv-<20hex>`, sem portas | `TestDockerAPIContainerLifecycle`, `TestCreateNewPreview` | conforme (stub, não daemon) |
| §6 idempotência/estado | 1 efeito em replay, lock por id, estado JSON atômico | `TestCreateIsIdempotent`, **`TestConcurrentSameIDCreatesSingleContainer`** (novo), `store_test.go` | conforme |
| §7 invariantes 1–10 | cada invariante mapeado em teste de fio | `http_test.go` (golden) | conforme |

## 5. Achados e correções

### D1 — `import-legacy` gravava estado parcial (corrigido, P2)

O caminho de cutover (`MIGRATION.md` §5.2) importava linha a linha e só
descobria uma linha inválida no meio do array **depois** de já ter gravado as
anteriores. Reproduzido com o binário:

```
[{"id":"prv_0123456789abcdef0123", ...}, {"id":"prv_INVALID", ...}]

$ preview-executor import-legacy -from export.json -state state.json
{"level":"ERROR","msg":"legacy import failed","imported":1,
 "error":"preview: legacy row 1: invalid preview id \"prv_INVALID\""}
exit=1
$ cat state.json      # existia, com 1 de 2 registros
```

Correção em `cmd/preview-executor/main.go`: `ValidateLegacyRows` roda sobre o
export **inteiro** antes de abrir o estado ou escrever qualquer linha. Depois da
correção, o mesmo comando termina com exit 1 e **não cria** `state.json` (se o
arquivo já existir, ele não é alterado).
Coberto por `TestRunImportLegacyRejectsBadExportAtomically` e
`TestRunImportLegacyRejectsMalformedExport`.

### D2 — `metrics_test.go` existia, mas era fraco (corrigido, P3)

O arquivo **não estava ausente**: 65 linhas, 2 testes, mtime 2026-12-13 21:49,
e `metrics.go` já em 100% de cobertura. O problema era a qualidade:

- `TestMetricsBucketClassification` percorria as linhas e só comparava quando
  encontrava o prefixo; se o bucket deixasse de ser emitido, o teste passava em
  silêncio (falso positivo).
- Nada cobria observação acima de `le=120` (bucket `+Inf`), ordenação/estabilidade
  do exposition nem concorrência em `observeRequest`.

Reescrito com helpers que **falham** quando a linha esperada não existe
(`bucketValue`, `scalarValue`, `metricLines`) e 5 funções de teste: render completo
(incluindo `_sum` = 2.0105 e `_count` = 3), vetor cumulativo completo de
buckets, overflow para `+Inf`, ordem/estabilidade das famílias e 400 observações
concorrentes com `-race`.

### D3 — corpo vazio no create: `invalid_preview_id`, não `invalid_json` (decisão pendente)

`CONTRACT.md` §4 diz `invalid_json` para "corpo não é JSON objeto (create)".
O código trata corpo vazio como objeto vazio e responde `invalid_preview_id`
(400), e `TestCreateInvalidInputs` fixa esse comportamento. Mesmo status,
código diferente do texto do contrato. Recomendação: ajustar a linha do
`CONTRACT.md` §4 (corpo vazio = objeto vazio) ou trocar o código — decisão do
operador, não tomada nesta validação.

### D4 — replay 201 não ecoa commit já gravado quando o request não o envia (decisão pendente)

`CONTRACT.md` §3 diz "header ecoado no 201 do create e no 200 do GET quando
conhecido". O `GET` cumpre; o replay 201 só ecoa o commit **do request**. Se o
registro já tem commit e o retry chega sem header, o cliente não recebe o header
(o corpo do replay é subconjunto exato do Python e não pode ganhar o campo).
Recomendação: ecoar `existing.SourceCommit` no replay — mudança aditiva de
header, a decidir antes do cutover.

### D5 — semáforo conta replays (observação, sem mudança)

O semáforo é adquirido antes da checagem de idempotência (`service.go`), então
um replay sob saturação responde 503 `busy` em vez de 201 idempotente. Está
coberto por `TestBusyWire`, é coerente com "creates limitados pelo semáforo"
(§6) e o broker já trata não-2xx como falha; fica registrado como comportamento
esperado, não como defeito.

### D6 — sem retry interno (lacuna do ADR)

O `ADR-0001` pede "timeouts, retry e shutdown gracioso". Timeouts e shutdown
existem e são testados; retry **não** existe por desenho: a pressão é devolvida
como 503 + `Retry-After: 1` para o broker. Registrar a decisão no ADR ou
implementar retry limitado é pendência documental.

## 6. Pendências (bloqueiam cutover)

1. **Shadow de 24 h no Forja com Docker real** (`MIGRATION.md` §6), incluindo um
   preview real e comparação de nome, labels e rota com o Python.
2. **Versão da Engine API ≥ 1.43** no host:
   `docker version --format '{{.Server.APIVersion}}'`.
3. **RSS ≤ 25 MB e p99 `/healthz` < 20 ms medidos em Linux**, com
   `systemctl show -p MemoryCurrent`; as medições deste relatório são Windows.
4. **systemd**: unidade endurecida, usuário dedicado com grupo `docker` ou
   socket-proxy (`MIGRATION.md` §4).
5. **Rollback ensaiado**: Python + `previews.sqlite3` intactos, app-pointer
   restaurado.
6. **Export legado real**: rodar `import-legacy -dry-run` no export do host e
   conferir a contagem antes de importar.
7. **Decisões D3 e D4** (contrato/código) registradas ou corrigidas.
8. **Aprovação do pai e do operador** (`MIGRATION.md` §12).

## 7. Veredito

**Apto para shadow. Cutover NÃO aprovado.**

| Critério do ADR-0001 | Status |
|---|---|
| contrato e mensagens equivalentes | ✅ congelado (`CONTRACT.md`) e verificado no fio |
| health/ready e métricas | ✅ testados e observados no binário |
| timeouts e shutdown gracioso | ✅ testados; retry ausente por desenho (D6) |
| testes unitários e de contrato | ✅ 74 funções de teste, `-race` e `vet` limpos |
| comparação com o comportamento documentado | ✅ `forja-code.md` §4.3 / `forja-rea.md` §10 |
| cutover com rollback testado | ❌ não executado (depende do host Forja) |

Justificativa: a superfície de fio, a idempotência, a segurança do container e o
ferramental de migração estão verificados e verdes; o que falta é exatamente o
que exige o host real — daemon Docker, shadow, medições Linux, ensaio de
rollback e aprovação. O risco residual concentrado é o **efeito Docker não
exercitado com daemon real** neste ambiente, mitigado pelo stub que valida o
payload campo a campo.

## 8. Arquivos alterados nesta validação

| Arquivo | Alteração |
|---|---|
| `cmd/preview-executor/main.go` | valida o export legado inteiro antes de gravar estado (D1) |
| `cmd/preview-executor/main_test.go` | **novo** — 8 testes de CLI/import (`run`, exit codes, dry-run, atomicidade) |
| `internal/preview/metrics_test.go` | reescrito — 5 testes, helpers que falham em linha ausente, overflow, ordem/estabilidade, concorrência (D2) |
| `internal/preview/service_test.go` | + `TestConcurrentSameIDCreatesSingleContainer` (1 efeito, 7 replays) |
| `VALIDATION.md` | **novo** — este relatório |

Nenhum outro módulo, serviço, unidade systemd, segredo ou host foi tocado.
