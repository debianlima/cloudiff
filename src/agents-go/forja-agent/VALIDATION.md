# VALIDATION — forja-agent (Go)

Registro de verificação **executada**. Cada linha diz o comando, o resultado e
a evidência. O que depende de host real está marcado **BLOCKED-HOST** com o
comando exato; nada foi simulado como PASS.

Data: **2026-12-14** (horário local BRT).
Ambiente: Windows 11, `go version go1.26.3 windows/amd64`, Python 3.11.15
(apenas para o importador e o oráculo do digest). Nenhuma conexão SSH, nenhum
container, nenhuma unidade systemd e nenhum arquivo de produção foi tocado.
Nenhum segredo foi lido, copiado ou gravado.

## 1. Gates executados

| # | Comando | Resultado | Evidência |
|---|---|---|---|
| 1 | `gofmt -l .` | **PASS** — saída vazia | executado após a última edição |
| 2 | `go vet ./...` | **PASS** — sem achados | 14 pacotes |
| 3 | `go test ./... -count=1` | **PASS** — 12 pacotes `ok`, 2 `cmd` sem teste | 145 funções `Test*` |
| 4 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X …Version=0.2.0"` | **PASS** — `ELF 64-bit LSB executable, x86-64, statically linked, stripped` | 7.876.770 bytes |
| 5 | `CGO_ENABLED=0 go build` (host, smoke) | **PASS** — 8.117.248 bytes | binário `forja-agent.exe` |
| 6 | `go build ./cmd/contract-replay` | **PASS** — 9.004.032 bytes | ferramenta de replay |
| 7 | smoke HTTP do binário (porta 28095, token local) | **PASS** — ver §2 | logs + `curl` |
| 8 | `contract-replay` contra o binário Go | **PASS** — 12/12 casos | ver §3 |
| 9 | `scripts/verify-cutover.sh` contra o binário Go | **PASS** — `cutover verification passed`, exit 0 | ver §3.1 |
| 10 | `scripts/verify-cutover.sh` com `EXPECT_SERVICE` errado | **FAIL** esperado — `cutover verification failed: 1 check(s)`, exit 1 | prova que o script não simula PASS |
| 11 | `scripts/import-fileops.py` contra SQLite sintético | **PASS** — 2 linhas, IDs preservados; `--dry-run` não cria destino | ver §4 |
| 12 | `go test -race ./... -count=1` | **PASS** — 12 pacotes ok, sem data races | executado após a correção do ledger |
| 13 | `scripts/build-release.py --version 0.2.0` | **PASS** — `dist/forja-agent-go-0.2.0.tar.gz` (binários ELF64 estáticos, `SHA256SUMS`) | sha256 do tar no fim do pacote |
| 14 | `scripts/verify-cutover.sh` da release contra binário local | **PASS** — `cutover verification passed` com replay 12/12; **FAIL** esperado com `EXPECT_SERVICE=wrong-service` (exit 1) | executado em 2026-12-14 |

Nota de ambiente: o PATH do runtime Hermes desta sessão expôs um `git.exe`
inacessível da própria instalação; `internal/gitcli` passou com
`PATH="/c/Program Files/Git/cmd:/c/Program Files/Git/usr/bin:$PATH"` antes de
`go test`. Não é defeito do módulo (em Linux o runner usa o `git` do sistema).

### Saída de `go test ./...` (última execução)

```
?   cloudiff.local/agents/forja-agent/cmd/contract-replay   [no test files]
?   cloudiff.local/agents/forja-agent/cmd/forja-agent      [no test files]
ok  cloudiff.local/agents/forja-agent/internal/agent      6.724s
ok  cloudiff.local/agents/forja-agent/internal/config     3.617s
ok  cloudiff.local/agents/forja-agent/internal/domain     3.517s
ok  cloudiff.local/agents/forja-agent/internal/fileops    3.926s
ok  cloudiff.local/agents/forja-agent/internal/forgejo    6.602s
ok  cloudiff.local/agents/forja-agent/internal/gitcli     6.295s
ok  cloudiff.local/agents/forja-agent/internal/httpapi    7.001s
ok  cloudiff.local/agents/forja-agent/internal/identity   5.502s
ok  cloudiff.local/agents/forja-agent/internal/komodo     5.456s
ok  cloudiff.local/agents/forja-agent/internal/obs        3.557s
ok  cloudiff.local/agents/forja-agent/internal/replay     5.455s
ok  cloudiff.local/agents/forja-agent/internal/state      4.123s
```

