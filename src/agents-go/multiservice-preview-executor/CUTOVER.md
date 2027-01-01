# CUTOVER — multiservice-preview-executor (Python → Go)

Gate de substituição da unidade `cloudif-multiservice-preview-executor.service`
(porta `10.62.91.2:18227`, mesmo `EnvironmentFile`, mesmo broker).

Este documento é **operacional**: cada item do gate tem comando, artefato e
critério de aprovação. Nada aqui foi executado no host da forja. Rollback está na
§7 e é obrigatório ensaiar antes do cutover.

- Contrato de fio: [`CONTRACT.md`](CONTRACT.md) (congelado; §9 lista as diferenças declaradas)
- Migração e unit systemd: [`MIGRATION.md`](MIGRATION.md)
- Pendências de contrato do release real: [`BLOCKED-HOST.md`](BLOCKED-HOST.md)
- Evidência de equivalência: [`shadow/out/report.md`](shadow/out/report.md)

## 1. Veredito de partida

| Dimensão | Estado |
|---|---|
| Qualidade do binário (fmt/vet/test/race/cobertura/build estático) | **aprovado** |
| Contrato de fio da referência local (362 linhas) | **aprovado** — 67 casos de shadow |
| Efeitos Docker (rede interna, hardening, loopback, labels, aliases) | **aprovado** — comparados lado a lado no shadow |
| Extensões do release `u47` (`/v1/workspace-bridges`, Mongo, `env-file`, segredos, `runtime_variables`) | **não implementadas** — sem contrato (`BLOCKED-HOST.md`) |

Consequência: **cutover de produção é NO-GO por escopo de contrato**, não por
qualidade. Existem dois caminhos, e o operador escolhe explicitamente (§4).

## 2. Gate de entrada (G0–G8)

Nenhuma fase começa sem o gate anterior verde. Cada item é reproduzível nesta
máquina; o host só entra nas fases 2+.

