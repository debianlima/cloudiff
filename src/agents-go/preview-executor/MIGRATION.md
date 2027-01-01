# MIGRATION — preview-executor Python → Go

Fase: **implementação paralela, sem tocar em produção**. Este documento
descreve build, estado, systemd, shadow, cutover, rollback e os testes de
equivalência exigidos pelo ADR-0001. Nenhum comando aqui deve ser executado no
host de produção sem revisão do operador.

Referências: `forja-code.md` §9.1 (executores mortos após boot), §10 (contrato
mínimo), `forja-rea.md` §10–§11 (endpoints comuns, orçamento, equivalência),
ADR-0001.

## 1. Pré-requisitos

| Item | Valor |
|---|---|
| Go | 1.26.3 |
| Dependências | nenhuma (stdlib) |
| CGO | desligado (`CGO_ENABLED=0`) |
| Alvo | linux/amd64 (Forja, Ubuntu 24.04) |
| Docker | Engine API ≥ 1.43, negociada em `/version` (Docker 29 anuncia mínimo 1.44) no socket `/var/run/docker.sock` |
| Porta | 18215 (a mesma do Python) |
| Python legado | permanece instalado como rollback |

Não há SSH, segredo no código, chamada de produção ou migração de banco nesta
fase.

## 2. Build reprodutível

```sh
cd agents/preview-executor
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags '-s -w -X cloudiff.local/agents/preview-executor/internal/preview.Version=0.1.0' \
  -o bin/preview-executor ./cmd/preview-executor
sha256sum bin/preview-executor
```

Verificação local (executada nesta fase):

```
$ go test ./...        # ok
$ go test -race ./...  # ok
$ go vet ./...         # ok
$ file bin/preview-executor
ELF 64-bit LSB executable, x86-64, statically linked
$ ls -l bin/preview-executor
7.217.314 bytes  (stripped)
```

## 3. Configuração

Env file dedicado (`/etc/cloudif/preview-executor.env`, modo `0600`). O token
nunca vai para `ExecStart` nem para o journal.

```sh
# legado (uma letra F) — usado primeiro
CLOUDIF_PREVIEW_EXECUTOR_TOKEN=<segredo>
# estado transitório do Go (não é SQLite)
CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE=/var/lib/cloudif/preview-executor/previews.json
# opcionais
CLOUDIFF_PREVIEW_EXECUTOR_ADDR=10.62.91.2:18215
CLOUDIFF_PREVIEW_EXECUTOR_NETWORK=cloudif-publications
CLOUDIFF_PREVIEW_EXECUTOR_PUBLIC_BASE_URL=https://cloudiff.duckdns.org
CLOUDIFF_PREVIEW_EXECUTOR_MAX_CONCURRENT=8
```

## 4. Unidades systemd

O defeito de 2026-12-13 (`forja-code.md` §9.1) foi `Requires=docker.service` +
`After=network-online.target`: quando o Docker subiu 1min41s depois, o systemd
não tentou de novo. A unidade Go troca dependência dura por `Wants=`/`After=` +
`Restart=on-failure` com backoff. Além disso o processo **não abre o socket no
boot**: `/readyz` faz `_ping` + negociação de versão sob demanda, então um
Docker que aparece depois é absorvido sem restart. O laboratório systemd
comprova isso com um socket que só aparece após o start.

O cutover usa **duas unidades**, sem sobrescrever a unidade Python:

| Unidade | Papel | Porta |
|---|---|---|
| `cloudif-preview-executor.service` (existente) | Python legado; rollback | 18215 |
| `cloudif-preview-executor-go.service` | Go em produção após o cutover | 18215 (mesma, nunca simultânea) |
| `cloudif-preview-executor-shadow.service` | Go em shadow | 18231 |

Arquivos prontos: `deploy/cloudif-preview-executor-go.service`,
`deploy/cloudif-preview-executor-shadow.service`,
`deploy/preview-executor.env.example` e
`deploy/preview-executor-shadow.env.example`.