## 2. Smoke do binário (executado)

Binário em `127.0.0.1:28095`, `FORJA_IDENTITY_MODE=disabled`, sem Forgejo,
sem Komodo, diretórios de estado em cópia temporária.

| Requisição | Resposta observada |
|---|---|
| `GET /health` | 200 `{"ok":true,"service":"cloudif-forja-agent-v4","time":…}` |
| `GET /healthz` | 200 com `version`, `uptime_seconds` |
| `GET /readyz` | 200 `{"ok":true,"checks":{"state_dir":"ok"}}` |
| `GET /projects` sem token | 403 `invalid_token` |
| `GET /projects` com token | 200 `{"ok":true,"projects":[]}` |
| `GET /status` | 200, Forgejo/Komodo `ok:false` por configuração ausente |
| `GET /project/file/history?project_slug=demo` | 200 `{"ok":true,"events":[]}` |
| `POST /project/file/commit` (sem Forgejo) | 502 `erro_lendo_arquivo` + `detail` |
| `POST /project/file/rollback` (sem histórico) | 404 `histórico válido não encontrado` |
| `GET /project/file/debug?project_slug=demo&path=a.html` | 200, `functions.git_fallback=false`, `implementation:"go"` |
| `POST /project/import-bundle` (corpo vazio) | 413 `invalid_bundle_size`, `max_bytes:268435456` |
| `HEAD /project/file/history` | 404 `{"ok":false}` |
| `PUT /project/file/history` | 501 `method_not_allowed` |
| `GET /metrics` | 200, `cloudiff_forja_agent_*` com `route="GET /project/file/history"` |

O corpo de `GET /health` (88 bytes) e o formato do envelope continuam iguais
aos do Python documentados em `forja-code.md` §8.2 / `CONTRACT.md` §1.

## 3. Replay de contrato local (executado)

`contract-replay -base http://127.0.0.1:28095 -transcript testdata/contract-readonly.jsonl -token <token>`

```
PASS health (200)
PASS head-health (200)
PASS healthz (200)
PASS readyz (200)
PASS projects-unauth (403)
PASS projects (200)
PASS status (200)
PASS project-status (404)
PASS file-history (200)
PASS file-history-unauth (403)
PASS file-debug (200)
PASS not-found (404)
ok: 12 cases matched http://127.0.0.1:28095
```

O comparador tem teste próprio (`internal/replay/replay_test.go`) que prova
detecção de status, chave ausente, tipo trocado e chave proibida.

### 3.1 `scripts/verify-cutover.sh` (executado)

Contra o mesmo binário:

```
PASS GET /health
PASS GET /healthz
PASS GET /readyz
PASS GET /projects without token -> 403
PASS GET /status -> 200
PASS GET /projects -> 200
PASS GET /project/file/history?project_slug=cutover-probe -> 200
... replay 12/12 ...
PASS contract replay (testdata/contract-readonly.jsonl)
cutover verification passed
exit=0
```

Contra o mesmo binário com `EXPECT_SERVICE=wrong-service`:

```
FAIL GET /health -> { "ok": true, "service": "cloudif-forja-agent-v4", ... }
...
cutover verification failed: 1 check(s)
exit=1
```

Ou seja: o verificador falha de verdade e não produz PASS sem resposta
correta.

## 4. Migração do ledger FileOps (executado)

SQLite sintético com 2 eventos (um `NULL` de `before_content`, um `""` real):

```
file_events rows: 2 across 1 projects
imported demo: 2 events
```

O leitor Go consome exatamente esse formato (`TestLegacyImporterFormatIsReadable`):
IDs preservados (próximo evento = 8 depois de importar o id 7), `NULL` continua
ausente e `""` continua vazio. O dry-run (`--dry-run`) só conta; o `--force`
faz backup antes de substituir.

## 5. Cobertura por comportamento (testes automatizados)

