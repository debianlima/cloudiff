# CUTOVER — forja-agent (Python → Go)

Procedimento da janela de troca do `cloudif-forja-agent` no host `forja`
(`10.62.91.2`, porta **18095**). Nada aqui foi executado nesta entrega; os
gates marcados **BLOCKED-HOST** em `VALIDATION.md` §6 precisam ser rodados e
registrados **antes** de abrir a janela.

## 1. Regra de ouro

**Um escritor por vez.** Python e Go compartilham
`/var/lib/cloudif/forja-agent/{projects,events,artifacts}`. O Python é parado
antes de o Go subir e volta a subir no rollback. Nunca deixar as duas units
ativas.

## 2. Porta e artefato

| Item | Valor |
|---|---|
| Porta | `18095` (`FORJA_AGENT_HOST`/`FORJA_AGENT_PORT`; default `0.0.0.0:18095`) |
| Bind interno | `10.62.91.2`; borda é o NPM |
| Binário | `forja-agent` estático (ELF64, `CGO_ENABLED=0`, `-trimpath -s -w`) |
| Release | `/srv/cloudif/app-releases/forja-agent-go/<release>/` (binários + scripts + docs) |
| Ponteiro | `/srv/cloudif/app-pointers/forja-agent-go-current` |
| Unit | `cloudif-forja-agent-go.service` |
| Usuário | `cloudif-forja` (sistema, sem login) |

Build (fora do host de produção, mesma arquitetura) e empacotamento:

```bash
cd agents/forja-agent
python3 scripts/build-release.py --version 0.2.0
# gera dist/forja-agent-go-0.2.0/ e dist/forja-agent-go-0.2.0.tar.gz
# (build estático Linux amd64 + scripts + testdata + docs + SHA256SUMS)
sha256sum -c dist/forja-agent-go-0.2.0/SHA256SUMS
```

O pacote é autocontido para o host: leva `forja-agent`, `contract-replay`,
`scripts/{record-contract,verify-cutover,verify-rollback}.sh`,
`scripts/import-fileops.py`, `testdata/contract-readonly.jsonl` e os
documentos. O host **não** precisa de toolchain Go para gravar ou reexecutar o
contrato.

## 3. Dependências no host

| Dependência | Uso | Obrigatória? |
|---|---|---|
| `git` (≥ 2.30) | somente `POST /project/import-bundle` | sim, se a rota for usada; ausência ⇒ 503 `git_unavailable` |
| `python3` + `sqlite3` (módulo) | `scripts/import-fileops.py` (uma vez, no cutover) | sim |
| `docker` + socket | somente `FORJA_IDENTITY_MODE=docker-exec` e provisionamento Forgejo | não, se `FORJA_IDENTITY_MODE=rest` e o provisionamento não for exercitado |
| Forgejo REST | todas as operações de repo | sim |
| Komodo API / komodo-agent | `/status`, webhook, trigger | sim |

`docker.service` **não** é `Requires` da unit: o agente sobe sem Docker e
reporta o estado em `/status`.

## 4. Ambiente

Reutilizar `/etc/cloudif/forja-agent.env` **sem editar** (mesmo token, mesmas
URLs). As variáveis novas vão em um segundo arquivo,
`/etc/cloudif/forja-agent-go.env`, `0600 root:root`, carregado depois (vence).
Nenhum segredo é copiado para este documento.

```ini
# /etc/cloudif/forja-agent-go.env — chaves novas do cutover
FORJA_FILEOPS_DIR=/var/lib/cloudif/forja-agent/fileops
FORJA_IMPORT_MAX_BYTES=268435456
FORJA_GIT_BINARY=/usr/bin/git
FORJA_SHUTDOWN_TIMEOUT=30s
# identidade: escolher UMA opção
#   rest        -> API do Authentik (recomendado com a unit endurecida)
#   disabled    -> lookup desligado (502 identity_lookup_disabled)
FORJA_IDENTITY_MODE=rest
FORJA_AUTHENTIK_URL=https://<authentik-interno>
FORJA_AUTHENTIK_TOKEN=<token de serviço do Authentik>
FORJA_AUTHENTIK_TIMEOUT=20s
```

