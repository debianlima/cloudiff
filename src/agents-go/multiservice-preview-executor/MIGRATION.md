# MIGRATION — multiservice-preview-executor (Python → Go)

Fase: **implementação paralela, sem produção**. Nada neste documento foi
executado no host da forja; não há SSH, token, container ou unit alterada.

## 1. Origem e destino

| Item | Origem (rolling) | Destino (Go) |
|---|---|---|
| Unidade | `cloudif-multiservice-preview-executor.service` | mesmo nome (cutover sem tocar no broker) |
| ExecStart | `/srv/cloudif/app-pointers/multiservice-preview-executor-current/cloudif-multiservice-preview-executor.py` | `/opt/cloudiff/multiservice-preview-executor/current/multiservice-preview-executor` |
| Porta | `10.62.91.2:18227` | idem |
| Token | `CLOUDIF_PREVIEW_EXECUTOR_TOKEN` | idem (mesmo EnvironmentFile) |
| Estado | `/var/lib/cloudif/multiservice-preview-executor/previews.db` (SQLite) | `.../previews.json` (JSON atômico 0600) |
| Runtime | Python 3.14, `ThreadingHTTPServer`, `subprocess docker` | Go 1.26.3, binário estático, Docker Engine API |

O contrato de fio está em [CONTRACT.md](CONTRACT.md). O binário Go preserva
rotas, códigos, chaves JSON, headers e semântica de idempotência; diferenças
declaradas estão na §9 do CONTRACT.

## 2. Por que Go (ADR-0001)

- binário único estático (`CGO_ENABLED=0`), 7,19 MB medido nesta migração vs.
  ~20 MB RSS mínimos de um processo Python de 19 linhas;
- sem GIL/threads por requisição; `context`, timeouts e shutdown graciosos;
- Docker atrás de interface e via API HTTP (sem `subprocess`, sem parse de texto);
- mesma stack ADR das demais ondas, sem alterar o plano de controle.

A exceção C++ (`WC-CPP-AGENT`) está autorizada pelo ADR-0001.

## 3. Pré-requisitos no host (cutover)

1. Go 1.26.3 no pipeline de build (não precisa no host de execução).
2. Docker Engine acessível em `/var/run/docker.sock` (hoje 29.5.2).
3. Usuário de sistema `cloudiff-preview` e grupo `docker` existente.
4. `/etc/cloudif/multiservice-preview-executor.env` com o token (modo 0600,
   root) — reutilizado do legado.
5. Estado migrado opcional: o executor **não lê** o SQLite legado. Previews
   antigos não são reconstruídos; eles expiram/ficam órfãos no Docker e devem ser
   reconciliados/removidos manualmente no cutover. Previews novos usam o JSON.

## 4. Build reprodutível

```bash
cd agents/multiservice-preview-executor
go test ./... && go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags='-s -w' -o multiservice-preview-executor \
  ./cmd/multiservice-preview-executor
sha256sum multiservice-preview-executor
```

Instalação por release imutável + ponteiro, como o padrão atual:

```text
/opt/cloudiff/multiservice-preview-executor/releases/<versão>/multiservice-preview-executor
/opt/cloudiff/multiservice-preview-executor/current -> releases/<versão>
```

## 5. systemd unit (endurecida, mesmo nome)

Substitui a unit atual, mantendo `EnvironmentFile`, porta e `SupplementaryGroups=docker`.
Remove `Requires=docker.service` (causa da falha de dependência no boot de
2026-12-13, `forja-code.md` §9.1) e confia em `After=` + restart + `/readyz`:

```ini
[Unit]
Description=CloudIFF multiservice preview executor (Go)
Documentation=file:/opt/cloudiff/multiservice-preview-executor/current/README.md
Wants=network-online.target
After=network-online.target docker.service
StartLimitIntervalSec=0

[Service]
Type=simple
User=cloudiff-preview
Group=cloudiff-preview
SupplementaryGroups=docker
EnvironmentFile=/etc/cloudif/multiservice-preview-executor.env
Environment=CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_HOST=10.62.91.2
Environment=CLOUDIF_MULTISERVICE_PREVIEW_EXECUTOR_PORT=18227
Environment=CLOUDIF_PREVIEW_EXECUTOR_STATE=/var/lib/cloudif/multiservice-preview-executor/previews.json
Environment=DOCKER_HOST=unix:///var/run/docker.sock
ExecStart=/opt/cloudiff/multiservice-preview-executor/current/multiservice-preview-executor
Restart=on-failure
RestartSec=2s
TimeoutStopSec=30s
KillSignal=SIGTERM
StateDirectory=cloudif/multiservice-preview-executor
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectClock=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectHostname=yes
ProtectProc=invisible
ProcSubset=pid
RestrictNamespaces=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictRealtime=yes
SystemCallArchitectures=native
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
CapabilityBoundingSet=
AmbientCapabilities=
UMask=0077
MemoryMax=256M
TasksMax=256
ReadWritePaths=/var/lib/cloudif/multiservice-preview-executor
IPAddressAllow=127.0.0.0/8
IPAddressAllow=10.0.0.0/8
IPAddressAllow=172.16.0.0/12
IPAddressAllow=192.168.0.0/16
IPAddressDeny=any

[Install]
WantedBy=multi-user.target
```

Notas:

- O socket do Docker continua sendo **root-equivalente**. O usuário dedicado
  reduz o blast radius do processo, não o poder do socket. Não exponha a porta
  fora da rede interna (`IPAddressDeny=any` + allowlist).
