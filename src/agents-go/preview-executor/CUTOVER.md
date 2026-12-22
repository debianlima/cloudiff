# CUTOVER — preview-executor Python → Go

Status: **gateado, não autorizado**. O código, o contrato, o import atômico,
o Docker real, o systemd e o rollback estão provados no laboratório. O que
falta é o soak de 24 h no Forja e a aprovação do operador; ambos são
host-only e estão em `BLOCKED-HOST.md`.

Este documento é o procedimento de cutover e rollback. Ele não substitui a
decisão do operador: `deploy/cutover.sh` só executa com
`CLOUDIFF_CUTOVER_CONFIRM=YES`.

## 1. Desenho

Duas unidades, uma porta, nunca simultâneas:

| Unidade | Dono | Porta | Papel |
|---|---|---|---|
| `cloudif-preview-executor.service` | Python (intocada) | 18215 | produção atual e rollback |
| `cloudif-preview-executor-go.service` | Go | 18215 | candidato no cutover |
| `cloudif-preview-executor-shadow.service` | Go | 18231 | shadow de 24 h |

O `preview-broker` continua chamando `http://10.62.91.2:18215`; nada no plano
de controle muda. A unidade Python **não é sobrescrita** nem movida, então o
rollback é parar o Go e subir a Python.

Artefatos:

- `deploy/cloudif-preview-executor-go.service`
- `deploy/cloudif-preview-executor-shadow.service`
- `deploy/preview-executor.env.example`
- `deploy/preview-executor-shadow.env.example`
- `deploy/preflight.sh` (gate read-only)
- `deploy/cutover.sh` (cutover com rollback automático em falha)
- `deploy/rollback.sh` (rollback e rehearsal)
- `deploy/lab/e2e-docker.sh`, `systemd-e2e.sh`, `shadow-e2e.sh`,
  `rollback-e2e.sh` (evidência reproduzível)

## 2. Gate de cutover

Todos os itens abaixo são obrigatórios. `preflight.sh` verifica os itens
1–6 e 8; o item 7 é revisão humana; o item 9 é a decisão de liberar tráfego.

| # | Critério | Evidência / comando | Estado |
|---:|---|---|---|
| 1 | Shadow de 24 h contínuo, sem falha, gap ≤ 5 min, versão e API Docker corretas | `preview-executor shadow-gate -ledger /var/lib/cloudif/preview-executor/shadow.jsonl -min-duration 24h -max-gap 5m -max-age 10m -require-docker-api 1.43 -expect-version 0.1.0 -out … -json` | **host-only** |
| 2 | Docker Engine API ≥ 1.43 no host; create/start usam a versão negociada | `docker version --format '{{.Server.APIVersion}}'` | **host-only** (lab: 1.52) |
| 3 | Rede `cloudif-publications` existe e imagem de artefato é rootless | `docker network inspect cloudif-publications`; `docker image inspect -f '{{.Config.User}}' <image>` | **host-only** (lab: ok) |
| 4 | Export legado íntegro: `-dry-run -json` + `-expect` iguais à contagem do SQLite; hash do export registrado | `sqlite3 -json … > export.json`; `import-legacy -dry-run -json -from export.json -expect N` | **host-only** (lab: ok) |
| 5 | Import atômico em estado vazio; nenhuma escrita parcial em erro | `go test ./internal/preview -run Import`; `import-legacy -json -state … -expect N` | ✅ laboratório |
| 6 | Unidade endurecida válida e operável: `systemd-analyze verify`, start, `/readyz`, `MemoryCurrent` < 25 MB, `kill -9` recuperado, Docker atrasado absorvido sem restart, stop gracioso | `deploy/lab/systemd-e2e.sh` | ✅ laboratório (exposure 1.5; 4,2 MB; restart e late-Docker ok) |
| 7 | Rollback ensaiado: Python volta na mesma porta, `/health` legado, SQLite byte a byte intacto | `deploy/lab/rollback-e2e.sh` | ✅ laboratório (hash inalterado) |
| 8 | D3 e D4 fechados e documentados | `CONTRACT.md` §2.6, §3, §4, DR-18 | ✅ |
| 9 | Aprovação do pai e do operador | registro na tarefa/issue | **pendente** |

Observações do gate:

- O ledger de shadow é **prova criptográfica**: cada amostra encadeia o hash da
  anterior. O gate recusa sequência quebrada, hash inválido, `run_id` misto,
  amostra falha, span < 24 h, gap > 5 min, amostra velha, versão diferente ou
  API Docker < 1.43.
- Um ledger curto **não pode** ser promovido a 24 h. O laboratório prova que o
  gate recusa a janela curta e a adulteração.
- `preflight.sh` também recusa: env file aberto, token vazio, usuário/serviço
  ausente, state dir não gravável, unidade Go já instalada/ativa, SQLite
  ilegível, menos de 100 MiB livres, shadow curto, API Docker antiga.

## 3. Procedimento de cutover

Pré-condições: gate da seção 2 completo, janela acordada com o operador,
tráfego de preview congelado no broker (o cutover não mexe no broker).

```sh
cd /opt/cloudiff/preview-executor/current   # ou o checkout de deploy
export CLOUDIFF_CUTOVER_CONFIRM=YES

./deploy/preflight.sh          # read-only; tem de terminar "All preflight checks passed."
./deploy/cutover.sh            # backup + export + import + unidade + validação
```

O que `cutover.sh` faz, em ordem:

1. `preflight.sh`; aborta antes de tocar em qualquer coisa se falhar.
2. Backup em `/var/backups/cloudiff/preview-executor/<UTC>/`:
   unidade Python, env file, SQLite (`cp` + `.backup`), hashes, app-pointer,
   lista de containers.