| # | Item | Comando / artefato | Critério |
|---:|---|---|---|
| G0 | Árvore limpa e compilável | `gofmt -l .` · `go vet ./...` · `go build ./...` | sem saída, exit 0 |
| G1 | Suíte determinística | `go test -count=1 ./...` | 0 falhas |
| G2 | Concorrência | `go test -count=1 -race ./...` (Linux/CI) | 0 data race |
| G3 | Independência de ordem | `go test -count=1 -shuffle=on ./...` | 0 falhas |
| G4 | Cobertura | `go test -coverpkg=./... -coverprofile=cover.out ./...` · `go tool cover -func=cover.out \| tail -1` | ≥ 83 % (baseline da onda) |
| G5 | Equivalência shadow | `cd shadow && python shadow.py` · artefato `shadow/out/report.md` | `failures: 0`, nenhum `MISMATCH`/`CONTRACT-FAIL`; diferenças só nas declaradas §9 |
| G6 | Efeitos de isolamento | dentro do G5 (`effects` por caso) | rede `internal=true`, `host_ip=127.0.0.1`, porta efêmera, `read_only`, `cap_drop=ALL`, `no-new-privileges`, `pids=256`, `mem=512MiB`, `nano_cpus=1e9`, `restart=no`, `tmpfs=/tmp:rw,noexec,nosuid,size=64m`, labels `org.cloudiff.*`, alias = serviço |
| G7 | Build de entrega | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o mpe ./cmd/multiservice-preview-executor` · `sha256sum mpe` · `file mpe` | ELF estático, `sha256` registrado no ticket de cutover |
| G8 | Escopo de contrato | `BLOCKED-HOST.md` §2 respondido pelo operador **ou** decisão registrada do caminho condicional (§4); smoke do gate: `cd shadow && python smoke_strict.py` | `SMOKE OK` — `STRICT=1` recusa a extensão `u47` com 422 antes de qualquer efeito, modo default mantém o legado e incrementa o contador |

G5 é o gate que autoriza falar em "equivalente": ele roda o binário Go **e** o
Python de referência contra a mesma matriz, cada um com seu próprio Docker falso
em processo (sem daemon, sem imagem, sem segredo, sem rede externa), e compara
status, headers, corpo JSON normalizado e **estado Docker resultante**. Um caso
com diferença não declarada derruba o gate com exit 2.

## 3. Fases

### Fase 1 — laboratório (obrigatória)

1. Subir o binário com estado e token próprios:
   ```bash
   CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST=127.0.0.1 \
   CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT=18237 \
   CLOUDIF_PREVIEW_EXECUTOR_TOKEN="$LAB_TOKEN" \
   CLOUDIF_PREVIEW_EXECUTOR_STATE=/var/lib/cloudiff/multiservice-preview-executor-lab/previews.json \
   CLOUDIF_PREVIEW_STRICT_PAYLOAD=1 \
   DOCKER_HOST=unix:///var/run/docker.sock \
   ./mpe
   ```
2. Replay de payloads reais gravados do broker (sem segredos): comparar status,
   chaves, tipos e efeitos Docker contra o Python.
3. Idempotência: mesmo payload 3× → 1 rede, N containers, 2ª/3ª com
   `idempotent:true`.
4. `kill -9` durante `docker run` + retry com o mesmo `preview_id` → containers
   do prefixo removidos, sem duplicação.
5. Docker parado → `POST` devolve `502 docker_operation_failed`; `/readyz` 503.
6. Proxy: `cookie`/`authorization` não chegam ao upstream; `X-Forwarded-Prefix`
   correto; 410 após TTL; resposta > 2 MiB → 502.
7. **Gate de deriva**: `curl -s localhost:18237/metrics | grep unsupported_payload_fields`
   tem de ficar em zero depois do replay. Qualquer incremento = o broker usa uma
   extensão do `u47` → **parar** e voltar ao `BLOCKED-HOST.md`. O comportamento do
   gate em si é reproduzível sem daemon: `python shadow/smoke_strict.py`.

### Fase 2 — canary de tráfego (sem produção pública)

O broker aceita `CLOUDIF_PREVIEW_EXECUTOR_URL`. Em janela acordada:

1. Go em `10.62.91.2:18237`, estado isolado, `CLOUDIF_PREVIEW_STRICT_PAYLOAD=1`.
2. Apontar o broker para `:18237` **apenas para um projeto de teste**.
3. Criar/consultar/remover preview pelo portal; comparar com o Python.
4. Reverter `CLOUDIF_PREVIEW_EXECUTOR_URL` para `:18227`.

Nunca rodar Go e Python no mesmo `preview_id`/rede ao mesmo tempo: os efeitos
Docker seriam duplicados.

### Fase 3 — cutover da unit

```bash
systemctl stop cloudif-multiservice-preview-executor.service   # Python
install -m 0755 mpe /opt/cloudiff/multiservice-preview-executor/releases/<versão>/multiservice-preview-executor
ln -sfn releases/<versão> /opt/cloudiff/multiservice-preview-executor/current
systemctl daemon-reload
systemctl start cloudif-multiservice-preview-executor.service  # Go
curl -sS http://10.62.91.2:18227/health
curl -sS http://10.62.91.2:18227/readyz
systemctl show -p MemoryCurrent,MainPID cloudif-multiservice-preview-executor
```

`CLOUDIF_PREVIEW_STRICT_PAYLOAD` fica **ligado** até o fim da Fase 4 quando o
caminho condicional (§4) for o escolhido; no caminho completo (P0 1–3 fechados)
ele pode ficar desligado.

### Fase 4 — observação (24 h)

| Sinal | Critério |
|---|---|
| `cloudiff_executor_requests_total{code=~"5.."}` | sem 5xx inesperado (só `docker_operation_failed`/`preview_executor_failed` explicados) |
| `cloudiff_executor_unsupported_payload_fields_total` | **zero** no período |
| `cloudiff_executor_unsupported_route_requests_total` | **zero** no período (rota u47-only chamada pelo broker) |
| `cloudiff_executor_previews{status}` | coerente com `docker ps` |
| `journalctl -u cloudif-multiservice-preview-executor -o json` | `request_id` por request, sem corpo de request e sem token |
| TTL | preview expirado some em ≤ 10 s após `expires_at`; proxy responde 410 |
| Memória | `MemoryCurrent` ≤ 25 MB em repouso (meta do ADR); ajustar `MemoryMax` |

## 4. Caminho condicional (quando o contrato do `u47` não vier)

Só é permitido se **todas** as condições abaixo forem verdadeiras e registradas
no ticket:

1. G5–G7 verdes.
2. `CLOUDIF_PREVIEW_STRICT_PAYLOAD=1` na Fase 2 e na Fase 4.
3. Fase 1 §3.7 com **zero** incrementos em 24 h de tráfego do projeto de teste.
4. Fase 2 sem nenhum `422 unsupported_contract_field`.
5. O operador aceita por escrito que, se um `422 unsupported_contract_field`
   aparecer em produção, o rollback da §7 é imediato.

Nesse caminho, o binário Go **recusa** payload com extensão do `u47` em vez de
ignorar. É deliberadamente mais restritivo que o Python: um preview sem as
variáveis/segredos aprovados é pior que um preview recusado.

## 5. Configuração

| Variável | Default | Nota |
|---|---|---|
| `CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST` / `_PORT` | `10.62.91.2` / `18227` | idênticos ao legado |
| `CLOUDIF_PREVIEW_EXECUTOR_TOKEN` | — | mesmo `EnvironmentFile`; vazio ⇒ 401 fail-closed |
| `CLOUDIF_PREVIEW_EXECUTOR_STATE` | `/var/lib/cloudif/multiservice-preview-executor/previews.json` | JSON atômico `0600`; `CLOUDIF_PREVIEW_EXECUTOR_DB` legado é aceito e convertido para o JSON no mesmo diretório |
| `CLOUDIF_PREVIEW_MAX_CONCURRENT_CREATES` | `4` | `0` desliga o semáforo |
| `CLOUDIF_PREVIEW_PROBE_TIMEOUT_SECONDS` | `75` | probe concorrente |
| `CLOUDIF_PREVIEW_EXPIRE_INTERVAL_SECONDS` | `10` | loop de TTL |
| `CLOUDIF_PREVIEW_STATE_RETENTION_HOURS` | `168` | poda de linhas terminais |
| `CLOUDIF_PREVIEW_STRICT_PAYLOAD` | `0` | gate de deriva (§4) |

Nenhum valor de token é logado ou gravado; `token_configured=true/false` é o
único sinal.

## 6. Verificação pós-cutover (5 min)

```bash
curl -fsS http://10.62.91.2:18227/healthz                      # 200
curl -fsS http://10.62.91.2:18227/health | jq .previews        # contagem por status
curl -fsS http://10.62.91.2:18227/readyz | jq .checks          # docker/state ok
curl -s -o /dev/null -w '%{http_code}\n' http://10.62.91.2:18227/v1/previews  # 401
curl -fsS http://10.62.91.2:18227/metrics | grep -E 'unsupported_payload_fields|previews\{'
docker ps --filter 'name=cloudif-pv-' --format '{{.Names}}' | head
```

Critério: `readyz` com `docker=ok` e `state=ok`, `401` sem token, contadores de
deriva em zero, containers de preview existentes intactos.

## 7. Rollback (ensaiar antes do cutover)

```bash
systemctl stop cloudif-multiservice-preview-executor.service     # Go
ln -sfn <release-anterior> /opt/cloudiff/multiservice-preview-executor/current
systemctl start cloudif-multiservice-preview-executor.service     # Python (unit antiga)
```

Tempo alvo: **< 60 s** (parada graciosa = 30 s no pior caso).

O que **não** volta sozinho:

1. `previews.json` não é lido pelo Python (`previews.db`), e o Go não lê o
   SQLite. Previews criados na janela Go continuam running no Docker e ficam
   órfãos para o Python — listar e remover:
   ```bash
   docker ps -a --filter 'name=cloudif-pv-' --format '{{.Names}}'
   docker ps -a --filter 'name=cloudif-pv-' --format '{{.Names}}' | xargs -r docker rm -f
   docker network ls --filter 'name=cloudif-pv-' --format '{{.Name}}' | xargs -r docker network rm
   ```
2. O broker não precisa ser tocado no cutover normal (porta e token iguais); se
   a Fase 2 tiver apontado `CLOUDIF_PREVIEW_EXECUTOR_URL` para `:18237`,
   restaurar `:18227`.
3. `CLOUDIF_PREVIEW_STRICT_PAYLOAD` só existe no binário Go; não há nada a
   desfazer no Python.

## 8. Gatilhos de abortar o cutover

| Sinal | Ação |
|---|---|
| Qualquer `422 unsupported_contract_field` em produção | rollback imediato (§7) — o broker usa extensão do `u47` |
| `5xx` inesperado em `/v1/previews` por > 2 min | rollback |
| `readyz` em 503 por Docker com o daemon vivo | rollback e investigar |
| Preview criado sem containers (`docker ps` vazio para o `preview_id`) | rollback |
| `MemoryCurrent` > 256 MB ou OOM kill | rollback e revisar `MemoryMax` |
| Divergência de `containersRemoved`/`status` relatada pelo broker | pausar, coletar payload, comparar com o shadow |

## 9. Matriz de decisão

| Situação | Veredito |
|---|---|
| P0 1–3 fechados com contrato do host + G0–G8 verdes | **GO** para Fase 3 |
| P0 1–3 abertos + §4 aceito + Fase 1/2 verdes com deriva zero | **GO condicional** para Fase 3 com `STRICT=1` |
| P0 1–3 abertos + §4 não aceito | **NO-GO** (permanece em shadow/lab) |
| Qualquer G0–G7 vermelho | **NO-GO** |

## 10. Evidências a anexar ao ticket

- `shadow/out/report.md` e `shadow/out/report.json` (casos, vereditos, diferenças declaradas)
- `sha256sum` do binário e das duas saídas de build (`amd64`, `arm64`)
- `go test -cover` (percentual e `cover.out`)
- saída de `systemctl show -p MemoryCurrent,MainPID` ao fim da Fase 4
- trecho de `journalctl` de uma criação e de uma remoção (sem token, sem corpo)

## 11. Scripts desta retomada (não executados no host)

`deploy/` traz a unit endurecida (`cloudif-multiservice-preview-executor.service`,
mesmo nome, `Environment=CLOUDIF_PREVIEW_STRICT_PAYLOAD=1`), `preflight.sh`
(read-only), `cutover.sh` (backup da unit legada/estado, release imutável +
ponteiro, validação de `/healthz` `/readyz` `/health` `/metrics`, 401, contadores
de deriva em zero e, no caminho condicional, `STRICT=1` lido de
`/proc/<pid>/environ`; erro ⇒ `rollback.sh --auto`), `rollback.sh` (restaura o
fragmento legado e o ponteiro, sobe o Python, valida `/health` e 401, lista
órfãos de `previews.json`; `CLEANUP_GO_PREVIEWS=1` remove só os containers
registrados no estado) e `host-readonly-evidence.sh` (coletor read-only do
`BLOCKED-HOST.md` §4). Ver `deploy/README.md`.

Critério de abortar adicional (Fase 4): qualquer incremento de
`cloudiff_executor_unsupported_route_requests_total` ⇒ rollback §7.
