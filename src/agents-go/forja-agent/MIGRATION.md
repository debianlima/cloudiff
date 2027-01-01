# MIGRATION — `cloudif-forja-agent` (Python) → `forja-agent` (Go)

Plano de migração sem tocar produção. Nada aqui foi executado no host `forja`
nesta entrega: o agente é uma implementação paralela, validada por testes
locais. O cutover exige aprovação do operador e os gates da §6.

## 1. Princípios

1. **Um escritor por vez.** Os dois agentes compartilham
   `/var/lib/cloudif/forja-agent/projects` e `events`; rodar ambos no mesmo
   diretório gera corrida (o Python não tem lock). O Python para antes do Go
   subir e volta a subir no rollback.
2. **Contrato congelado antes do código.** `CONTRACT.md` foi escrito a partir
   do código, não do relatório; os vetores do digest canônico vieram da
   implementação Python.
3. **Sem dependências novas em produção.** Binário estático, só biblioteca
   padrão, sem SQLite novo, sem fila externa.
4. **Rollback é o mesmo diretório.** O documento JSON do projeto é preservado
   campo a campo; voltar ao Python não perde dados.

## 2. Diferenças operacionais em relação ao Python

| Tema | Python | Go |
|---|---|---|
| Processo | `ThreadingHTTPServer`, 1 thread por requisição | `net/http`, pool de goroutines |
| Memória | 42,1 MB RSS medidos | alvo ≤ 25 MB (a medir no host; ver STATUS) |
| Estado | escrita direta (`write_text`) | tmp + `fsync` + rename, 0600, lock por slug |
| Histórico de arquivos | SQLite `fileops.db` (`file_events`) | ledger JSONL append-only por projeto em `FORJA_FILEOPS_DIR` (D17) |
| Commit de arquivo | Contents API + fallback git clone/push (v119) | Contents API (POST cria, PUT atualiza, 409/422 relê sha); sem fallback git |
| Importação de bundle | git CLI + PATCH repo | mesmo fluxo git CLI, atrás de interface, com `git` exigido só nesta rota |
| Filas | webhook abre thread ilimitada | 4 deploys simultâneos; excedente responde `queued:false` |
| Dependências de boot | `Requires=docker.service` nos executores | agente não exige Docker para subir |
| Identidade | `docker exec authentik-server-1 ak shell` | `docker-exec` (paridade), `rest` (API do Authentik, sem docker socket) ou `disabled` |
| Observabilidade | `/health` apenas | `/health`, `/healthz`, `/readyz`, `/metrics`, log JSON com `trace_id` |
| Encerramento | thread morta no restart | SIGTERM drena por 30 s |

## 3. Fases

### Fase 0 — contrato e testes (concluída nesta entrega)

- `CONTRACT.md` com todas as rotas, códigos e formas de erro, incluindo as
  rotas v118–v122 de arquivo e bundle (§12) e o modo REST do Authentik.
- Vetores golden do `change_set_digest` produzidos pela implementação Python
  (`internal/domain/changeset_test.go`).
- Testes de contrato HTTP para autenticação, allowlist, envelope, limites e
  rotas adicionais (`internal/httpapi/server_test.go`,
  `internal/httpapi/fileops_test.go`).
- Testes negativos por regra de validação (`internal/domain/changeset_test.go`,
  `internal/agent/service_test.go`, `internal/agent/fileops_test.go`,
  `internal/agent/importbundle_test.go`).
- Ferramenta de replay de contrato (`cmd/contract-replay`) e transcrição
  read-only (`testdata/contract-readonly.jsonl`), com teste local do
  comparador (`internal/replay/replay_test.go`).
- Importador do histórico `fileops.db` → JSONL (`scripts/import-fileops.py`)
  testado contra um SQLite sintético e contra o leitor Go
  (`TestLegacyImporterFormatIsReadable`).

### Fase 1 — laboratório (próximo passo, não executado)

1. Provisionar um host de teste (não `forja`) com o binário estático.
2. Copiar **uma cópia** de `/var/lib/cloudif/forja-agent` para o laboratório
   (nunca montar o diretório de produção direto) e rodar
   `scripts/import-fileops.py --source <cópia>/fileops.db --target-dir <cópia>/fileops`.