- `StateDirectory` cria o diretório com dono correto; o estado é `0600`.
- `MemoryMax=256M` é folgado para o modo preview; ajustar após medir RSS
  (`systemctl show -p MemoryCurrent`). Alvo do ADR: ≤25 MB em repouso.
- `TimeoutStopSec=30s` casa com o shutdown gracioso do binário.

## 6. Fases de cutover

### Fase 0 — contrato congelado (feito)

Golden tests em Go (`internal/httpapi`, `internal/preview`) replicam payloads,
status, headers e erros do Python. Nenhum host tocado.

### Fase 1 — laboratório (obrigatório antes de qualquer tráfego)

1. Subir o binário Go em Docker de laboratório com `CLOUDIF_PREVIEW_EXECUTOR_STATE`
   próprio e token próprio.
2. Replay de payloads reais gravados do broker (sem segredos): comparar
   status HTTP, chaves, tipos e efeitos Docker (nomes, labels, rede, portas).
3. Idempotência: mesmo payload 3× → 1 rede, N containers, 2ª/3ª com
   `idempotent:true`.
4. `kill -9` durante `docker run` e retry com o mesmo `preview_id` → containers
   antigos removidos (prefixo), sem duplicação.
5. Docker parado → `POST` retorna `502 docker_operation_failed`; `/readyz` 503.
6. Proxy: cookie/`Authorization` não chegam ao upstream; `X-Forwarded-Prefix`
   correto; 410 após TTL; resposta > 2 MiB → 502.

### Fase 2 — canary de tráfego (sem produção pública)

O broker aceita `CLOUDIF_PREVIEW_EXECUTOR_URL`. Em uma janela acordada:

1. subir o Go em `10.62.91.2:18237` (porta alternativa) com estado isolado;
2. apontar o broker para `:18237` **apenas para um projeto de teste**;
3. criar/consultar/remover preview pelo portal e comparar com o Python;
4. reverter `CLOUDIF_PREVIEW_EXECUTOR_URL` para `:18227`.

Não rodar Go e Python no mesmo `preview_id`/rede ao mesmo tempo: os efeitos
Docker seriam duplicados.

### Fase 3 — cutover da unit

```bash
systemctl stop cloudif-multiservice-preview-executor.service   # Python
systemctl daemon-reload
systemctl start cloudif-multiservice-preview-executor.service  # Go
curl -sS http://10.62.91.2:18227/health
curl -sS http://10.62.91.2:18227/readyz
systemctl show -p MemoryCurrent,MainPID cloudif-multiservice-preview-executor
```

Manter a release Python e o ponteiro antigo intactos.

### Fase 4 — observação

- `cloudiff_executor_requests_total{code}` sem 5xx inesperado;
- `cloudiff_executor_previews{status}` coerente com `docker ps`;
- `journalctl -u cloudif-multiservice-preview-executor -o json` com
  `request_id`, sem corpo de request e sem token;
- TTL: previews expirados somem em ≤10 s após `expires_at`.

## 7. Rollback

```bash
systemctl stop cloudif-multiservice-preview-executor.service    # Go
systemctl start cloudif-multiservice-preview-executor.service   # Python (unit antiga)
```

Rollback não apaga `previews.json`. Previews criados pelo Go e ainda running
continuam roteáveis pelo Python **não** (o Python só lê `previews.db`), então:

1. listar `docker ps` com prefixo `cloudif-pv-`;
2. remover containers/rede dos previews criados na janela Go (ou deixar expirar
   pelo TTL — o loop Go para no stop, então a remoção é manual);
3. restaurar o broker para `:18227` (inalterado no cutover normal).

## 8. Testes de equivalência (checklist)

| Teste | Aceite |
|---|---|
| Contrato HTTP (status, chaves, tipos, headers) | idêntico ao golden Python |
| Idempotência 3× | 1 efeito, `idempotent:true` nas repetições |
| Imagem mutável/label divergente/root | 409 antes de qualquer recurso |
| Health falha | 409 `preview_healthcheck_failed`, containers e rede removidos |
| Docker parado | 502 tipado, sem estado parcial; `/readyz` 503 |
| `kill -9` no create + retry | sem container órfão com o mesmo nome; converge |
| Concorrência > semáforo | 503 + `Retry-After`, memória estável |
| Proxy | filtros de cookie/authorization/set-cookie, strip e 2 MiB |
| TTL | remoção em ≤10 s; proxy 410 |
| Recursos | RSS ≤25 MB em repouso; p99 `/healthz` ≤20 ms |

## 9. Riscos residuais

1. **Divergência de release**: a cópia local (362 linhas) não tem
   `/v1/workspace-bridges`, MongoDB opcional nem segredos efêmeros do release do
   host (`u47`, 659 linhas). O cutover exige decidir se esses recursos entram no
   escopo (ver STATUS.md).
2. **Estado não migrado**: `previews.db` não é lido; previews antigos precisam
   de tratamento manual.
3. **Docker API sem versão fixa**: usa caminhos não versionados; compatível com
   Engine 29.x, mas fixar `DOCKER_API_VERSION` é decisão futura.
4. **Socket Docker = root**: hardening do processo não substitui um
   socket-proxy; fase futura.
5. **Sem medição real** de RSS/p99 nesta máquina (sem host/lab). Metas do ADR
   continuam alvo, não fato.

## 10. O que esta migração deliberadamente não fez

- não tocou produção, SSH, containers, systemd ou segredos;
- não criou SQLite;
- não alterou broker, portal, rotas ou payloads;
- não implementou recursos ausentes na referência local;
- não apagou o executor Python (rollback preservado).
