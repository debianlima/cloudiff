# komodo-agent — DECOMMISSION (remoção final do sidecar 18097)

**Status desta cópia:** script e checklist implementados e testados localmente
(`deploy/tests/decommission-selftest.sh`); **nada foi executado em produção**.
O catálogo desta cópia ainda está em **66/36/30** (30 rotas 501), portanto os
gates G1/G4 do script **falham de propósito** aqui. A execução real só deve
ocorrer depois que os itens de porte 1–7 estiverem integrados e o binário
candidato anunciar **66/66 rotas implementadas**.

Artefatos:

| Arquivo | Papel |
|---|---|
| `deploy/komodo-decommission.sh` | gates + cutover + rollback + arquivamento read-only |
| `deploy/komodo_decommission_gate.py` | validação JSON determinística dos gates (rotas, config, métricas, readyz, shadow, relatório de backfill, snapshot SQLite) |
| `deploy/komodo_decommission_reconcile.py` | reconciliação read-only SQLite legado × PostgreSQL (`deployments`, `integrations`, ... opcional) |
| `deploy/routes-66.txt` | baseline congelado dos 66 pares método+path (validado por `TestDecommissionRouteBaselineMatchesCatalog`) |
| `deploy/tests/decommission-selftest.sh` | autoteste com fixtures locais (49 verificações) |

## 1. Topologia a desmontar

| Componente | Nome/paths | Ação no decommission |
|---|---|---|
| Go primário | `cloudif-komodo-agent-go.service`, porta `10.62.91.2:18098`, env `/etc/cloudif/komodo-agent-go.env` | permanece; remove `KOMODO_AGENT_LEGACY_URL/TOKEN`; valida 66/66 |
| Sidecar Python legado | `komodo-agent-legacy-sidecar.service`, loopback `127.0.0.1:18097`, env `/etc/cloudif/komodo-agent-legacy.env` | `stop` + `disable`; porta 18097 fechada |
| Go shadow | `cloudif-komodo-agent-go-shadow.service`, `127.0.0.1:18099` | usado no gate G3; `stop` ao final do cutover |
| Primário Python antigo | `cloudif-komodo-agent.service` | deve estar **inativo** (nunca dois Python no mesmo SQLite) |
| Proxy 501 | `KOMODO_AGENT_LEGACY_URL` / `KOMODO_AGENT_LEGACY_TOKEN` em `komodo-agent-go.env` e possíveis drop-ins systemd | removidos do env; `-check-decommission` e `/agent/routes.legacy_proxy_configured` devem dizer `false` |
| SQLite legado | `/var/lib/cloudif/komodo-agent/komodo-agent.db` (single-f; 6.9 GB) | nunca aberto pelo Go; reconciliação read-only; snapshot + freeze `0440` no arquivamento |
| Estado Go | PostgreSQL `cloudiff_executor` (migrações `sql/0001`–`0004`) | autoritativo; backfill reconciliado no gate G2 |

Observação: `/var/lib/cloudif` (legado) e `/var/lib/cloudiff` (Go) são diretórios
diferentes de propósito; não mova um sobre o outro.

## 2. Gates (todos obrigatórios, sem bypass)

`deploy/komodo-decommission.sh check` executa G0–G5 em modo read-only e grava
evidência em `--evidence-dir` (default `/var/tmp/komodo-decommission-<stamp>`).
Qualquer gate que falha interrompe o cutover antes de qualquer mutação.