3. Apontar `FORGEJO_URL`/`FORGEJO_TOKEN`/`KOMODO_*` para um Forgejo/Komodo de
   teste (ou mock HTTP) com token próprio de laboratório.
4. Replay de contrato: gravar a transcrição contra o Python
   (`scripts/record-contract.sh`) e reexecutá-la contra o Go
   (`contract-replay -base <go> -transcript <gravada>`). O critério é status +
   chaves + tipos idênticos para as rotas read-only.
5. Exercitar as rotas de efeito em laboratório: `POST /project/file/commit`
   (criar, atualizar, arquivo >1 MiB), `POST /project/file/rollback`
   (restaurar, apagar, replay com `target_event_id`), `POST
   /project/import-bundle` (bundle real, branch existente, bundle inválido) e
   `/identity/lookup` nos modos `docker-exec` e `rest`.
6. Testes de falha: Forgejo 503, timeout de 30 s, `kill -9` durante escrita,
   dois `POST /project/ensure` concorrentes, git ausente no `PATH`.
7. Medir RSS e p99 de `/healthz` com 100 requisições.

Critério de saída: nenhuma diferença não documentada em §11 do `CONTRACT.md`;
RSS ≤ 25 MB; p99 `/healthz` ≤ 20 ms.

### Fase 2 — shadow em porta alternativa no `forja` (opcional, requer aprovação)

- Subir o Go em `127.0.0.1:18195` com `FORJA_STATE_DIR` **cópia** e token
  próprio, sem `FORGEJO_TOKEN`/`KOMODO_TOKEN` (só leitura e `/status` falhando
  de propósito).
- Não receber tráfego do Portal; aferir memória, logs e `/metrics`.
- Nenhuma escrita em produção.

### Fase 3 — cutover

Janela humana com a fila de deploy parada. Sequência:

```bash
# 1. backup do estado (root, no host; fora do escopo desta sessão)
tar -C /var/lib/cloudif -czf /var/backups/forja-agent-$(date +%Y%m%dT%H%M%S).tgz forja-agent

# 2. gravar o contrato read-only do Python ANTES de pará-lo
set -a; . /etc/cloudif/forja-agent.env; set +a
bash scripts/record-contract.sh /var/tmp/forja-python-contract.jsonl

# 3. parar o Python
systemctl stop cloudif-forja-agent
ss -ltnp | grep 18095   # deve estar livre

# 4. migrar o histórico FileOps (SQLite -> JSONL), com o agente parado
python3 scripts/import-fileops.py \
  --source /var/lib/cloudif/forja-agent/fileops.db \
  --target-dir /var/lib/cloudif/forja-agent/fileops --dry-run
python3 scripts/import-fileops.py \
  --source /var/lib/cloudif/forja-agent/fileops.db \
  --target-dir /var/lib/cloudif/forja-agent/fileops

# 5. instalar o Go (release imutável + ponteiro; pacote completo)
python3 scripts/build-release.py --version 0.2.0
# copiar dist/forja-agent-go-0.2.0/ para /srv/cloudif/app-releases/forja-agent-go/0.2.0/
ln -sfn /srv/cloudif/app-releases/forja-agent-go/0.2.0 /srv/cloudif/app-pointers/forja-agent-go-current
chown -R cloudif-forja:cloudif-forja /var/lib/cloudif/forja-agent

# 6. subir a unit Go (mesmo EnvironmentFile)
systemctl daemon-reload
systemctl start cloudif-forja-agent-go

# 7. verificar
bash scripts/verify-cutover.sh
contract-replay -base http://127.0.0.1:18095 -transcript /var/tmp/forja-python-contract.jsonl
journalctl -u cloudif-forja-agent-go -n 50 --no-pager
```

8. Exercitar uma rota de efeito real com um projeto de teste
   (`POST /project/ensure`), confirmar repo/webhook no Forgejo e o documento
   JSON no diretório de estado.
9. Reativar a fila e acompanhar `/metrics` e os eventos em `events/`.

### Fase 4 — rollback

```bash
systemctl stop cloudif-forja-agent-go
systemctl start cloudif-forja-agent     # unit Python permanece instalada
curl -fsS http://127.0.0.1:18095/health # {"ok":true,"service":"cloudif-forja-agent-v4"}
```

