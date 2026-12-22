# BLOCKED-HOST — preview-executor

Itens que **não podem** ser fechados nesta máquina de trabalho porque exigem o
host Forja, a janela de 24 h ou a aprovação do operador. Todos os comandos
abaixo são reproduzíveis, read-only ou protegidos por confirmação. Nenhum
segredo deve aparecer na linha de comando, no shell history ou no journal.

O laboratório já provou o mecanismo (Docker real, import atômico, systemd,
rollback e harness de shadow). O que falta é a execução contra o Python e o
SQLite reais do Forja; resultados sintéticos não substituem estes itens.

## 1. Shadow real de 24 h (Python × Go)

Pré-requisitos: unidade shadow instalada, env shadow com token de laboratório,
imagem de artefato rootless existente no daemon e rede `cloudif-publications`.

```sh
# no host Forja, como root
install -d -m 0750 -o cloudif-preview -g cloudif-preview \
  /var/lib/cloudif/preview-executor-shadow
install -m 0644 deploy/cloudif-preview-executor-shadow.service \
  /etc/systemd/system/cloudif-preview-executor-shadow.service
install -m 0600 deploy/preview-executor-shadow.env.example \
  /etc/cloudif/preview-executor-shadow.env
# editar o env: token, addr 10.62.91.2:18231, state em ...-shadow/previews.json
systemctl daemon-reload
systemctl start cloudif-preview-executor-shadow.service
curl -fsS http://10.62.91.2:18231/readyz | jq .   # {"ok":true,...,"docker":"ok"}

# escolher um artefato real já registrado, sem criar nada novo
IMAGE=$(sqlite3 -json /var/lib/cloudif/preview-executor/previews.sqlite3 \
  "select artifact_image_id from previews where status='active' order by created_at desc limit 1;" \
  | jq -r '.[0].artifact_image_id')
DIGEST=$(sqlite3 -json /var/lib/cloudif/preview-executor/previews.sqlite3 \
  "select immutable_source_digest from previews where status='active' order by created_at desc limit 1;" \
  | jq -r '.[0].immutable_source_digest')
PROJECT=$(sqlite3 -json /var/lib/cloudif/preview-executor/previews.sqlite3 \
  "select project_slug from previews where status='active' order by created_at desc limit 1;" \
  | jq -r '.[0].project_slug')
COMMIT=$(printf 'c%.0s' $(seq 1 40))   # proveniência fixa do soak; não é deploy

export CLOUDIFF_SHADOW_LEGACY_TOKEN="$(grep -E '^CLOUDIF_PREVIEW_EXECUTOR_TOKEN=' \
  /etc/cloudif/preview-executor.env | cut -d= -f2-)"
export CLOUDIFF_SHADOW_CANDIDATE_TOKEN="$(grep -E '^CLOUDIF_PREVIEW_EXECUTOR_TOKEN=' \
  /etc/cloudif/preview-executor-shadow.env | cut -d= -f2-)"
export IMAGE DIGEST PROJECT COMMIT
export BIN=/opt/cloudiff/preview-executor/current/bin/preview-executor
export SHADOW_LEDGER=/var/lib/cloudif/preview-executor/shadow.jsonl

# abrir uma sessão persistente e repetir os exports dentro dela
tmux new -s preview-shadow
# dentro do tmux:
#   export CLOUDIFF_SHADOW_LEGACY_TOKEN=... CLOUDIFF_SHADOW_CANDIDATE_TOKEN=...
#   export IMAGE=... DIGEST=... PROJECT=... COMMIT=...
#   export BIN=/opt/cloudiff/preview-executor/current/bin/preview-executor
#   export SHADOW_LEDGER=/var/lib/cloudif/preview-executor/shadow.jsonl
#   deploy/run-shadow-soak.sh
```

Aceite (após ≥ 24 h, com o processo ainda rodando ou encerrado por duração):

```sh
/opt/cloudiff/preview-executor/current/bin/preview-executor shadow-gate \
  -ledger /var/lib/cloudif/preview-executor/shadow.jsonl \
  -min-duration 24h -max-gap 5m -max-age 10m \
  -require-docker-api 1.43 -expect-version 0.1.0 \
  -out /var/backups/cloudiff/preview-executor/shadow-gate.json -json
```

Saída obrigatória: `"ok": true`, `samples` ≥ 287, `failures: 0`,
`span_seconds` ≥ 86400, `max_gap_seconds` ≤ 300, `docker_api_version` ≥ 1.43.
Qualquer `reasons` não vazio bloqueia o cutover. Se o Python responder
`invalid_json` no corpo vazio (D3), o gate falha na amostra
`negative.empty_create_body`: nesse caso a decisão D3 deve ser revista com o
operador antes de qualquer cutover, não mascarada no harness.

## 2. Export real e contagem do SQLite

Executar **antes** de parar o Python, em modo somente leitura, para conferir a
contagem e o hash. O import definitivo só acontece dentro de `cutover.sh`.