| Gate | Critério PASS | Evidência |
|---|---|---|
| **G0 testes/build** | `gofmt -l cmd internal` vazio; `go vet ./...`; `go test -count=1 ./...`; `go test -race -count=1 ./...`; build Linux estático; RC 0. Em host sem toolchain, `--g0-evidence ARQ` com os marcadores `gofmt=PASS`, `go_test=PASS`, `go_vet=PASS`, `go_test_race=PASS`, `build_linux=PASS` | `g0-tests.txt` / `g0-evidence.txt` |
| **G1 30/30 rotas portadas (66/66)** | `GET /agent/routes` no candidato: HTTP 200, `implementation=go`, `route_count=66`, `implemented_count=66`, `unimplemented_count=0`, `legacy_proxy_configured=false`; os 66 pares método+path batem exatamente com `deploy/routes-66.txt` (nenhuma rota removida para maquiar contagem); zero rotas `implemented=false` | `g1-routes.json`, `g1-routes-summary.json` |
| **G2 backfill reconciliado** | Para cada tabela (default `deployments,integrations`): contagem origem=destino e digest SHA-256 idênticos; fonte SQLite imutável durante a leitura; `deployments` aceita apenas linhas extras do Go com `id` maior que o `max(id)` legado; integrações sem extras. Alternativa: `--backfill-report ARQ` com `status=reconciled`, `ok=true`, `source_count==target_count`, digests iguais, idade ≤ 24 h (default) e mesmo caminho de SQLite | `g2-backfill.json`, `g2-backfill-gate.json` |
| **G3 shadow verde** | Para `/health`, `/status`, `/komodo/project/status`, `/komodo/project/commits`, `/komodo/deployments` (projeto `--shadow-project`): sidecar 18097 e Go shadow 18099 respondem HTTP 200, `ok=true` e JSON normalizado idêntico após remover apenas as chaves voláteis/diferenças documentadas da CONTRACT.md §10 (`time`, `auth_probe_age_seconds`, `master_*`, `implementation`, `version`, `contract`, `bind`, `auth_mode`, `warnings`, `served_by`). Qualquer outra diferença reprova | `g3-shadow.json` + respostas em `shadow/` |
| **G4 config/binário** | Com o env do Go sem as chaves legadas: `komodo-agent -check-config` e `komodo-agent -check-decommission` (binário candidato) retornam `ok=true`; `auth_mode=strict`; `state_mode=postgres`; driver `pgx` linkado; 66/66; `legacy_proxy_configured=false`; `legacy_proxy_token_configured=false`; nenhum drop-in/unit systemd define `KOMODO_AGENT_LEGACY_*` | `g4-check-config*.json`, `g4-check-decommission*.json` |
| **G5 host/units** | `komodo-agent-legacy-sidecar.service` ativo; `cloudif-komodo-agent.service` (primário Python antigo) inativo; `komodo-agent-go.env` e SQLite legível | `transcript.log` |

Notas de implementação do gate Go:

- `komodo-agent -check-decommission` (novo) falha se encontrar proxy legado
  configurado, autenticação não-strict, estado não-PostgreSQL, driver ausente ou
  qualquer rota não implementada; imprime JSON sem segredos.
- `/agent/routes` agora expõe `legacy_proxy_configured`.
- `/metrics` agora expõe `cloudif_komodo_agent_legacy_proxy_enabled` (0/1),
  `cloudif_komodo_agent_legacy_proxy_total` e
  `cloudif_komodo_agent_legacy_proxy_errors_total` (antes os contadores eram
  incrementados mas não renderizados).

## 3. Checklist de execução

### 3.1 Pré-requisitos (antes de agendar)

- [ ] Itens de porte 1–7 integrados; binário candidato construído com os 66/66
  handlers e `-check-decommission` disponível.
- [ ] `CUTOVER.md` G0–G6 aprovado para a janela; ADR-0001/change record com ID
  de aprovação (`--approval`) registrado.
- [ ] Evidência de laboratório por rota portada (itens 1–7): contrato, timeout,
  auth class, comparação com o legado, smoke mutável em lab; rotas que exigem
  token de publicação/Forgejo/executor com tokens configurados.
- [ ] Backfill revisado e executado (`cmd/import-integrations` para
  `integrations`; export/import de auditoria conforme `MIGRATION.md` Fase 2);
  relatório de reconciliação fresco (≤ 24 h) ou janela silenciosa combinada
  para a reconciliação ao vivo.
- [ ] Shadow 18099 rodando o binário candidato, com
  `KOMODO_AGENT_AUTH_MODE=compat` e **sem** `KOMODO_AGENT_LEGACY_URL` (o shadow
  precisa falhar em 501 se algo não estiver portado, não proxear para o sidecar).
- [ ] `docker`/`git`/`python3`/`psql` (ou `docker exec cloudiff-executor-pg
  psql`) disponíveis no host; `KOMODO_PG_DSN` ou `KOMODO_PG_PSQL` definidos.
- [ ] Espaço livre ≥ 12 GB para o snapshot SQLite de 6.9 GB + margem (o
  arquivamento cria uma cópia consistente; não usa hardlink).
- [ ] Rollback ensaiado em host não-produção e cronometrado (< 5 min).
- [ ] Janela de manutenção/baixo tráfego para G2 e smoke pós-cutover.

### 3.2 Executar os gates (read-only)

```bash
cd /caminho/do/repo/komodo-agent

# Opção A: tudo ao vivo, incluindo reconciliação SQLite x PostgreSQL
bash deploy/komodo-decommission.sh check \
  --evidence-dir /var/tmp/komodo-decommission-gates

# Opção B: evidência G0 do CI + relatório de reconciliação do job de backfill
bash deploy/komodo-decommission.sh check \
  --g0-evidence /root/cloudiff-cutover/g0-evidence.txt \
  --backfill-report /root/cloudiff-cutover/backfill-reconcile.json \
  --evidence-dir /var/tmp/komodo-decommission-gates
```