Sem `FORJA_FILEOPS_DIR`, o default é o diretório pai de `FORJA_STATE_DIR`
mais `/fileops` (default `.../projects` → `/var/lib/cloudif/forja-agent/fileops`).
Sem `FORJA_IMPORT_MAX_BYTES`, o default é 256 MiB.
Os valores existentes (`FORJA_AGENT_TOKEN`, `FORJA_ALLOWED_CLIENT`,
`FORJA_AGENT_PRIVATE_URL`, `FORGEJO_URL`, `FORGEJO_TOKEN`, `FORGEJO_OWNER`,
`FORGEJO_REPO_PREFIX`, `KOMODO_URL`, `KOMODO_TOKEN`, `KOMODO_WEBHOOK_URL`,
`KOMODO_AGENT_URL`) continuam vindo de `/etc/cloudif/forja-agent.env`.

Conferir no host, sem imprimir valores:

```bash
systemctl cat cloudif-forja-agent | grep -E '^EnvironmentFile='
grep -c '=' /etc/cloudif/forja-agent.env           # apenas contagem
test -r /etc/cloudif/forja-agent.env && echo env-readable
```

## 5. Unit

Arquivo `/etc/systemd/system/cloudif-forja-agent-go.service`:

```ini
[Unit]
Description=CloudIFF Forja Integration Agent (Go)
Documentation=file:/srv/cloudif/app-pointers/forja-agent-go-current/CONTRACT.md
After=network-online.target
Wants=network-online.target
# docker.service NAO e Requires: o agente sobe sem Docker e reporta /status.

[Service]
Type=simple
User=cloudif-forja
Group=cloudif-forja
EnvironmentFile=/etc/cloudif/forja-agent.env
EnvironmentFile=-/etc/cloudif/forja-agent-go.env
ExecStart=/srv/cloudif/app-pointers/forja-agent-go-current/forja-agent
Restart=on-failure
RestartSec=2s
TimeoutStopSec=35s
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
ReadWritePaths=/var/lib/cloudif/forja-agent
StateDirectory=cloudif/forja-agent
MemoryMax=64M
TasksMax=64
LimitNOFILE=4096

[Install]
WantedBy=multi-user.target
```

`StateDirectory=cloudif/forja-agent` cria `/var/lib/cloudif/forja-agent` com o
dono `cloudif-forja` (o nome do diretório é relativo a `/var/lib`). Se o
diretório já existir com outro dono:

```bash
chown -R cloudif-forja:cloudif-forja /var/lib/cloudif/forja-agent
```

## 6. Ordem da janela (root no host)

```bash
# 0) pré-requisitos: pacote copiado e conferido, env novo gravado, fila parada
cd /srv/cloudif/app-releases/forja-agent-go/<release>
sha256sum -c SHA256SUMS

# 1) backup do estado
tar -C /var/lib/cloudif -czf /var/backups/forja-agent-$(date +%Y%m%dT%H%M%S).tgz forja-agent

# 2) gravar o contrato read-only do Python ANTES de pará-lo
set -a; . /etc/cloudif/forja-agent.env; set +a
bash scripts/record-contract.sh /var/tmp/forja-python-contract.jsonl

# 3) parar o Python e confirmar que a porta está livre
systemctl stop cloudif-forja-agent
ss -ltnp | grep ':18095' || echo port-free

# 4) importar o histórico FileOps (agente parado; dry-run e depois real)
python3 scripts/import-fileops.py \
  --source /var/lib/cloudif/forja-agent/fileops.db \
  --target-dir /var/lib/cloudif/forja-agent/fileops --dry-run
python3 scripts/import-fileops.py \
  --source /var/lib/cloudif/forja-agent/fileops.db \
  --target-dir /var/lib/cloudif/forja-agent/fileops

# 5) instalar a unit, o ponteiro e ajustar o dono do estado
#    (o Python legado roda como root; o Go roda como cloudif-forja)
ln -sfn /srv/cloudif/app-releases/forja-agent-go/<release> /srv/cloudif/app-pointers/forja-agent-go-current
install -m 0644 cloudif-forja-agent-go.service /etc/systemd/system/cloudif-forja-agent-go.service
chown -R cloudif-forja:cloudif-forja /var/lib/cloudif/forja-agent
systemctl daemon-reload

# 6) subir o Go
systemctl enable --now cloudif-forja-agent-go

# 7) verificar (gate da §7, incluindo replay 12/12)
set -a; . /etc/cloudif/forja-agent.env; set +a
export FORJA_PYTHON_REPLAY=/var/tmp/forja-python-contract.jsonl
export CONTRACT_REPLAY_BIN=/srv/cloudif/app-pointers/forja-agent-go-current/contract-replay
bash /srv/cloudif/app-pointers/forja-agent-go-current/scripts/verify-cutover.sh
```

