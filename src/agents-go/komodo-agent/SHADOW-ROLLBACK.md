# komodo-agent — SHADOW & ROLLBACK HARNESS (5 ondas)

**Status:** esboço operacional (item 7). Nada aqui foi executado contra
produção. `deploy/shadow-waves.json` é o manifesto das 5 ondas; os passos de
rollback de cada onda estão nele (`waves[].rollback`) e são impressos pelo
script `deploy/shadow-harness.sh`.

**Fonte legada usada na Onda 1:** `cloudif-komodo-agent.py` com
`sha256 d368f978c3d70da0f6158a3be454b7f56256e28acfe7728ad875a75e202e6104`
(6 681 linhas). O `BLOCKED-CONTRACT.md` cita o release `t074` (6 623 linhas);
os handlers depois da linha ~4000 estão deslocados em ~15–20 linhas (ex.:
`_cloudif_project_base_request` 5474, `cloudif_preview_request` efetivo 6169,
`cloudif_publication_release_status` 4389). O `route.go` desta cópia usa os
números da fonte verificada.

## 1. Princípios

1. A produção (`10.62.91.2:18098`) continua no Python legado até o gate da
   onda passar. O Go roda em `127.0.0.1:18099` (shadow) e o legado como
   sidecar em `127.0.0.1:18097` durante o cutover (ADR-0002).
2. Toda onda só é promovida com: `gofmt -l` vazio, `go vet ./...`,
   `go test ./...`, `routes` do manifesto OK, shadow diff sem diferenças
   inesperadas, e **ensaio de rollback cronometrado** em laboratório.
3. Rotas read-only podem ser comparadas contra a produção somente com
   `GET`/payloads de leitura e tokens de publicação; ondas 2–5 (mutação)
   usam **exclusivamente laboratório/fixtures**.
4. O agente Go nunca abre o SQLite legado; rollback não restaura SQLite.
   Estado novo no PostgreSQL é aditivo/evidência (`sql/0003`).
5. Nenhuma rota pode devolver sucesso fabricado: dependência ausente é 5xx
   tipado (`state_unavailable`, `runtime_state_unavailable`, etc.).

## 2. As 5 ondas

| Onda | Nome | Rotas | Auth | Pré-requisitos | Rollback (resumo) |
|---|---|---|---|---|---|
| 1 | Leitura de runtime | `runtime-info`, `base/status`, `preview/status`, `publication/release/status` | publication | `sql/0003`, `docker`/`git` no PATH, `KOMODO_PUBLICATION_TOKEN` | troca de binário/unit; nenhum estado a restaurar (read-only) |
| 2 | ACL + terminais | `authz-sync`, `membership/reconcile`, `preview/terminal`, `stage/terminal`, `terminal/ensure` | publication | API oficial de permissões do Komodo (sem `mongosh`), tabelas de release, aprovação de laboratório | troca de binário + `DeleteTerminal` dos terminais criados + reconcile legado |
| 3 | Base + previews (escrita) | `base/ensure`, `base/snapshot`, `preview/ensure`, `preview/recreate`, `preview/snapshot` | publication | `DockerOps`/hostcmd de escrita, `sql/0003`, leitura/escrita em `/etc/komodo/stacks` e `/srv/cloudif/stage-runtime` | troca de binário + limpeza de containers/imagens de laboratório; linhas novas viram evidência |
| 4 | Ciclo de vida | `ensure` (3 paths), `rollback` (3 paths), `stack/destroy`, `stack/rollback-filecontents` | agent | unit redesenhada (privilégio mínimo), remoção explícita sem wildcard SQLite, `ListUpdates/GetUpdate` em vez de `mongosh` | troca de binário + restauração de backup de `/etc/komodo/stacks`/`PROJECT_STATE`; destruição não é revertida automaticamente |
| 5 | Publicação | `deploy`, `promote`, `reject`, `release`, `release/prepare`, `release/activate`, `release/delete`, `deactivate-legacy` | publication | decisão sidecar permanente x executor, `sql/0003` + backfill, ensaio de release em laboratório | troca de binário + reativação do `publication_number` anterior pelo legado; imagens preservadas |

O `deploy/shadow-waves.json` é a fonte legível por máquina (nomes exatos do
catálogo, método, path, auth, efeito e passos de rollback). O teste
`TestShadowWavesManifestMatchesCatalog` garante que as 30 rotas do manifesto
existem no catálogo, sem duplicatas, com método/path/auth iguais, e que a
Onda 1 está `implemented` + `read_only`.

## 3. Harness de shadow

### 3.1 Componentes