O estado é compatível nos dois sentidos: o Python lê os mesmos arquivos e
ignora campos que não conhece; o Go preserva campos que não conhece. Segredos
gerados (`forgejo_webhook_secret`, `komodo_webhook_token`) ficam no documento e
são reaproveitados pelos dois. A única perda possível são os eventos gravados
pelo Go em `events/`, que o Python não lê de volta.

O ledger FileOps é a exceção: `scripts/import-fileops.py` copia
`fileops.db` → `fileops/<slug>.jsonl` (um sentido). Se o rollback para o Python
acontecer depois de o Go já ter gravado eventos de arquivo, esses eventos
existem só no JSONL e não aparecem em `/project/file/history` do Python; o
`fileops.db` original permanece intacto durante o período Go, então o histórico
anterior ao cutover continua disponível no rollback.

## 4. Unit systemd proposta

Arquivo `cloudif-forja-agent-go.service` (não instalado nesta entrega):

```ini
[Unit]
Description=CloudIFF Forja Integration Agent (Go)
Documentation=file:/srv/cloudif/app-pointers/forja-agent-go-current/CONTRACT.md
After=network-online.target docker.service
Wants=network-online.target
# docker.service NÃO é Requires: o agente sobe sem Docker e reporta o estado
# das dependências em /status. Isso evita a falha de dependência de 2026-12-13.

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

Observações:

- `cloudif-forja` é um usuário de sistema dedicado; o Python hoje roda como
  `root`. A unit não precisa de root para nenhuma rota migrada.
- `FORJA_IDENTITY_MODE=rest` usa a API do Authentik por HTTPS e não precisa do
  socket do Docker. `docker-exec` exige o binário `docker` e acesso a
  `/var/run/docker.sock` (conflita com `ProtectSystem=strict` e o grupo
  `docker`); o provisionamento de usuário no Forgejo continua via `docker exec`
  e só é exercitado em `POST /project/membership/reconcile`.
- `git` é usado apenas por `POST /project/import-bundle`; `ProtectSystem=strict`
  permite executá-lo (leitura de `/usr/bin`) e `PrivateTmp=yes` dá o diretório
  temporário gravável.
- `StateDirectory=cloudif/forja-agent` cria `/var/lib/cloudif/forja-agent` com o
  dono correto (o caminho é relativo a `/var/lib`); se o diretório já existe
  com outro dono, ajuste com `chown -R cloudif-forja:` no cutover.
- `MemoryMax=64M` é folga sobre o alvo de 25 MB; não é medição.
- `EnvironmentFile=-/etc/cloudif/forja-agent-go.env` (opcional) carrega depois
  do arquivo legado e vence, para não editar o env do Python.

## 5. Compatibilidade de estado

| Item | Situação |
|---|---|
| `projects/<slug>.json` | mesmo caminho, mesmo formato; campos desconhecidos preservados |
| `updated_at` | reescrito em toda gravação, formato `YYYY-MM-DDTHH:MM:SS` local |
| `events/<slug>/<kind>-<unix>.json` | mesmo padrão; sobrescreve no mesmo segundo (igual ao Python) |
| `fileops.db` | **não usado** pelo Go; `fileops/<slug>.jsonl` é o ledger novo (D17) e `scripts/import-fileops.py` importa o histórico |
| Artefatos staged | `artifacts/<art_…>.bin` + `.json`, TTL 24 h, mesmos nomes |
| Segredos | gerados com `crypto/rand` 32 bytes base64url (equivalente a `token_urlsafe(32)`) |

## 6. Gates de aceite

Status desta entrega entre colchetes.

| Gate | Como | Estado |
|---|---|---|
| `go test ./...` | 12 pacotes | **PASS** (executado em 2026-12-14) |
| `go vet ./...` | sem achados | **PASS** |
| `gofmt -l .` | vazio | **PASS** |
| build estático | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` | **PASS** (7.876.770 bytes, ELF64 estático, `-s -w`) |
| smoke do binário | `/health`, `/projects` 403/200, `/status`, `/metrics`, HEAD, 501, `file/*`, `import-bundle` | **PASS** (porta 28095 local; ver VALIDATION.md) |
| `verify-cutover.sh` | script de verificação da janela | **PASS** contra o binário local (`exit 0`); **FAIL** com `EXPECT_SERVICE` errado (`exit 1`) |
| replay local do contrato | `contract-replay` contra o binário Go | **PASS** (12 casos read-only) |
| contrato vs Python | gravar com `record-contract.sh` no host e reexecutar contra o Go | **BLOCKED-HOST** (precisa do Python rodando no `forja`/lab) |
| rotas de arquivo (`file/*`) e bundle | equivalência com o Python | **PASS** em teste unitário/contrato local; **BLOCKED-HOST** o replay contra o Python e o git push real |
| import-bundle com git real | `git bundle verify/clone/push` no Forgejo de lab | **BLOCKED-HOST** (runner fake cobre o fluxo; git real só no lab) |
| Authentik REST | `GET /api/v3/core/{users,groups}/` com token de serviço | **BLOCKED-HOST** (httptest cobre o mapeamento) |
| falha de Forgejo | 503 → 404/502 mapeados | **PASS** em teste unitário; **BLOCKED-HOST** com upstream real |
| `kill -9` durante escrita | arquivo JSON/JSONL válido após restart | **BLOCKED-HOST** (teste unitário cobre linha truncada) |
| SIGTERM drena 30 s | systemd stop | **BLOCKED-HOST** (Windows não envia SIGTERM) |
| RSS ≤ 25 MB | `/proc/<pid>/status` no Linux | **BLOCKED-HOST** (alvo, não medido) |
| p99 `/healthz` ≤ 20 ms | 100 requisições | **BLOCKED-HOST** (não medido) |
| `docker exec` de identidade/provisionamento | binário docker + containers | **BLOCKED-HOST** |
| migração do histórico `fileops.db` | `scripts/import-fileops.py` | **PASS** contra SQLite sintético + leitor Go; **BLOCKED-HOST** no `fileops.db` real |