- [ ] `ALL GATES PASS` e `gates-passed.txt` presente.
- [ ] Anexar `g1-routes-summary.json` (66/66), `g2-backfill*.json`,
  `g3-shadow.json`, `g4-*.json` ao change record.
- [ ] Se algum gate falhar: **não prosseguir**; ver §7.

### 3.3 Dry-run do cutover

```bash
bash deploy/komodo-decommission.sh cutover \
  --evidence-dir /var/tmp/komodo-decommission-cutover-dryrun
```

- [ ] Confirma o plano (gates → backup → stop/disable sidecar → strip
  `KOMODO_AGENT_LEGACY_*` → restart Go → validação) sem alterar nada.
- [ ] `KOMODO_AGENT_LEGACY_URL` continua no env e o sidecar continua ativo.

### 3.4 Cutover (mudança)

```bash
# Candidato: instale com --candidate-bin /caminho/bin/komodo-agent-linux-amd64
# (o script faz backup do binário atual e substitui atomicamente). Se o binário
# candidato já está em /usr/local/bin/komodo-agent, omita a flag.
bash deploy/komodo-decommission.sh cutover \
  --execute --approval "ADR-0001/<change-id>" \
  --candidate-bin /srv/cloudif/app-releases/komodo-agent/<release>/komodo-agent-linux-amd64 \
  --evidence-dir /var/tmp/komodo-decommission-cutover
```

O script executa, nesta ordem:

1. Reexecuta G0–G5; qualquer falha aborta antes de tocar em algo.
2. Cria backup em `/var/backups/cloudiff/komodo-decommission/<stamp>/`:
   units (`cloudif-komodo-agent-go`, `komodo-agent-legacy-sidecar`, shadow,
   primário legado), envs, binário Go atual, `/agent/routes` e `/metrics` prévios,
   `pre-state.json` e `manifest.sha256`.
3. `systemctl stop komodo-agent-legacy-sidecar.service`, aguarda a porta 18097
   fechar (`ss`), `systemctl disable`.
4. Instala o binário candidato (se `--candidate-bin` diferente), reescreve
   `/etc/cloudif/komodo-agent-go.env` sem linhas ativas
   `KOMODO_AGENT_LEGACY_URL/TOKEN` (comentário de auditoria adicionado; modo e
   owner preservados), `daemon-reload` e `systemctl restart
   cloudif-komodo-agent-go.service`.
5. Valida o primário (falha = rollback automático para o backup):
   - `/healthz` 200;
   - `/readyz` 200, `status=ready`, `state.mode=postgres`,
     `state.authoritative=true`;
   - `/agent/routes` 66/66, `unimplemented_count=0`,
     `legacy_proxy_configured=false`, baseline 66/66;
   - `/metrics` com `legacy_proxy_enabled=0`, `legacy_proxy_total=0`,
     `not_implemented_total=0`;
   - porta 18097 fechada; env sem chaves legadas; `-check-config` e
     `-check-decommission` `ok=true` no binário instalado;
   - para `cloudif-komodo-agent-go-shadow.service` se ativo; grava
     `cutover.json`.

- [ ] `CUTOVER COMPLETE` no log e `cutover.json` com `status=complete`.
- [ ] `grep -R KOMODO_AGENT_LEGACY /etc/cloudif/komodo-agent-go.env
  /etc/systemd/system/cloudif-komodo-agent-go.service*` não mostra linha ativa.
- [ ] `curl -s -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN"
  http://10.62.91.2:18098/agent/routes | jq '{route_count, implemented_count,
  unimplemented_count, legacy_proxy_configured}'` → `66 / 66 / 0 / false`.
- [ ] Smoke dos chamadores reais (Portal `/komodo/project/status`; uma ação de
  stack `pull|deploy` ou `deploy-if-changed`; caminho do broker
  `/cloudif/executor/v1/...`; rota de publicação previamente admitida) com
  resposta coerente e linha de auditoria em `cloudif_executor.deployments`.
- [ ] `ss -ltnp | grep ':18097 '` vazio; `systemctl is-active
  komodo-agent-legacy-sidecar` = `inactive`; `is-enabled` = `disabled`.
