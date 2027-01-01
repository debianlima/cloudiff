# BLOCKED-HOST — multiservice-preview-executor (Go)

Itens de contrato que **não podem ser implementados nesta máquina** porque o
fonte/contrato autoritativo está no host da forja e a cópia local é reduzida.
Nada aqui foi inventado. Nenhum acesso a produção, SSH, segredo ou container foi
feito nesta sessão.

Data: 2026-12-14 · módulo `C:/Users/aluno/pgh-work/cloudiff-go/agents/multiservice-preview-executor`

## 1. O fato que bloqueia

| Evidência | Valor |
|---|---|
| Ponteiro da unidade no host | `multiservice-preview-executor-current` → `u47-w1-durable-network-20260904` (`forja-code.md` §2.2) |
| Tamanho medido desse release | **659 linhas / 53,2 KB** (`forja-code.md` §2.3) |
| Cópia local usada como referência | **362 linhas / 26 385 bytes** (`E:/pgh-work/repos/cloudiff-work/.../multiservice-preview-executor-current/cloudif-multiservice-preview-executor.py`) |
| Funcionalidades atribuídas ao release do host e **ausentes** na cópia local | `POST /v1/workspace-bridges`; MongoDB efêmero por preview (imagem Chainguard pinada, tmpfs 1 GB, limite 768 MB); `env-file` por serviço; segredos gerados efêmeros; `runtime_variable_collision` (409); probe com deadline de 90 s; rede `cloudif-preview-<id>` |
| Nome de rede na cópia local | `cloudif-<preview_id com _ → ->` = `cloudif-pv-<24hex>` |

Conclusão: a cópia local **não é** o release `u47`. O `README.md` deste módulo
afirmava que era; essa afirmação foi corrigida nesta sessão. A procedência exata
da cópia local é uma **LACUNA** — ela é suficiente para congelar o contrato de
fio observável (362 linhas, 67 casos de shadow) mas não para o release real.

Consequência prática: implementar `/v1/workspace-bridges`, Mongo, `env-file`,
segredos efêmeros ou `runtime_variables` a partir de `forja-code.md` §2.3 seria
**inventar contrato** (nomes de campos, códigos de erro, limites, efeitos
Docker, semântica de idempotência). O `CONTRACT.md` §10 já os declara fora do
escopo implementado, e a regra desta onda é implementar apenas o que tem
contrato e teste.

## 2. P0 bloqueados

| # | Item | Por que está bloqueado | O que falta (checklist do operador) |
|---:|---|---|---|
| 1 | `POST /v1/workspace-bridges` | a rota existe no release do host; nenhum documento descreve payload, resposta, status, efeitos Docker, TTL ou idempotência | `readlink -f` do ponteiro + `sha256sum`/`wc -l` do `.py` real; trecho da rota com o handler, schema de entrada/saída e efeitos; quem chama (broker em 18228 ou workspace-broker em 18206) |
| 2 | MongoDB efêmero, `env-file`, segredos efêmeros, `runtime_variable_collision` | só existe a lista de recursos; não há nomes de variáveis injetadas, formato do env-file, algoritmo/tamanho dos segredos, digest da imagem Mongo, contagem no limite de 1–16, nem regra de limpeza | trecho do `create_preview` que monta `--env-file`, cria o Mongo e gera segredos; nomes das env injetadas nos serviços; limites (tmpfs/memória/tmpfs do Mongo); quando o env-file é apagado; forma exata do erro 409 |
| 3 | `runtime_variables`, `generated_secrets`, `dependencies` no payload | sem schema (tipos, limites, colisão, redação, `secrets_included`) qualquer validação seria arbitrária | schema JSON dos três campos + regra de colisão (`runtime_variable_collision`) + o que o `cloudif-multiservice-preview-broker` (475 linhas, `127.0.0.1:18228`) envia de fato ao executor |
| 4 | Equivalência/shadow com o Python | **não bloqueado** — foi executado nesta sessão contra a cópia local (ver `shadow/out/report.md`) | — |

## 3. O que foi feito em vez de implementar