```sh
DB=/var/lib/cloudif/preview-executor/previews.sqlite3
OUT=/var/backups/cloudiff/preview-executor/preflight-export.json
install -d -m 0700 /var/backups/cloudiff/preview-executor
sqlite3 -json "$DB" 'select * from previews;' > "$OUT"
chmod 0600 "$OUT"
sha256sum "$OUT"
sqlite3 "$DB" 'select count(*) from previews;'
/opt/cloudiff/preview-executor/current/bin/preview-executor import-legacy \
  -dry-run -json -from "$OUT" \
  -expect "$(sqlite3 "$DB" 'select count(*) from previews;')"
```

Aceite: `rows` e `total` iguais à contagem do SQLite; exit 0; `export_sha256`
registrado. Se houver id duplicado ou linha inválida, o comando falha e o
cutover não começa. **Não** importar para `previews.json` de produção neste
passo; o destino é temporário e o cutover recusa destino não vazio.

## 3. Instalação real de usuário, diretórios e unidade

Decisão de infraestrutura: usuário dedicado com `SupplementaryGroups=docker`
(como a unidade proposta) **ou** docker-socket-proxy. O laboratório usou o
grupo `docker`; se o Forja não permitir, a unidade precisa do proxy antes do
cutover.

```sh
getent group cloudif-preview || groupadd --system cloudif-preview
id -u cloudif-preview >/dev/null 2>&1 || useradd --system \
  --gid cloudif-preview --home-dir /var/lib/cloudif/preview-executor \
  --no-create-home --shell /usr/sbin/nologin cloudif-preview
install -d -m 0755 /opt/cloudiff/preview-executor/releases
install -d -m 0750 -o cloudif-preview -g cloudif-preview \
  /var/lib/cloudif/preview-executor
install -d -m 0700 /etc/cloudif
install -m 0600 deploy/preview-executor.env.example /etc/cloudif/preview-executor.env
# editar o env: token legado, addr 10.62.91.2:18215, state, rede, base URL
install -m 0644 deploy/cloudif-preview-executor-go.service \
  /etc/systemd/system/cloudif-preview-executor-go.service
systemd-analyze verify /etc/systemd/system/cloudif-preview-executor-go.service
systemctl daemon-reload
```

Aceite: `systemd-analyze verify` sem erro de parse; `stat -c '%a'` do env file
`600`; `getent group docker`; socket `/run/docker.sock` acessível pelo grupo;
`systemctl cat cloudif-preview-executor-go.service` mostra a unidade nova.
Não iniciar a unidade Go ainda (a Python está na porta).

## 4. Rollback real com a unidade Python original

O laboratório ensaiou com um stub; no Forja o ensaio usa a unidade Python
real e o SQLite real. Fazer em janela acordada, sem tráfego de preview.

```sh
# 1. registrar a unidade e o estado atuais
systemctl status cloudif-preview-executor.service --no-pager
systemctl cat cloudif-preview-executor.service > /root/legacy-unit.txt
sha256sum /var/lib/cloudif/preview-executor/previews.sqlite3

# 2. subir o Go em :18231 (shadow) e validar sem tocar na produção
systemctl start cloudif-preview-executor-shadow.service
curl -fsS http://10.62.91.2:18231/readyz | jq .

# 3. ensaio de rollback propriamente dito só depois do cutover autorizado:
#    ./deploy/rollback.sh
#    comparar o hash do SQLite e /health legado
```

Aceite: Python ativo, `/health` com `listen_port:8080`, hash do SQLite igual
ao registrado, unidade Go parada/desabilitada. Se o hash divergir, parar e
escalar; não apagar backup.

## 5. Aprovação e liberação de tráfego

O cutover só começa com `CLOUDIFF_CUTOVER_CONFIRM=YES` e aprovação explícita
do pai e do operador. A liberação de tráfego no `preview-broker` é manual e
posterior ao `cutover.sh`; o script não altera o broker. Observar 30 min:
`/readyz`, `cloudiff_jobs_total{result="busy"|"failed"}`, contagem de previews,
`MemoryCurrent`, e um create/remove real de laboratório via broker.

## 6. O que já está provado localmente (não repetir no host sem necessidade)

- Docker real (29.10.1 / API 1.52): create, replay 3×, GET, remove, remove
  repetido, remove ausente, root image, imagem ausente, rede ausente, start
  falho sem órfão, `docker_unavailable`, métricas e `docker inspect` completo.
- Descoberta e correção: cliente fixo em `v1.43` é rejeitado pelo Docker 29
  (mínimo 1.44); a versão agora é negociada em `/version`, com piso 1.43.
- Import atômico: export inválido/duplicado/`-expect` errado/destino não vazio
  não alteram o destino; sucesso = uma escrita + `fsync` + `rename`.
- systemd: exposure 1.5, 4,2 MB `MemoryCurrent`, `kill -9` recuperado,
  Docker atrasado absorvido sem restart, stop gracioso.
- Linux: `VmRSS=12.744 kB` sob 1000 requests keep-alive, p99 `/healthz`
  0,98 ms.
- Rollback com SQLite real (stub Python) e hash inalterado.
- Shadow harness: 3 ciclos reais verdes; gate recusa janela curta e
  adulteração.

Referências: `CUTOVER.md` (gate/rollback), `MIGRATION.md` §6–§8,
`VALIDATION.md` §9.