Hardening efetivo (medido com `systemd-analyze security` no laboratório:
**exposure 1.5 OK**): `NoNewPrivileges`, `PrivateTmp`, `PrivateDevices`,
`ProtectSystem=strict`, `ProtectHome`, `ProtectProc=invisible`,
`ProcSubset=pid`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6`,
`RestrictNamespaces`, `LockPersonality`, `MemoryDenyWriteExecute`,
`SystemCallFilter=@system-service`, `CapabilityBoundingSet=` vazio,
`MemoryMax=64M`, `TasksMax=64`. O socket exige `SupplementaryGroups=docker`; a
alternativa é um docker-socket-proxy, que permite remover o grupo.

O endereço não fica no `ExecStart`: vem de
`CLOUDIFF_PREVIEW_EXECUTOR_ADDR` no env file (`0600`, root), para que shadow,
laboratório e produção usem a mesma unidade.

Validação executada (`deploy/lab/systemd-e2e.sh`): `systemd-analyze verify` sem
erro de parse, `MemoryCurrent=4.231.168` bytes (~4 MB), `kill -9` recuperado
por `Restart=on-failure`, `/readyz` 503 → 200 quando o socket aparece sem
restart, `systemctl stop` gracioso sem restart.

## 5. Estado e migração de dados

### 5.1 Regra

O `previews.sqlite3` legado **não é alterado nem aberto pelo Go**. Durante o
shadow, o Python continua dono do SQLite e o Go usa um JSON separado. No
cutover, o Python é parado, o SQLite é exportado uma vez e o JSON vira a base
do Go. Rollback = religar o Python, que encontra o SQLite intacto.

### 5.2 Export e import (uma vez, no cutover)

O import é **atômico**: valida o export inteiro, rejeita ids duplicados,
confere `-expect`, monta o snapshot em memória e grava **uma única vez** com
temp file + `fsync` + `rename`. Qualquer erro deixa o destino intacto. O
destino deve estar vazio; `-merge` é obrigatório para importar sobre estado
existente.

```sh
# 1. parar o Python (janela curta, sem tráfego de preview)
systemctl stop cloudif-preview-executor.service

# 2. export somente leitura do estado legado + hash do arquivo
sqlite3 -json /var/lib/cloudif/preview-executor/previews.sqlite3 \
  'select * from previews;' > /root/previews-export.json
sha256sum /root/previews-export.json

# 3. validar sem escrever; -expect falha se a contagem divergir
/opt/cloudiff/preview-executor/current/bin/preview-executor \
  import-legacy -dry-run -json -from /root/previews-export.json \
  -expect "$(sqlite3 /var/lib/cloudif/preview-executor/previews.sqlite3 'select count(*) from previews;')"

# 4. importar para o estado JSON do Go (uma escrita atômica)
/opt/cloudiff/preview-executor/current/bin/preview-executor \
  import-legacy -json -from /root/previews-export.json \
  -state /var/lib/cloudif/preview-executor/previews.json -expect "$COUNT"