| Área | Testes |
|---|---|
| Ledger FileOps | IDs crescentes/persistentes, ordem e filtro, conteúdo binário e vazio, `Find`/`Latest` por status, linha truncada (com e sem `\n` final) isolada sem perder o evento seguinte, chave de idempotência, formato do importador |
| Commit de arquivo | create via POST, update via PUT com blob sha, fallback 409→PUT, `content_b64` inválido, slug/owner inválidos, transporte 502, recusa 502 + evento `failed`, replay idempotente, chave reutilizada, `expected_before_sha256` |
| Rollback | restaura `before_content`, DELETE quando o before era ausente, ignora evento `failed`, 404 sem histórico, replay idempotente por `target_event_id` |
| Debug | conteúdo omitido com preview, sem `data` do upstream, `functions` e `implementation` |
| Histórico | envelope exato, 50/100, alias `slug`, normalização `../bad`→`bad` |
| Import bundle | validação de 5 cabeçalhos + tamanho, projeto/repo, git ausente, digest, truncamento, 5 falhas de git mapeadas, redação de token no `detail`, fluxo completo com backup de branch e PATCH do default branch, idempotência por HEAD, credencial só em env |
| Git CLI | auth efêmera (URL sem userinfo, `extraHeader` escopado, redirects off, prompt off), 10 rejeições de URL insegura, redação de 5 formatos de segredo, exit code e `--version` reais |
| Authentik REST | mapeamento de usuário/grupo, ordem, `groups_obj` e fallback UUID, query curta sem chamada, configuração ausente, 403, JSON inválido |
| HTTP | 403 nas 5 rotas sem token, history 200/400, debug, commit 502, rollback 404, commit contra stub Forgejo (create+update+history+rollback), import-bundle cru (413/413/404), métricas com label limitado |
| Config | `FORJA_FILEOPS_DIR`, `FORJA_IMPORT_MAX_BYTES`, modo `rest` aceito |

## 6. Gates BLOCKED-HOST (comando exato)

Nenhum destes foi executado nesta sessão: exigem o host `forja` ou um
laboratório Linux com Forgejo/Komodo/Authentik. **Não são PASS.**

### 6.1 Replay contra o Python real

```bash
# no host, com o Python ainda rodando, somente leitura:
sudo bash -c 'set -a; . /etc/cloudif/forja-agent.env; set +a;
  cd /caminho/para/forja-agent &&
  FORJA_AGENT_BASE=http://127.0.0.1:18095 bash scripts/record-contract.sh /var/tmp/forja-python-contract.jsonl'

# depois de subir o Go (ou no laboratório apontando para o Python e depois o Go):
./contract-replay -base http://127.0.0.1:18095 \
  -transcript /var/tmp/forja-python-contract.jsonl -token "$FORJA_AGENT_TOKEN"
```

Aceite: 12/12 `PASS`, mesmo status, mesmas chaves, mesmos tipos. Qualquer
`FAIL` é drift de contrato e bloqueia o cutover.

### 6.2 SIGTERM drena 30 s

```bash
systemctl stop cloudif-forja-agent-go
journalctl -u cloudif-forja-agent-go -n 20 --no-pager | grep -E 'draining|stopped'
```

Aceite: log `shutdown requested; draining`, processo sai 0 em < 35 s, sem 5xx
para requisições em voo (rodar `curl` em loop durante o stop).

### 6.3 RSS ≤ 25 MB e p99 `/healthz` ≤ 20 ms

```bash
pid=$(systemctl show -p MainPID --value cloudif-forja-agent-go)
awk '/^VmRSS:/ {print $2" kB"}' /proc/$pid/status
for i in $(seq 1 100); do
  curl -s -o /dev/null -w '%{time_total}\n' http://127.0.0.1:18095/healthz
done | sort -n | tail -1
```

Aceite: `VmRSS` ≤ 25600 kB e maior `time_total` ≤ 0.020 s.

### 6.4 `kill -9` durante escrita (laboratório, estado descartável)

```bash
# com uma cópia do estado, não em produção:
for i in $(seq 1 50); do
  curl -s -o /dev/null -H "X-CloudIF-Token: $TOKEN" -X POST \
    -d '{"project_slug":"lab","owner":"cloudif","repo":"cloudif-lab","path":"a.html","content":"x"}' \
    http://127.0.0.1:18095/project/file/commit &
  sleep 0.05; kill -9 "$(systemctl show -p MainPID --value cloudif-forja-agent-go)"
  systemctl start cloudif-forja-agent-go
done
```