- `deploy/shadow-waves.json` — manifesto das ondas + rollback por onda.
- `deploy/shadow-harness.sh` — esboço bash com subcomandos:
  - `routes <1-5>` — busca `/agent/routes` no shadow e confere as rotas da
    onda contra o manifesto (na Onda 1 exige `implemented=true`).
  - `shadow <1-5>` — gera (Onda 1) ou lê fixtures (Ondas 2–5) e faz replay
    `POST` no legado e no shadow, com `X-CloudIF-Token` publication,
    comparando status HTTP e JSON normalizado (`jq -S 'del(.generated_at)'`)
    com `diff -u`; grava evidência em `shadow-evidence/<timestamp>-wave<N>/`.
  - `rollback-plan <1-5>` — imprime o plano da onda a partir do manifesto.
  - `rollback-rehearsal <1-5> [--lab-execute]` — dry-run por padrão; recusa
    `10.62.91.2`/hostname `*prod*` e exige `SHADOW_LAB=1`.
- `shadow-evidence/<stamp>-wave<N>/` — `*.legacy.json`, `*.shadow.json`,
  `*.norm.json`, `*.diff`, `codes.tsv`.

### 3.2 Fixtures

Onda 1 é gerada pelo próprio script a partir de variáveis:

```bash
export KOMODO_PUBLICATION_TOKEN=... KOMODO_AGENT_TOKEN=...
SHADOW_PROJECT=demo SHADOW_PUBLIC_NUMBER=1 SHADOW_PUBLICATION_NUMBER=1 \
  SHADOW_STACK_ID=<stack-id-ou-vazio> SHADOW_KIND=node \
  bash deploy/shadow-harness.sh shadow 1
```

Caixas da Onda 1: `runtime-info` (com/sem `stack_id`), `base/status`,
`preview/status` (`environment_revision=0`), `release/status`.

Ondas 2–5 exigem `deploy/shadow-fixtures/wave<N>.tsv` no formato:

```
label<TAB>path<TAB>payload-json
```

Cada linha deve ser um caso de laboratório (projeto/container descartável,
nunca recurso de produção). Sugestão mínima por rota: um caso feliz, um caso
`400/422` de payload inválido e um caso de recurso ausente. O script falha
explicitamente se o arquivo não existir — não inventa fixtures.

### 3.3 Ordem de execução (por onda)

1. `gofmt -l cmd internal` (vazio), `go vet ./...`, `go test -count=1 ./...`.
2. Subir shadow Go em `127.0.0.1:18099` com `KOMODO_AGENT_AUTH_MODE=compat`
   (ou `strict` com token) e `KOMODO_AGENT_STATE=postgres` apontando para o
   PostgreSQL de laboratório com `sql/0001..0003` aplicados.
3. `deploy/shadow-harness.sh routes <N>` — manifesto x `/agent/routes`.
4. `deploy/shadow-harness.sh shadow <N>` — diff; anexar `codes.tsv` e `*.diff`.
   Para a Onda 1, `codes.tsv` deve ter códigos iguais e os `.diff` vazios
   (diferenças conhecidas só as de `CONTRACT.md` §10 — em particular
   `detail` de erro e ordem de chaves já normalizada por `jq -S`).
5. `deploy/shadow-harness.sh rollback-plan <N>` — revisar com o operador.
6. `deploy/shadow-harness.sh rollback-rehearsal <N>` em laboratório
   (cronometrar; alvo < 5 min para ondas 1–2, < 15 min para 3–5).
7. Anexar evidências ao change record e só então admitir as rotas no router
   de produção (removendo-as do proxy legado).

### 3.4 Critérios de aborto do shadow

- Qualquer `.diff` não explicado por `CONTRACT.md` §10.
- `implemented_count`/`unimplemented_count` divergente do esperado
  (Onda 1: `66 / 40 / 26`).
- Rota da onda devolvendo 501, 404 ou 403 com o token correto.
- Resposta de leitura da Onda 1 com `ok:false` onde o legado devolve `ok:true`
  (ou vice-versa) sem diferença documentada.
- `KOMODO_AGENT_STATE=jsonl` durante a Onda 1: as rotas de estado devem
  responder 503 `runtime_state_unavailable`; isso é esperado no smoke, mas não
  serve como evidência de shadow com dados reais.

## 4. Harness de rollback

### 4.1 Pré-condições (por onda)

- [ ] Hash do artefato legado e do binário Go anterior registrados
  (`sha256sum`).
- [ ] Backup da unit em `/root/cloudif-komodo-agent.service.legacy-<stamp>`.
- [ ] Sidecar legado em `127.0.0.1:18097` com token próprio e SQLite único
  (nenhum segundo Python concorrente).
- [ ] Dump lógico do PostgreSQL antes da onda (tabelas `sql/0003`).
- [ ] Backup de `/etc/komodo/stacks` e `PROJECT_STATE` para ondas 3–5.
- [ ] Fixture de laboratório com projeto descartável para ondas 2–5.