3. `systemctl stop cloudif-preview-executor.service` e espera parar.
4. Export `sqlite3 -json` somente leitura + contagem.
5. `import-legacy -dry-run -json -expect N`; valida `rows == N`.
6. `import-legacy -json -state …/previews.json -expect N` (uma escrita atômica);
   valida `total == N`; move estado anterior para o backup.
7. Instala release em `releases/<versão>/bin`, troca o symlink `current`
   atomicamente, instala a unidade Go e `daemon-reload`.
8. Sobe `cloudif-preview-executor-go.service` e espera `/healthz`.
9. Valida `/health` (corpo legado), `/healthz`, `/readyz` (`docker:ok`),
   `/metrics`, e um `GET /v1/previews/<id>` real do export.
10. Reexecuta `shadow-gate` contra a versão instalada e grava
    `CUTOVER-EVIDENCE.json` com hashes, import, gate, health e memória.
11. Em **qualquer** erro após o passo 3, o trap chama
    `rollback.sh --auto`.

Depois do script: liberar o tráfego de preview no broker (passo manual) e
observar por 30 min:

```sh
systemctl status cloudif-preview-executor-go.service --no-pager
curl -fsS http://10.62.91.2:18215/readyz | jq .
curl -fsS http://10.62.91.2:18215/metrics | grep -E 'cloudiff_jobs_total|cloudiff_preview_executor_previews'
systemctl show -p MemoryCurrent cloudif-preview-executor-go.service
```

## 4. Rollback

Disparadores: `/readyz` 503 persistente, 5xx no create, divergência de fio,
consumo > 25 MB, erro de import/estado, qualquer dúvida do operador.

```sh
./deploy/rollback.sh          # pede confirmação
./deploy/rollback.sh --auto   # chamado pelo cutover em falha
```

O script:

1. Para e desabilita `cloudif-preview-executor-go.service`.
2. Sobe `cloudif-preview-executor.service` (Python intocada).
3. Valida `/health` com o corpo legado (`listen_port:8080`).
4. Compara o SHA-256 do `previews.sqlite3` com o backup do cutover.
5. Preserva o JSON do Go para diagnóstico; não reimporta estado do Go no
   SQLite.

Depois do rollback: confirmar no broker que o tráfego voltou, verificar
`docker ps` para containers `cloudif-prv-*` órfãos e registrar os
`preview_id` criados durante a janela (existem só no JSON do Go).

Limite conhecido: registros criados pelo Go durante a janela de cutover não
existem no SQLite. O rollback os perde do lado Python; os containers
correspondentes pode ficar órfãos até o próximo create/remove. A janela curta
e o congelamento de tráfego reduzem isso a zero na prática.

## 5. Decisões fechadas nesta fase

| ID | Decisão | Onde |
|---|---|---|
| D1 | import valida o export inteiro, rejeita duplicados e grava uma única vez | `store.go` `ImportLegacyFile`; `main.go`; testes |
| D3 | corpo vazio/whitespace/`null` no create = `{}` → `invalid_preview_id`; `invalid_json` só para JSON inválido/não-objeto | `CONTRACT.md` §2.6/§4; `TestCreateInvalidInputs` |
| D4 | replay 201 ecoa `existing.SourceCommit` quando o request não manda header; corpo continua o subconjunto exato | `service.go`/`http.go`; `TestCreateReplayEchoesStoredCommit`; DR-18 |
| DR-13 | Engine API mínima 1.43, versão efetiva negociada em `/version` | `docker.go`; `TestDockerAPIVersionFloor`; Docker 29 real |
| systemd | duas unidades; Python nunca sobrescrita; endereço no env file | `deploy/*.service` |
| shadow | ledger hash-chain + gate que recusa < 24 h | `internal/shadow`; `shadow-e2e.sh` |

## 6. Evidência já produzida (laboratório)

- `go test ./...`, `-race`, `-shuffle`, `vet`, `gofmt`: verdes; suíte Linux
  cross-compilada também verde.
- Docker real 29.10.1 / API 1.52: create, replay 3×, GET, remove, remove
  repetido, remove ausente, root image, imagem ausente, rede ausente, start
  falho sem órfão, `docker_unavailable`, metrics e envelope de segurança
  (`ReadonlyRootfs`, `User=65532:65532`, `Tmpfs`, `Memory=134217728`,
  `PidsLimit=128`, `CapDrop=["ALL"]`, `SecurityOpt`, `RestartPolicy=no`,
  labels, sem portas).
- systemd: exposure 1.5, `MemoryCurrent=4.231.168` B, `kill -9` recuperado,
  Docker atrasado absorvido sem restart, stop gracioso.
- Linux: `VmRSS=12.744 kB` após 1000 requests keep-alive; p99 `/healthz`
  0,98 ms; p50 0,52 ms.
- Import atômico: export inválido/duplicado/`-expect` errado/destino não vazio
  não alteram o destino; sucesso grava uma vez.
- Rollback: stub Python + SQLite real, hash inalterado, `/health` legado.
- Shadow: 3 ciclos reais verdes; gate recusa janela curta e ledger adulterado.

## 7. O que ainda bloqueia o cutover

1. Ledger real de 24 h contra o Python do Forja (comando em
   `BLOCKED-HOST.md` §1).
2. Export real do SQLite do Forja com contagem e hash conferidos
   (`BLOCKED-HOST.md` §2).
3. Instalação real da unidade/usuário/diretórios no Forja e decisão
   grupo `docker` vs socket-proxy (`BLOCKED-HOST.md` §3).
4. Rollback real com a unidade Python original do Forja (`BLOCKED-HOST.md` §4).
5. Aprovação do pai e do operador.

Nenhum desses itens pode ser substituído por resultado sintético. O gate
`shadow-gate` e o `preflight.sh` falham de propósito sem eles.