Depois do gate: exercitar `POST /project/ensure` com um projeto de teste e
confirmar repositório/webhook no Forgejo e o documento em
`/var/lib/cloudif/forja-agent/projects/<slug>.json`; reativar a fila de deploy;
acompanhar `/metrics` e `events/` por pelo menos uma execução completa.

## 7. Gate de cutover

O cutover só é GO quando **todos** os itens abaixo forem PASS. Itens
BLOCKED-HOST precisam ter sido executados no laboratório e registrados; se não
houver laboratório, a janela é NO-GO.

### 7.1 Gates locais (já PASS — `VALIDATION.md` §1)

- [x] `gofmt -l .` vazio
- [x] `go vet ./...` sem achados
- [x] `go test ./... -count=1` 12 pacotes ok (145 testes)
- [x] build estático Linux (ELF64 estático, `-s -w`)
- [x] smoke do binário + `contract-replay` 12/12 contra o Go

### 7.2 Gates de host (BLOCKED-HOST — executar antes)

- [ ] `VALIDATION.md` §6.1 replay da transcrição gravada do Python contra o Go
- [ ] §6.8 importação do `fileops.db` real (dry-run confere contagens)
- [ ] §6.5 `import-bundle` com bundle e Forgejo reais (se a rota for usada)
- [ ] §6.6 Authentik REST equivalente ao `docker exec` (se `FORJA_IDENTITY_MODE=rest`)
- [ ] §6.3 RSS ≤ 25 MB e p99 `/healthz` ≤ 20 ms
- [ ] §6.2 SIGTERM drena e sai 0 em < 35 s
- [ ] §6.4 `kill -9` durante escrita mantém JSON/JSONL válidos

### 7.3 Verificação pós-start (executada na janela)

```bash
set -a; . /etc/cloudif/forja-agent.env; set +a
export FORJA_PYTHON_REPLAY=/var/tmp/forja-python-contract.jsonl
export CONTRACT_REPLAY_BIN=/srv/cloudif/app-pointers/forja-agent-go-current/contract-replay
bash /srv/cloudif/app-pointers/forja-agent-go-current/scripts/verify-cutover.sh
```

Aceite: `cutover verification passed`; `/health` 200 com
`service=cloudif-forja-agent-v4`; `/readyz` 200; `/projects` 200; `/status`
200; `/project/file/history` 200; replay 12/12. O script usa o
`contract-replay` da release; não depende de Go instalado no host.

### 7.4 Critérios de abortar e voltar (NO-GO)

- replay com qualquer `FAIL`;
- `/readyz` ≠ 200 ou `/projects` ≠ 200;
- qualquer 5xx em `GET` de leitura;
- `fileops` não importado (contagem divergente);
- `POST /project/ensure` de teste falha em repo/webhook.

## 8. Rollback

O Python permanece instalado; o `fileops.db` original nunca é tocado pelo Go.

```bash
systemctl disable --now cloudif-forja-agent-go
systemctl start cloudif-forja-agent
sleep 2
set -a; . /etc/cloudif/forja-agent.env; set +a
bash /srv/cloudif/app-pointers/forja-agent-go-current/scripts/verify-rollback.sh
```

Aceite: `rollback verification passed`; `GET /health` 200
`{"ok":true,"service":"cloudif-forja-agent-v4"}` (serviço do Python),
`/projects` 200 com token e 403 sem token. O Python roda como root e continua
lendo o estado após o `chown` para `cloudif-forja`.

O que acontece com o estado no rollback:

- `projects/<slug>.json` é compatível nos dois sentidos (o Python ignora
  campos novos; o Go preserva campos desconhecidos);
- `events/` escritos pelo Go ficam no diretório (o Python não os lê);
- o histórico FileOps anterior ao cutover continua em `fileops.db`; eventos de
  arquivo criados durante a janela Go ficam só em `fileops/<slug>.jsonl`
  (um sentido; ver `MIGRATION.md` §3 Fase 4);
- a unit Go pode ficar desabilitada e o ponteiro `forja-agent-go-current`
  mantido para a próxima tentativa.

Se a janela falhar **antes** de o Go gravar qualquer coisa (por exemplo no
import do `fileops.db`), basta `systemctl start cloudif-forja-agent`; o JSONL
parcial pode ser removido com `rm -rf /var/lib/cloudif/forja-agent/fileops`
para deixar o diretório como estava.