### 4.2 Procedimento genérico (unit swap, alvo < 5 min)

```bash
# 1) stop do Go (18098)
systemctl stop cloudif-komodo-agent.service
ss -ltnp | grep ':18098 ' || true
# 2) restaurar unit anterior (legado) ou binário Go anterior
cp /root/cloudif-komodo-agent.service.legacy-<stamp> \
   /etc/systemd/system/cloudif-komodo-agent.service
# (alternativa strangler: manter Go anterior e rotear as rotas da onda ao
#  sidecar 127.0.0.1:18097; o proxy só atende rotas Implemented=false)
systemctl daemon-reload && systemctl start cloudif-komodo-agent.service
# 3) verificar
curl -fsS http://127.0.0.1:18098/health >/dev/null
curl -fsS -H "X-CloudIF-Token: $KOMODO_AGENT_TOKEN" \
  http://127.0.0.1:18098/status | jq .ok
# 4) conferir a rota da onda no legado e registrar o tempo total
```

### 4.3 Estado por onda

- **Onda 1 (read-only):** nenhum estado a restaurar; nenhum container/linha
  escrita. Rollback é só binário/unit; o PostgreSQL pode ficar.
- **Onda 2:** terminais criados via `DeleteTerminal`; ACLs re-sincronizadas
  pelo legado (`project/membership/reconcile`). Auditoria em `deployments`.
- **Onda 3:** containers/imagens criados no laboratório podem exigir
  `docker rm`/`rimi`; linhas novas em `project_base_state`,
  `project_base_revisions` e `project_preview_state` ficam como evidência
  (marcar inativas/remover só com revisão). Volumes pré-existentes nunca são
  tocados pelo rollback.
- **Onda 4:** destrutiva. Restaurar `/etc/komodo/stacks` e `PROJECT_STATE` do
  backup; stacks/repos apagados no Komodo não são recriados por script —
  decisão do operador. Nunca rodar o `DELETE` wildcard do SQLite legado.
- **Onda 5:** registrar `publication_number` ativo anterior por projeto no
  evidence pack; reativar via rota legada `publication/release/activate` e
  confirmar alias `cloudif-p<N>-active-web` e saúde com `release/status`.
  Preservar imagens até o fim da janela.

### 4.4 Ensaio e evidência

- Cronometrar `systemctl stop` → `/health` 200 → `/status ok` no host de
  laboratório; repetir 2 vezes e anexar os tempos.
- Anexar: hashes (binário novo, binário anterior, unit legada), `codes.tsv`
  da onda, `.diff` vazios (ou esperados), JSON de `/agent/routes`, saída de
  `rollback-plan <N>`, e o recibo do operador (ADR-0001).

## 5. O que ainda é esboço / bloqueios por onda

- **Onda 1 (esta entrega):** implementada com o mínimo `state.Wave1StateReader`
  (`GetBaseStateRow`, `GetPreviewStateRow`, `GetPublicationRuntimeRow`,
  `GetProductionReleaseRow`) em `internal/state/wave1_read.go`, implementado
  em `Memory` (testes) e `Postgres` (`sql/0003`); `JSONL` devolve
  `ErrUnsupported` → 503 `runtime_state_unavailable`. O full runtime store e o
  `DockerOps` pertencem a outros itens; ao integrar, trocar o type assertion
  por essas interfaces (os nomes já espelham as colunas de `sql/0003`).
  `runtime-info` usa `hostcmd` read-only (`docker ps/inspect/exec`,
  `ListStackServices`, `ListStacks`) e o fallback `project/audit`; o
  `runtime-info` não depende de `DockerOps` de escrita.
- **Onda 4 (ciclo de vida):** os handlers nativos de `ensure` (já portado),
  `project/rollback` (+ aliases, dry-run; execute recusado fail-closed),
  `stack/destroy` e `stack/rollback-filecontents` existem nesta cópia; o
  `project/rollback` não abre o SQLite legado, `stack/destroy` usa
  `DockerOps`/hostcmd + Store 0003 `DeleteProjectBase` e ambos usam
  `GetUpdate`/`ListUpdates` em vez de `mongosh`. A onda continua **não
  admitida** para cutover até o ensaio destrutivo em laboratório com backup.
- **Ondas 2–5:** fixtures TSV, chamadas mutantes e redesenho de unit ainda
  precisam ser escritos; o script recusa rodar sem fixtures e o rollback
  `--lab-execute` é um placeholder explícito.
- `sql/0003_project_runtime_state.sql` já existe na cópia; nenhuma DDL é
  executada pelo agente (`_cloudif_v143_ensure_schema`/`_v144` legados não são
  portados como DDL em runtime).
- Validar a versão real do Komodo (2.2.0 x 2.4.0) antes de cada onda:
  terminais, permissões e `ListUpdates/GetUpdate`.