- [ ] Monitorar por **24–72 h** (janela de estabilização): alerta
  `cloudif_komodo_agent_legacy_proxy_enabled == 0`,
  `rate(cloudif_komodo_agent_not_implemented_total[5m]) == 0`, ausência de 501
  em rota de chamador, `/readyz` 200, crescimento de auditoria no PostgreSQL.
  Não arquivar o SQLite antes do fim desta janela.

### 3.5 Arquivamento do SQLite legado (somente leitura)

Pré-condições do próprio script: `cutover.json` presente no backup escolhido,
sidecar inativo, porta 18097 fechada, primário verde (readyz/rotas/métricas/
config), nenhum processo com o arquivo aberto (checagem via `fuser`, `lsof` ou
`/proc` em Linux). **Este passo fecha a janela de rollback.**

```bash
bash deploy/komodo-decommission.sh archive-sqlite \
  --execute --approval "ADR-0001/<change-id>" \
  --from-backup /var/backups/cloudiff/komodo-decommission/<stamp> \
  --stabilize-seconds 0 \
  --evidence-dir /var/tmp/komodo-decommission-archive
```

O que o script faz:

1. Abre o SQLite legado em modo `ro` (`mode=ro`, `query_only=on`), roda
   `PRAGMA integrity_check` e captura contagem por tabela.
2. Cria o snapshot em
   `/var/backups/cloudiff/komodo-agent/sqlite-archive/<stamp>-sqlite/komodo-agent.db`
   via API de backup do SQLite (consistente mesmo com WAL residual), converte
   para `journal_mode=delete`, roda `integrity_check` no arquivo gerado e exige
   contagens idênticas às da origem.
3. Calcula SHA-256, grava `archive-manifest.json` (origem, tamanho, mtime,
   contagens, hash, modo `0440`, aprovação, stamp) e copia o manifesto para o
   backup como `archive.json` + `archive-state.json`.
4. Congela os arquivos legados `komodo-agent.db`, `-wal`, `-shm`, `-journal`
   com `chmod 0440` (owner configurável em `KOMODO_ARCHIVE_CHOWN`, default
   `root:root`; em Linux root tenta `chattr +i` e registra se indisponível).
   O diretório do arquivo morto fica `0550`.

- [ ] `ARCHIVE COMPLETE` e `archive.json` no backup.
- [ ] `sha256sum` do snapshot confere com o manifesto; `stat -c '%a'` dos
  arquivos legados = `440`.
- [ ] `sqlite3 -readonly /var/backups/.../komodo-agent.db 'pragma integrity_check;'`
  = `ok` (ou abra a cópia com `sqlite3` em modo read-only; nunca aponte o
  sidecar/Go para o arquivo arquivado).
- [ ] Registrar em `archive-state.json`: `rollback_window=closed`.
- [ ] Opcional, após o período de retenção definido: remover/mascarar a unit
  desabilitada e o env do sidecar (mantendo os backups e o manifesto).

### 3.6 Rollback (antes do arquivamento)

Gatilhos: falha em chamador admitido, `/readyz` 503 persistente, erro de
auditoria no PostgreSQL, 501 inesperado, regressão de contrato em rota portada,
ou qualquer gate pós-cutover que tenha escapado.

```bash
bash deploy/komodo-decommission.sh rollback \
  --execute --approval "ADR-0001/<change-id>" \
  --from-backup /var/backups/cloudiff/komodo-decommission/<stamp> \
  --evidence-dir /var/tmp/komodo-decommission-rollback
```

O que o script faz: valida `manifest.sha256`; recusa se `archive.json` existir;
para o Go; restaura unit/env/binário Go do backup; restaura unit/env do sidecar;
`daemon-reload`; reabilita (se estava habilitado) e inicia o sidecar; aguarda
`/health` 200 em 18097 e porta aberta; reinicia o Go com o binário antigo;
aguarda `/healthz` 200; confere `implemented_count` igual ao pré-cutover
(registrado em `pre-state.json`); regrava o shadow se estava ativo; grava
`rollback.json`.

- [ ] `ROLLBACK COMPLETE` e `rollback.json`.
- [ ] `curl -s http://127.0.0.1:18097/health` 200; `is-active
  komodo-agent-legacy-sidecar` = `active`.
- [ ] `/agent/routes` do Go volta ao `implemented_count` pré-cutover e o proxy
  501 está configurado novamente no env restaurado.
- [ ] Ações Komodo já executadas (start/stop/deploy) **não** são desfeitas pelo
  rollback; decidir ação inversa com o operador. O SQLite legado não foi
  modificado pelo Go, então não há restauração de dados.
- [ ] Após arquivamento não existe rollback: corrigir para frente (forward-fix)
  com o snapshot SQLite apenas como evidência/forense.

### 3.7 Encerramento