# 5. subir o Go
systemctl start cloudif-preview-executor-go.service
```

Saída JSON do passo 4: `rows`, `imported`, `added`, `updated`, `total`,
`export_sha256`. O `total` deve ser igual ao `COUNT` do SQLite e o hash deve
bater com o passo 2. `deploy/cutover.sh` automatiza exatamente essa sequência,
faz backup e valida o estado antes de liberar o tráfego.

O import preserva `id`, `project_slug`, `container_name`, `url`,
`created_at`, `expires_at`, `status`, `site_digest`, `artifact_image_id` e
`immutable_source_digest`. `source_commit` nasce vazio (o SQLite legado não
tem essa coluna); o primeiro replay com header GitOps o adota.

### 5.3 Divergência aceitável

O JSON é cache de identidade, não fonte de verdade. Se o arquivo for perdido,
basta repetir o export/import a partir do SQLite de rollback enquanto ele
existir; depois do cutover, a fonte é Docker + portal.

## 6. Shadow (obrigatório antes do cutover)

O shadow tem duas partes: o Go rodando em paralelo **sem tráfego de gateway**
e um ledger de paridade que prova 24 h contínuas sem divergência. O harness
`preview-executor shadow` faz ciclos contra Python (:18215) e Go (:18231),
compara status, headers, JSON normalizado (ids/URLs/tempos) e o envelope de
segurança do container (nome, user, read-only, tmpfs, memória, pids, capdrop,
security-opt, restart, rede, portas, labels), e grava um JSONL encadeado por
SHA-256. O `shadow-gate` recusa qualquer janela menor que 24 h, com gaps acima
do intervalo ou com amostra falha.

1. Suba o Go em :18231 com estado próprio (unidade shadow ou processo):

   ```sh
   CLOUDIFF_PREVIEW_EXECUTOR_ADDR=10.62.91.2:18231 \
   CLOUDIFF_PREVIEW_EXECUTOR_STATE_FILE=/var/lib/cloudif/preview-executor/shadow.json \
   ./preview-executor serve
   ```

2. Descubra uma imagem rootless real e um digest do laboratório:

   ```sh
   IMAGE=$(docker image inspect -f '{{.Id}}' <artifact-rootless>)
   DIGEST=$(printf 'b%.0s' $(seq 1 64))
   COMMIT=$(printf 'c%.0s' $(seq 1 40))
   ```

3. Rode o soak de 24 h (intervalo 5 min; o ledger não pode ter buracos):

   ```sh
   preview-executor shadow \
     -legacy http://10.62.91.2:18215 -candidate http://10.62.91.2:18231 \
     -legacy-token "$LEGACY_TOKEN" -candidate-token "$GO_TOKEN" \
     -project atalhos-cloudif-iff1860746 -image "$IMAGE" -digest "$DIGEST" \
     -commit "$COMMIT" -interval 5m -duration 24h \
     -ledger /var/lib/cloudif/preview-executor/shadow.jsonl \
     -docker unix:///var/run/docker.sock -network cloudif-publications
   ```

   Tokens vêm de `CLOUDIFF_SHADOW_LEGACY_TOKEN`/`..._CANDIDATE_TOKEN` por
   preferência; flags existem para laboratório.

4. Feche o gate (também roda dentro de `deploy/preflight.sh`):

   ```sh
   preview-executor shadow-gate \
     -ledger /var/lib/cloudif/preview-executor/shadow.jsonl \
     -min-duration 24h -max-gap 5m -max-age 10m \
     -require-docker-api 1.43 -expect-version 0.1.0 \
     -out /var/backups/cloudiff/preview-executor/shadow-gate.json -json
   ```

   `PASS` exige: hash chain íntegro, todas as amostras verdes, span ≥ 24 h,
   nenhum gap > 5 min, última amostra recente, versão do candidato igual à
   instalada e API Docker ≥ 1.43 em todas as amostras.

5. Deixe o Go rodando 24 h em paralelo, sem tráfego de gateway. O estado do
   shadow é separado; nada de rota é alterado.

O laboratório executa `deploy/lab/shadow-e2e.sh` com dois processos Go em
papéis legacy/candidate por 3 ciclos, prova o PASS com janela curta, prova que
o mesmo ledger é recusado como 24 h e prova a detecção de adulteração. O
ledger real de 24 h **não pode ser encurtado nem sintetizado** para o cutover;
é o bloqueio host-only em `BLOCKED-HOST.md`.

## 7. Cutover

Pré-condições: contrato revisado, `go test`/`go vet` verdes, shadow de 24 h
sem divergência, export/import ensaiado, rollback testado, aprovações. O
procedimento completo, com gate e evidência, está em **`CUTOVER.md`** e é
executado por `deploy/cutover.sh`; o gate read-only é `deploy/preflight.sh`.

Resumo:

```sh
# 0. preflight read-only (24h ledger, Docker API, SQLite, unidade, permissões)
./deploy/preflight.sh

# 1. executa backup, export, import atômico, instala release+unidade,
#    sobe o Go e valida /health, /healthz, /readyz, GET e /metrics.
#    Em qualquer falha, chama deploy/rollback.sh --auto.
CLOUDIFF_CUTOVER_CONFIRM=YES ./deploy/cutover.sh
```

O `preview-broker` não muda: continua chamando
`http://10.62.91.2:18215` com `Host: cloudif-preview-executor.internal`.
A unidade Python não é sobrescrita; `cloudif-preview-executor-go.service`
sobe na mesma porta depois que a Python para.

## 8. Rollback

```sh
./deploy/rollback.sh          # confirmação interativa
./deploy/rollback.sh --auto   # usado pelo cutover em falha
```

O script para e desabilita a unidade Go, sobe a unidade Python intacta,
valida `/health` (corpo legado) e confere que o `previews.sqlite3` não mudou
(compara com o backup do cutover). O estado JSON do Go é preservado para
diagnóstico; nenhum registro novo do Go é importado de volta no SQLite.

Ensaio executado no laboratório (`deploy/lab/rollback-e2e.sh`): stub legado
com SQLite real → export → import atômico → Go servindo o registro importado →
`rollback.sh --auto` → Python ativo, `/health` legado e hash do SQLite
inalterado (`8aaa7e8c…`). O mesmo ensaio prova que `preflight.sh` e
`shadow-gate` recusam uma janela curta.

## 9. Testes de equivalência (mapeados)