Aceite: todo `projects/*.json` e todo `fileops/*.jsonl` continuam parseáveis;
nenhum `id` repetido; `readyz` 200.

### 6.5 `import-bundle` com git e Forgejo reais

```bash
git clone --mirror https://<forgejo>/<origem>/<repo>.git /tmp/src.git
git -C /tmp/src.git bundle create /tmp/src.bundle --all
sha=$(sha256sum /tmp/src.bundle | cut -d' ' -f1)
size=$(stat -c%s /tmp/src.bundle)
curl -sS -o /tmp/out.json -w '%{http_code}\n' -X POST \
  -H "X-CloudIF-Token: $FORJA_AGENT_TOKEN" \
  -H "X-CloudIF-Project-Slug: <slug>" \
  -H "X-CloudIF-Source-Repository: <origem>/<repo>" \
  -H "X-CloudIF-Source-Branch: main" \
  -H "X-CloudIF-Source-Commit: $(git -C /tmp/src.git rev-parse HEAD)" \
  -H "X-CloudIF-Source-SHA256: $sha" \
  -H "Content-Length: $size" \
  --data-binary @/tmp/src.bundle http://127.0.0.1:18095/project/import-bundle
```

Aceite: 201, `target_commit == source_commit`, `git ls-remote` do alvo igual ao
commit, branch `cloudif-import-backup-*` ausente ao final, default branch
restaurado, `events/<slug>/source-import-*.json` criado. Repetir a mesma
chamada deve devolver 200 `idempotent:true` sem push.

### 6.6 Authentik REST vs `docker exec`

```bash
curl -fsS -H "Authorization: Bearer $FORJA_AUTHENTIK_TOKEN" \
  "$FORJA_AUTHENTIK_URL/api/v3/core/users/?search=ana&is_active=true&page_size=5" \
  | jq '.results[0] | {username,name,email,groups_obj}'

curl -fsS -X POST -H "X-CloudIF-Token: $FORJA_AGENT_TOKEN" \
  -d '{"q":"ana","type":"all"}' http://127.0.0.1:18095/identity/lookup | jq .
```

Aceite: para o mesmo `q`, os `items` do modo `rest` são iguais aos do modo
`docker-exec` (mesmos `username`/`full_name`/`email`/`groups[]`), exceto
diferença de busca documentada em D24. Também validar `FORJA_AUTHENTIK_TOKEN`
sem permissão ⇒ 502 `authentik_lookup_failed` (não 500).

### 6.7 Provisionamento via `docker exec`

```bash
docker exec authentik-server-1 ak shell -c "print('ok')"
docker exec cloudif-forgejo forgejo admin user list --limit 1
```

Aceite: os dois comandos funcionam com o usuário da unit Go (ou o modo
`docker-exec` é declaradamente indisponível e o cutover usa `rest`/`disabled`).

### 6.8 `fileops.db` real

```bash
sqlite3 /var/lib/cloudif/forja-agent/fileops.db \
  'select count(*), min(id), max(id) from file_events;'
python3 scripts/import-fileops.py \
  --source /var/lib/cloudif/forja-agent/fileops.db \
  --target-dir /var/lib/cloudif/forja-agent/fileops --dry-run
```

Aceite: a soma por projeto do dry-run é igual ao `count(*)`; depois do import,
`GET /project/file/history` devolve os IDs antigos e o próximo commit recebe
`max(id)+1`.

## 7. O que continua NÃO verificado

- Contrato do Python em produção (item 6.1) — **BLOCKED-HOST**.
- Comportamento do `git` real (bundle verify/clone/push) e do Forgejo sob push
  concorrente — **BLOCKED-HOST**.
- Authentik REST contra a instância real e contra o modo `ak shell` —
  **BLOCKED-HOST**.
- Drenagem SIGTERM, RSS, p99, `kill -9` — **BLOCKED-HOST**.
- Qualquer valor de configuração/segredo de produção — **[LACUNA]** por
  decisão: nada foi lido.