- [ ] Anexar ao change record: `gates-passed.txt`, `g1-routes-summary.json`,
  `g2-backfill*.json`, `g3-shadow.json`, `g4-*.json`, `cutover.json`,
  `post/*.json`, `archive-manifest.json`, `archive-state.json`,
  `manifest.sha256`, hashes do binário, transcrição e horários.
- [ ] Atualizar `STATUS.md`/`CONTRACT.md`/ADR-0002 após a retirada definitiva
  (incluir remoção do proxy 501 e do bloco `KOMODO_AGENT_LEGACY_*` do exemplo de
  env, quando o código do proxy for removido em um build posterior).
- [ ] Definir retenção do snapshot SQLite e do backup (o arquivo legado tem
  6.9 GB; o snapshot soma mais 6.9 GB).

## 4. Critérios de aborto (não iniciar / não prosseguir)

- G0 com qualquer teste, vet, race ou build falhando.
- G1 com `implemented_count < 66`, rota faltando/extra em relação a
  `deploy/routes-66.txt`, ou `legacy_proxy_configured != false`.
- G2 com contagem/digest divergente, fonte alterada durante a leitura, ou
  relatório de reconciliação ausente/velho (> 24 h).
- G3 com qualquer diff fora da lista documentada, ou endpoint não-200/`ok:false`.
- G4 `-check-config`/`-check-decommission` diferente de `ok:true`.
- Primário Python antigo (`cloudif-komodo-agent.service`) ativo junto ao sidecar.
- Falta de aprovação registrada; rollback não ensaiado; espaço em disco
  insuficiente para o snapshot; processo ainda com o SQLite aberto.

## 5. Comandos manuais de emergência (se o script não puder rodar)

```bash
# parar o sidecar e confirmar a porta
systemctl stop komodo-agent-legacy-sidecar.service
ss -ltnp | grep ':18097 ' || true

# remover o proxy 501 do env do Go (backup antes!)
cp -p /etc/cloudif/komodo-agent-go.env /root/komodo-agent-go.env.$(date -u +%Y%m%dT%H%M%SZ)
grep -vE '^[[:space:]]*(export[[:space:]]+)?KOMODO_AGENT_LEGACY_(URL|TOKEN)=' \
  /etc/cloudif/komodo-agent-go.env > /tmp/komodo-agent-go.env.new
cat /tmp/komodo-agent-go.env.new > /etc/cloudif/komodo-agent-go.env

systemctl daemon-reload
systemctl restart cloudif-komodo-agent-go.service
```

```bash
# rollback manual (somente antes do arquivamento)
systemctl stop cloudif-komodo-agent-go.service
install -m 0755 /var/backups/cloudiff/komodo-decommission/<stamp>/bin/komodo-agent /usr/local/bin/komodo-agent
cp -p /var/backups/cloudiff/komodo-decommission/<stamp>/env/komodo-agent-go.env /etc/cloudif/komodo-agent-go.env
systemctl enable --now komodo-agent-legacy-sidecar.service
systemctl restart cloudif-komodo-agent-go.service
curl -s http://127.0.0.1:18097/health
```

```bash
# inspeção read-only do snapshot arquivado
sqlite3 -readonly /var/backups/cloudiff/komodo-agent/sqlite-archive/<stamp>-sqlite/komodo-agent.db \
  'pragma integrity_check; select count(*) from deployments; select count(*) from integrations;'
```

## 6. Testes locais desta entrega

```bash
# autoteste do script (fixtures locais, sem produção)
bash deploy/tests/decommission-selftest.sh

# baseline das rotas + gate Go
go test ./internal/api -run 'TestDecommissionRouteBaselineMatchesCatalog|TestRouteCatalogCompleteness|TestLegacyProxyForUnimplementedRoute'
go test ./cmd/komodo-agent -run TestDecommissionReport
```

Resultado desta cópia: `decommission-selftest.sh` **49/49 PASS**; suíte Go
completa PASS (inclui os novos testes de `-check-decommission`, baseline de
rotas e métricas do proxy). Nenhum comando de produção foi executado.

## 7. Links

- `CUTOVER.md` — gates G0–G6 da janela de cutover inicial e rollback.
- `ADR-0002-STRANGLER.md` — sidecar 127.0.0.1:18097 e regra de SQLite único.
- `MIGRATION.md` — backfill de auditoria e fases.
- `CONTRACT.md` §5.5/§8/§10 — `/agent/routes`, configuração, diferenças aceitas.
- `STATUS.md`, `BLOCKED-CONTRACT.md` — inventário de rotas e bloqueios.