| Teste | Como executar | Aceite |
|---|---|---|
| Contrato HTTP | `go test ./... -run 'Test.*Wire'` + replay contra Python | status, chaves e tipos idênticos |
| Idempotência | 3× `POST /v1/previews` com mesmo id | 1 container, 3× 201, `idempotent:true` nas 2ª/3ª |
| Falha de Docker | derrubar o daemon no laboratório | 503 `docker_unavailable` ou 500 `container_create_failed`, sem estado parcial |
| Rede ausente | remover `cloudif-publications` no laboratório | 400 `network_not_found`, sem create |
| Timeout de dependência | proxy que atrasa 30 s | erro tipado, sem vazamento de goroutine |
| Crash/restart | `kill -9` durante create | reinício converge; rollback best-effort reduziu órfãos |
| Concorrência | 10 creates simultâneos | semáforo respeitado; excedente 503 + `Retry-After: 1` |
| Header GitOps | create com `X-CloudIFF-Source-Commit` | header ecoado; GET devolve o commit; commit divergente = 409 |
| Import atômico | export com linha inválida/duplicada, `-expect` errado, destino não vazio | exit 1 e destino byte a byte intacto; nenhuma escrita parcial |
| Shadow/gate | `shadow` 3 ciclos + `shadow-gate` | ledger hash-chain verde; janela curta recusada como 24 h; adulteração detectada |
| Rollback | `rollback-e2e.sh` | Python ativo, `/health` legado, hash do SQLite inalterado |
| Regressão de borda | W1 `307 → /login?path=/ → 200` | inalterado (fora do executor) |

Comandos locais desta fase:

```sh
go test ./... -count=1
go test -race ./... -count=1
go vet ./...
```

## 10. Observabilidade e orçamento

Scrape de `:18215/metrics`. Alertas mínimos sugeridos:

- `up == 0` por 2 min;
- `cloudiff_preview_executor_requests_total{code=~"5.."}` crescendo;
- `cloudiff_preview_executor_previews{status="active"}` acima do esperado
  (previews órfãos);
- `cloudiff_preview_executor_inflight` > 0 por muito tempo;
- `cloudiff_jobs_total{role="preview",result="busy"}` crescendo.

| Recurso | Alvo | Como verificar |
|---|---|---|
| RSS | < 25 MB | `systemctl show -p MemoryCurrent cloudif-preview-executor-go` (lab: 4,2 MB idle, 12,7 MB VmRSS sob 1000 req) |
| p99 `/healthz` | < 20 ms | histograma `..._request_duration_seconds` (lab Linux: 0,98 ms em keep-alive) |
| p99 create (aceite) | < 100 ms + `docker create/start` | mesmo histograma |
| Concorrência | 1 create por preview; semáforo global | `busy` + `Retry-After` |
| Crescimento de estado | 0 por request além do registro | tamanho do JSON |

## 11. Riscos e pendências

1. **Reconciliação de órfãos**: labels novas permitem um sweeper futuro; não
   implementado nesta fase. O rollback best-effort cobre falhas imediatas.
2. **Estado JSON**: não é transacional entre processos; apenas um processo Go
   por arquivo. Não compartilhar o arquivo entre instâncias.
3. **Usuário dedicado**: exige grupo `docker` ou socket-proxy; decisão de
   infraestrutura no cutover.
4. **`source_commit` no GET**: o broker atual não lê esse campo; é aditivo.
5. **Sem SQLite**: o histórico de idempotência pré-cutover vem do export; o
   Go não escreve no banco legado.
6. **Docker API**: o cliente exige ≥ 1.43 e negocia a versão em `/version`;
   validar no host (`docker version --format '{{.Server.APIVersion}}'`). Se o
   daemon anunciar mínimo > máximo (impossível) ou < 1.43, `/readyz` falha.
7. **Health público do preview**: o header `X-CloudIFF-Source-Commit` no
   `/health` do app é do gateway/app; o executor apenas registra e devolve o
   commit associado.
8. **Ledger de shadow**: um arquivo por execução/run; não compartilhar entre
   processos. O gate valida hash chain, sequência e run id único.

## 12. Definição de pronto

- [x] `go test ./...` e `go vet ./...` passam; `-race` passa;
- [x] build estático linux/amd64 e arm64 (`CGO_ENABLED=0`, 7,4 MB / 6,8 MB);
- [x] contrato de fio e diferenças documentados (CONTRACT.md), D3/D4 fechados;
- [x] import legado atômico com `-expect` e recusa de duplicados/destino sujo;
- [x] Docker Engine real exercitado (create/replay/get/remove/facts/erros);
- [x] unidade systemd endurecida verificada e executada em laboratório;
- [x] rollback ensaiado com SQLite real e hash inalterado;
- [x] harness de shadow + gate de 24 h implementados e exercitados;
- [ ] shadow de 24 h contra o Python real no Forja (host-only);
- [ ] import do export real do Forja com contagem conferida (host-only);
- [ ] aprovação do pai e do operador antes do cutover.

Itens host-only e comandos reproduzíveis: **`BLOCKED-HOST.md`**. Procedimento
gateado: **`CUTOVER.md`**.
