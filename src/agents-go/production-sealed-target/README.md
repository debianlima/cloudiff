# production-sealed-target (Go)

Substituto Go do `cloudif-production-sealed-target`: 19 linhas de Python,
porta **18218**, que só devolvem o `state.json` selado. Sem Docker, sem SQLite,
sem credenciais, sem efeitos.

Status: **RC fechado para shadow**. Divergência `//health` (RC-1) corrigida com
teste de regressão; equivalência de fio re-medida em 24/24 casos; cutover e
rollback ensaiados na mesma porta (`tools/cutover_rehearsal.py`). Nenhuma mudança
em produção (sem SSH, sem segredos). Runbook: `CUTOVER.md`.

## Contrato em uma tela

| Rota | Resposta |
|---|---|
| `GET /health` | 200, corpo literal do Python (157 bytes) |
| `GET /v1/status` | 200 `{"ok":true,"state":<state.json>,"secrets_exposed":false}` |
| qualquer outro `GET` | 503 `production_target_sealed` |
| qualquer `POST` | 405 `effects_not_supported` |
| outros métodos | 501 `unsupported_method` |
| `GET /healthz` `GET /readyz` `GET /metrics` | adições operacionais (ADR-0001); casam pelo caminho, então aceitam query |

`//health` e `//v1/status` respondem como `/health` e `/v1/status`: o CPython reduz
um alvo que começa com `//` a uma barra antes de comparar, e o Go reproduz essa
normalização (regressão RC-1). Corpos exatos, headers e diferenças conscientes:
[`CONTRACT.md`](CONTRACT.md).

## Layout

```
cmd/cloudif-production-sealed-target/   main: flags, env, sinais
internal/sealed/
  config.go    env + flags + validação
  state.go     leitura read-only + fallback legado
  server.go    handler, contrato, shutdown gracioso
  metrics.go   Prometheus sem dependência
testdata/legacy/cloudif-production-sealed-target.py   oráculo congelado (19 linhas)
testdata/state.example.json
tools/equiv_check.py            Python × Go lado a lado (24 casos + 6 aditivos)
tools/cutover_rehearsal.py      ensaio de cutover e rollback na mesma porta
CUTOVER.md                      runbook do cutover e do rollback
```

Só biblioteca padrão. `go.mod` sem `require`.

## Build

```bash
./build.sh                      # linux/amd64 estático, stripped
go build ./cmd/cloudif-production-sealed-target   # binário local para debug
```

Medido nesta máquina (Go 1.26.3):

```
6.172.798 bytes (5,89 MiB), ELF 64-bit, statically linked, stripped
```

Para reduzir mais: o binário já usa `-trimpath -s -w -buildid= -tags netgo,osusergo`.
Um "hello world" `net/http` com os mesmos flags mede 5,62 MiB, ou seja, o serviço
custa ~0,26 MiB sobre o piso do runtime.

## Rodar

```bash
CLOUDIFF_SEALED_ADDR=127.0.0.1:18218 \
CLOUDIFF_SEALED_STATE_FILE=$PWD/testdata/state.example.json \
./dist/cloudif-production-sealed-target-linux-amd64
```

```bash
curl -s localhost:18218/health
curl -s localhost:18218/v1/status
curl -s localhost:18218/readyz
curl -s localhost:18218/metrics
```

## Configuração

| Flag | Env | Default |
|---|---|---|
| `-addr` | `CLOUDIFF_SEALED_ADDR` | `10.62.91.2:18218` |
| `-state-file` | `CLOUDIFF_SEALED_STATE_FILE` | `/var/lib/cloudif/production-sealed-target/state.json` |
| `-token` | `CLOUDIFF_SEALED_TOKEN` | vazio (sem auth, como o Python) |
| `-shutdown-timeout` | `CLOUDIFF_SEALED_SHUTDOWN_TIMEOUT` | `30s` |
| `-read-header-timeout` | `CLOUDIFF_SEALED_READ_HEADER_TIMEOUT` | `5s` |
| `-version` | — | imprime e sai |

Flags vencem env. O token, quando configurado (≥ 16 bytes), exige
`Authorization: Bearer $CLOUDIFF_SEALED_TOKEN` **apenas** em `GET /v1/status`.

## Testes

```bash
go test ./...                 # 27 testes de topo, 90,2% de cobertura
go test -race ./...
go vet ./...
gofmt -l .
python tools/equiv_check.py       # 24/24 congelados + 6/6 aditivos
python tools/cutover_rehearsal.py # cutover e rollback na mesma porta
```

`TestLegacyWireContract` compara status, corpo literal e headers contra o
contrato do Python (17 combinações); `TestDoubleSlashTargetsMatchLegacy` é a
regressão do `//health` (alvo enviado por socket cru, sem o cliente HTTP no
meio); `TestAdditiveRoutesTolerateQuery` fixa que só as rotas aditivas ignoram a
query; `TestBodiesAreDerivedFromLegacyLiterals` re-deriva os payloads do próprio
fonte Python; e `TestLegacyOracleIsFrozen` fixa o sha256 do arquivo de produção
copiado para `testdata/legacy`.

## Documentos

- [`CONTRACT.md`](CONTRACT.md) — fio congelado, adições, matriz de diferenças.
- [`MIGRATION.md`](MIGRATION.md) — baseline, build, systemd endurecido, cutover,
  rollback, critérios de aceite e lacunas.
- [`CUTOVER.md`](CUTOVER.md) — runbook executável das fases 2–5, com critérios de
  abortar e o roteiro de rollback.
- `../ADR-0001-GO-AGENTS.md` — autorização da exceção Go.