1. **Gate mecânico de deriva de contrato** (`internal/preview/extensions.go`):
   o executor detecta os campos do release do host (`runtime_variables`,
   `generated_secrets`, `dependencies`, `mongo`/`mongodb`, `env_file`,
   `workspace_bridge*`, `secrets`) no payload e:
   - em modo normal (default, igual ao legado): conta em
     `cloudiff_executor_unsupported_payload_fields_total{field}` e loga `warn`;
   - com `CLOUDIF_PREVIEW_STRICT_PAYLOAD=1`: responde
     `422 unsupported_contract_field` com `detail.fields` **antes de qualquer
     efeito Docker**, para que o canary falhe alto em vez de subir um preview sem
     as variáveis, segredos ou banco aprovados.
2. **Shadow diferencial** contra a cópia local do Python (67 casos, Docker falso
   em processo, sem daemon e sem segredo) — evidência do P0 #4.
3. **Cutover gateado** em `CUTOVER.md`, com o caminho condicional para produção
   apenas se o operador provar que o broker não usa as extensões.

## 4. Como desbloquear (read-only, ~15 min, sem segredo)

No host da forja, **somente leitura**:

```bash
readlink -f /srv/cloudif/app-pointers/multiservice-preview-executor-current
sha256sum /srv/cloudif/app-pointers/multiservice-preview-executor-current/*.py
wc -l /srv/cloudif/app-pointers/multiservice-preview-executor-current/*.py
# trechos (sem valores de segredo; só nomes de variável e estrutura)
grep -n "workspace-bridge" -A 40 /srv/cloudif/app-pointers/multiservice-preview-executor-current/*.py
grep -n "env-file\|generated_secret\|runtime_variable\|mongo" -A 20 /srv/cloudif/app-pointers/multiservice-preview-executor-current/*.py
```

E, no broker que chama o executor:

```bash
grep -n "18227\|workspace-bridges\|runtime_variables\|generated_secrets" \
  /srv/cloudif/app-pointers/multiservice-preview-current/*.py
```

Com esses trechos (ou com o arquivo de 659 linhas copiado para o repositório de
trabalho), os P0 1–3 passam a ter contrato e podem ser implementados e testados
no mesmo formato dos demais itens: `CONTRACT.md` congelado + testes de contrato +
caso novo na matriz de shadow.

## 5. Enquanto isso, o que o gate exige

O `CUTOVER.md` §4 lista o caminho alternativo: manter `CLOUDIF_PREVIEW_STRICT_PAYLOAD=1`
durante o canary e exigir **zero** ocorrências de
`cloudiff_executor_unsupported_payload_fields_total` no período de observação.
Sem essa prova, o cutover de produção permanece **NO-GO** por falta de escopo de
contrato — não por qualidade do binário.

## 6. Retomada 2026-12-14 (local, sem host)

- Gate de deriva endurecido: a detecção roda antes da validação (strict recusa
  mesmo payload inválido; default conta deriva mesmo quando a validação legada
  falha) e o caminho `POST /v1/workspace-bridges` (u47-only) passa a ser contado
  em `cloudiff_executor_unsupported_route_requests_total{route}` e classificado
  como `op="unsupported_route"` — a resposta de fio continua `404 not_found`.
- Coletor read-only do §4 automatizado em `deploy/host-readonly-evidence.sh`
  (não abre `EnvironmentFile`, recusa `/etc/*`, só lê `.py/.json/.yaml` dos
  ponteiros e imprime sha256/linhas/trechos).
- Unit systemd e scripts de cutover condicional/rollback em `deploy/`
  (`cutover.sh`, `rollback.sh`, `preflight.sh`, unit, env example, README).
- P0 1–3 continuam **BLOQUEADOS**: nada do contrato `u47` foi inventado.

## 7. Retomada 2026-12-17 — referência recuperada e rota portada

- `reference/host-u47.py` (659 linhas, sha256
  `ac21dbcc55522f05ccdb8e9ae302d9d1504115c5c96668fd88c26bc8be6dedf7`) foi
  recuperado do host em modo somente leitura e passou a ser a referência
  autoritativa local (nenhum acesso de escrita, `systemctl`, Docker de produção
  ou cutover).
- `POST /v1/workspace-bridges` foi portado para `internal/preview/bridge.go`
  com o handler em `internal/httpapi/server.go`; contrato em `CONTRACT.md`
  §2.1 e testes de rota, validação, idempotência, conflito, rollback de reload,
  health e cleanup. **O P0 1 deixa de ser bloqueio.**
- P0 2–3 (MongoDB efêmero, `env-file`, segredos efêmeros, `runtime_variables`)
  continuam fora do escopo implementado.
