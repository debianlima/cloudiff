# deploy — cutover condicional e rollback (multiservice-preview-executor)

Artefatos para o cutover da unit `cloudif-multiservice-preview-executor.service`
(Python → Go) **na mesma unit, porta e `EnvironmentFile`**. Nada aqui foi
executado no host da forja; o host só entra nas fases 2+ do `CUTOVER.md`.

| Arquivo | Papel |
|---|---|
| `cloudif-multiservice-preview-executor.service` | Unit endurecida, mesmo nome; `Environment=CLOUDIF_PREVIEW_STRICT_PAYLOAD=1` no caminho condicional (`EnvironmentFile` vence se definir a chave). |
| `multiservice-preview-executor.env.example` | Modelo do `EnvironmentFile` legado (`0600 root:root`); nunca gravar token real no repositório. |
| `preflight.sh` | Checagens **read-only** (root, env file, token configurado sem imprimir, unit legada ativa e em Python, unit nova presente, `STRICT=1`, binário ELF estático, `-version`, usuário/diretório de estado, Docker). |
| `cutover.sh` | Gateado por `CLOUDIF_CUTOVER_CONFIRM=YES` e `BIN=...`; roda preflight, faz backup da unit legada/estado, instala release imutável + ponteiro, troca a unit, sobe e valida (`/healthz`, `/readyz` docker+state, `/health`, 401 sem token, `/metrics` com build_info, contadores de deriva em zero, `STRICT=1` no `/proc/<pid>/environ` no caminho condicional). Em erro, chama `rollback.sh --auto`. |
| `rollback.sh` | Restaura o fragmento da unit legada do backup, `daemon-reload`, restaura o ponteiro `current`, sobe o Python e valida `/health` + 401. Lista previews Go órfãos a partir de `previews.json`; `CLEANUP_GO_PREVIEWS=1` remove **apenas** os containers registrados no estado (não faz varredura cega `cloudif-pv-*`). |
| `host-readonly-evidence.sh` | Coletor **read-only** do que falta para os P0 1–3 (`BLOCKED-HOST.md` §4). Nunca abre `EnvironmentFile`; recusa `/etc/*`. |

## Caminho condicional (CUTOVER.md §4)

```bash
# 1. binário estático + hash no ticket (gate G7)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' \
  -o mpe ./cmd/multiservice-preview-executor
sha256sum mpe && ./mpe -version        # multiservice-preview-executor 0.1.0-go.1

# 2. no host, como root, com BIN apontando para o artefato do gate G7
export BIN=/root/cutover/mpe
./preflight.sh
CLOUDIF_CUTOVER_CONFIRM=YES CUTOVER_PATH=conditional ./cutover.sh

# 3. rollback ensaiado / de emergência (restaura a unit Python do backup)
./rollback.sh                          # interativo
./rollback.sh --auto                   # usado pelo cutover em falha
CLEANUP_GO_PREVIEWS=1 ./rollback.sh    # remove também os containers Go listados
```

Critério do caminho condicional: `STRICT=1` ativo, `cloudiff_executor_unsupported_payload_fields_total`
e `cloudiff_executor_unsupported_route_requests_total` em **zero** nas 24 h de
observação; qualquer `422 unsupported_contract_field` ou incremento desses
contadores = rollback imediato.

## Limites conhecidos

- Os scripts foram validados com `bash -n` nesta máquina; não há `systemd`,
  `docker` real nem host da forja aqui — o ensaio é na Fase 1/2 do `CUTOVER.md`.
- `previews.db` (SQLite legado) não é lido pelo Go e `previews.json` não é lido
  pelo Python: previews da janela Go ficam órfãos após rollback (listados pelo
  `rollback.sh`).
- `CUTOVER_PATH=full` só é permitido depois de P0 1–3 fechados com contrato do
  host; a unit pode então omitir `Environment=CLOUDIF_PREVIEW_STRICT_PAYLOAD=1`.