## 7. Riscos e mitigação

| Risco | Mitigação |
|---|---|
| Duplo escritor no mesmo diretório | parar o Python antes de subir o Go; nunca rodar os dois |
| Ledger FileOps em formato novo | `scripts/import-fileops.py` preserva `id` e conteúdo; rollback mantém `fileops.db` intacto e o JSONL só para forense |
| `import-bundle` depende do binário `git` | `FORJA_GIT_BINARY` explícito; ausência ⇒ 503 `git_unavailable`, nunca efeito parcial; o fluxo mantém branch de backup até verificar o HEAD |
| Credencial git em URL/argv | helper HTTPS canônico + `GIT_CONFIG_*` com `extraHeader` escopado e `followRedirects=false`; saída redigida antes de log/resposta |
| Identidade via `docker exec` | `FORJA_IDENTITY_MODE=rest` no cutover (sem socket); `disabled` como fallback conservador |
| Release com migração vazia (bug do Python) | Go recusa com 422 `migration_bundle_failed` (D4); comunicar ao operador |
| Change set >1 MiB por arquivo | Go usa Contents API; se o Forgejo recusar, o erro é 502 `change_commit_failed` e a branch é limpa |
| Memória/CPU não medidas no Linux | medir na fase 1 antes do cutover |
| Token em ambiente | `EnvironmentFile` 0600 root; o binário não loga valores |
| `fileops.db` real não testado | dry-run do importador no host antes do cutover; contagem de linhas conferida com `sqlite3 ... 'select count(*) from file_events'` |

## 8. Ordem de implementação do restante

1. ~~`/project/file/history`~~ — concluído com ledger JSONL (D17).
2. ~~`/project/file/commit` e `/project/file/rollback`~~ — concluído com
   Contents API, `expected_sha256` opcional e replay idempotente (D25).
3. ~~`/project/import-bundle`~~ — concluído com git CLI atrás de interface;
   falta exercitar com um bundle e um Forgejo reais (BLOCKED-HOST).
4. ~~Adaptador REST do Authentik~~ — concluído (`FORJA_IDENTITY_MODE=rest`);
   falta validar contra o Authentik real (BLOCKED-HOST).
5. Laboratório: replay de contrato, importação do `fileops.db` real, medição de
   RSS/p99 e `kill -9`; depois a janela de cutover do `CUTOVER.md`.
