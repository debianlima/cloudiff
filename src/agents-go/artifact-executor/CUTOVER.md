# CUTOVER — artifact-executor (Go) na porta 18216

Este documento é o **gate operacional** para substituir
`cloudif-artifact-executor.service` (Python) pelo binário Go. Nada aqui foi
executado no host `forja` nesta rodada: a evidência de laboratório está em
[`VALIDATION.md`](VALIDATION.md); o que depende do host está em **§6 —
BLOCKED-HOST**, com o comando exato para o operador.

Regras que não mudam:

- Python permanece instalado e é o rollback; `artifacts.sqlite3` nunca é
  apagado nem migrado destrutivamente.
- O estado Go (`state/results/*.json`) é **evidência de teste**, não autoridade
  de produção (contrato D-1). A autoridade continua no BuildBroker/PostgreSQL.
- Nenhum segredo é impresso, copiado para o repositório ou passado em argv.
- Cutover só dentro da janela combinada e com todos os gates obrigatórios
  verdes.

## 1. Artefatos e hashes

| Artefato | Destino | sha256 |
|---|---|---|
| `artifact-executor-linux-amd64` (7.749.794 B, ELF estático, stripped) | `/opt/cloudiff/artifact-executor/artifact-executor` | `35a4008c31954095fd86fbf8a352a5cb6b554004940eb401dbf13c4d19f0d770` |
| `state-migrate-linux-amd64` (4.350.114 B, ELF estático, stripped) | `/opt/cloudiff/artifact-executor/state-migrate` | `eaa03f88a0806e43d25ca84dc26685388c0420c2397396fb9d15abf62b17e6d7` |

Instalação lado a lado (não substitui nada do Python):

```bash
sudo install -d -m 0755 /opt/cloudiff/artifact-executor
sudo install -m 0755 bin/artifact-executor-linux-amd64 /opt/cloudiff/artifact-executor/artifact-executor
sudo install -m 0755 bin/state-migrate-linux-amd64  /opt/cloudiff/artifact-executor/state-migrate
sudo install -d -m 0700 /var/lib/cloudif/artifact-executor
sudo install -d -m 0755 /srv/cloudif/artifacts
```

## 2. Gate de entrada (`scripts/cutover-gate.sh`)

O script é **somente leitura**: não imprime valores de segredo (apenas nomes de
variáveis), não inicia/para unidades e não escreve nos roots.

```bash
sudo EXPECTED_SHA256=35a4008c31954095fd86fbf8a352a5cb6b554004940eb401dbf13c4d19f0d770 \
  scripts/cutover-gate.sh
```

Critérios (o script falha com `NO-GO` se qualquer obrigatório falhar):

| Gate | Verificação | Critério |
|---|---|---|
| G1 | `sha256sum` do binário | igual ao hash acima |
| G2 | `docker info` | Engine responde; versão registrada |
| G3 | `/etc/cloudif/artifact-executor-go.env` | modo `0600`; tokens, `SYFT_IMAGE`, `TRIVY_IMAGE`, chaves e catálogo preenchidos |
| G4 | imagens de scanner | `SYFT_IMAGE`/`TRIVY_IMAGE` fixadas por `@sha256:` e presentes localmente |
| G5 | cache Trivy | `db/trivy.db` existe e idade ≤ `MAX_DB_AGE_DAYS` (default 45) |
| G6 | catálogo × base | `baseImages.static…imageId` == `docker image inspect` da imagem do catálogo |
| G7 | roots | `/var/lib/cloudif/artifact-executor` e `/srv/cloudif/artifacts` existem e são graváveis |
| G8 | porta 18216 | livre (ou ocupada apenas pelo Python, que será parado na janela) — reporte |
| G9 | Forja | `GET /project/archive?project_slug=<slug>&ref=main` responde 200 com token interno |
| G10 | unidade Python | ativa/desabilitada conforme o momento (reporte) |

Exemplo de saída verde em laboratório (paths override):

```text
PASS  binary sha256 matches VALIDATION.md (35a4008c…19f0d770)
PASS  base imageId matches catalog (sha256:e4ff9570…d72b7)
PASS  port 19218 is free
== summary: PASS=35 WARN=1 FAIL=0 ==
GO for the soak/cutover window (review WARN items)
```

## 3. Preparação (fora da janela, sem parar o Python)

1. **Backup lógico do SQLite** (WAL-safe, não destrutivo):

   ```bash
   sudo install -d -m 0700 /root/cloudiff-cutover
   sudo sqlite3 /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
     ".backup '/root/cloudiff-cutover/artifacts-$(date +%Y%m%d-%H%M%S).sqlite3'"
   ```

2. **Export JSON** para o import (formato `sqlite3 -json`):

   ```bash
   sudo sqlite3 -json /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
     'select * from artifacts' | sudo tee /root/cloudiff-cutover/artifacts.json >/dev/null
   sudo python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("rows=%d"%len(d))' \
     /root/cloudiff-cutover/artifacts.json
   ```

3. **Dry-run do import** (não escreve nada):

   ```bash
   sudo /opt/cloudiff/artifact-executor/state-migrate \
     -rows /root/cloudiff-cutover/artifacts.json \
     -state /var/lib/cloudif/artifact-executor -dry-run
   # esperado: rows=N records=N statuses=… with_result=… oldest=… newest=…
   #           dry-run: no evidence written
   ```

4. **Soak em `:19216` com roots separados** (não contamina o estado real):

```bash
sudo install -m 0644 deploy/cloudif-artifact-executor-go.service /etc/systemd/system/
sudo install -d -m 0755 /etc/systemd/system/cloudif-artifact-executor-go.service.d
sudo install -m 0644 deploy/soak.conf /etc/systemd/system/cloudif-artifact-executor-go.service.d/soak.conf
# o drop-in fixa bind 127.0.0.1:19216, roots de soak e adiciona ReadWritePaths
# (ProtectSystem=strict exige liberar /var/lib/cloudif/artifact-executor-soak e
#  /srv/cloudif/artifacts-soak; sem isso o readyz fica 503 e nada e gravado).

sudo mkdir -p /srv/cloudif/artifacts-soak /var/lib/cloudif/artifact-executor-soak
sudo systemctl daemon-reload
sudo systemctl enable --now cloudif-artifact-executor-go.service
```

5. **Checklist do soak** (mínimo 24 h ou uma janela acordada):

   ```bash
   curl -s localhost:19216/health
   curl -s localhost:19216/healthz
   curl -s localhost:19216/readyz
   curl -s localhost:19216/metrics | grep -E 'builds_total|builds_inflight|build_failures_total'
   curl -s -o /dev/null -w '%{http_code}\n' localhost:19216/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef   # 401
   # build de fumaça (slug permitido, build_id novo):
   TOKEN=$(sudo grep -E '^CLOUDIF_ARTIFACT_EXECUTOR_TOKEN=' /etc/cloudif/artifact-executor-go.env | cut -d= -f2-)
   BUILD_ID=$(python3 -c 'import uuid;print(uuid.uuid4())')
   curl -s -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
     -d "{\"project_slug\":\"validacao-botao-cloudif-iff1860746\",\"build_id\":\"$BUILD_ID\"}" \
     localhost:19216/v1/artifacts | python3 -m json.tool
   curl -s -H "Authorization: Bearer $TOKEN" localhost:19216/v1/artifacts/$BUILD_ID | python3 -m json.tool
   ```

   Critérios de saída do soak:

   - `/health` idêntico ao contrato (mesmas chaves/valores);
   - 401/404/400 com os mesmos corpos do Python;
   - build de fumaça com `artifact_image_id`, `sbom_sha256`, `scanner_sha256`,
     `runtime_proof.user=65532:65532`, `published_ports=[]`, `listen_port=8080`;
   - `GET` devolve o resultado persistido; replay em `succeeded` devolve
     `idempotent:true` **sem** novo build; em `blocked` reconstrói;
   - `/metrics` com `builds_total`/`requests_total` e sem `builds_inflight` preso;
   - `journalctl -u cloudif-artifact-executor-go.service` sem erros repetidos;
   - RSS estável (`systemctl show -p MemoryCurrent`), sem órfãos
     (`docker ps --filter name=cloudiff-artifact-proof-` vazio).

   Se o soak reprovar, **não há cutover**: mantenha o Python e registre o
   defeito com o log do soak.

## 4. Cutover (dentro da janela)

```bash
# 0) janela aberta; soak aprovado; gate reexecutado com o binário final
sudo scripts/cutover-gate.sh

# 1) parar o Python (rollback imediato disponível)
sudo systemctl stop cloudif-artifact-executor.service
sudo systemctl disable cloudif-artifact-executor.service

# 2) importar o snapshot legado para o estado Go real (uma vez)
sudo /opt/cloudiff/artifact-executor/state-migrate \
  -rows /root/cloudiff-cutover/artifacts.json \
  -state /var/lib/cloudif/artifact-executor
# esperado: imported=N kept=0 verified=N mismatches=0

# 3) remover o drop-in de soak e subir na porta do contrato
sudo rm -f /etc/systemd/system/cloudif-artifact-executor-go.service.d/soak.conf
sudo rmdir /etc/systemd/system/cloudif-artifact-executor-go.service.d 2>/dev/null || true
sudo systemctl daemon-reload
sudo systemctl enable --now cloudif-artifact-executor-go.service

# 4) verificação imediata
systemctl --no-pager status cloudif-artifact-executor-go.service | head -20
ss -ltnp | grep ':18216'
curl -s localhost:18216/health
curl -s localhost:18216/readyz
curl -s localhost:18216/metrics | head -20

# 5) registro legado visível no Go (sem novo build)
curl -s -H "Authorization: Bearer $TOKEN" \
  localhost:18216/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef | python3 -m json.tool
# esperado: status/artifact idênticos ao snapshot importado (ou 404 se não existir)

# 6) primeiro build novo (build_id novo), replay e GET
#    (mesmo comando do soak, agora em :18216)
```

Critério de sucesso imediato: unidade `active`, `:18216` servida pelo binário
Go, `/health` e `/readyz` 200, import `mismatches=0`, build novo retorna
`artifact_image_id`/SBOM/scan e `GET`/replay consistentes.

## 5. Rollback (alvo < 3 minutos)

O rollback é sempre possível porque o Python e o SQLite continuam intactos.

```bash
# 1) parar/desabilitar o Go
sudo systemctl stop cloudif-artifact-executor-go.service
sudo systemctl disable cloudif-artifact-executor-go.service

# 2) religar o Python
sudo systemctl enable --now cloudif-artifact-executor.service

# 3) verificar
systemctl --no-pager status cloudif-artifact-executor.service | head -20
ss -ltnp | grep ':18216'
curl -s localhost:18216/health
curl -s -H "Authorization: Bearer $TOKEN" \
  localhost:18216/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef | python3 -m json.tool
```

O estado Go (`/var/lib/cloudif/artifact-executor/results/`) **não** é lido pelo
Python e pode ficar no disco como evidência. Se builds feitos pelo Go
precisarem continuar visíveis **no Python** após o rollback:

```bash
sudo /opt/cloudiff/artifact-executor/state-migrate \
  -state /var/lib/cloudif/artifact-executor -export-sql |
  sudo tee /root/cloudiff-cutover/go-evidence.sql >/dev/null
sudo head -20 /root/cloudiff-cutover/go-evidence.sql          # revisar
sudo sqlite3 /var/lib/cloudif/artifact-executor/artifacts.sqlite3 ".backup /root/cloudiff-cutover/pre-rollback-$(date +%Y%m%d-%H%M%S).sqlite3"
# aplicar SOMENTE com o Python parado; o script faz DELETE+INSERT na tabela artifacts
sudo systemctl stop cloudif-artifact-executor.service
sudo sqlite3 /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
  < /root/cloudiff-cutover/go-evidence.sql
sudo systemctl start cloudif-artifact-executor.service
```

> `-export-sql` recusa exportar com store vazio (proteção contra limpar o banco
> do Python). O SQL gerado contém **todos** os registros do estado Go, inclusive
> os importados do próprio SQLite; aplicar é idempotente em relação a eles.

## 6. BLOCKED-HOST — o que este workspace não pode executar

| ID | Dependência | Comando no host | Esperado / critério |
|---|---|---|---|
| **H1** | Digests reais de Syft/Trivy de produção | `sudo awk -F= '/^(SYFT_IMAGE|TRIVY_IMAGE)=/{print $1, $2}' /etc/cloudif/artifact-executor-go.env /srv/cloudif/scanners/images.env` | ambos com `@sha256:`; imagens presentes (`docker image inspect`) |
| **H2** | Export real do SQLite legado | `sudo sqlite3 -json /var/lib/cloudif/artifact-executor/artifacts.sqlite3 'select * from artifacts' \| sudo tee /root/cloudiff-cutover/artifacts.json >/dev/null` e `sudo /opt/cloudiff/artifact-executor/state-migrate -rows /root/cloudiff-cutover/artifacts.json -state /var/lib/cloudif/artifact-executor -dry-run` | `rows=… records=…`, `mismatches` só depois do import |
| **H3** | `/project/archive` real do Forja | `sudo cutover-gate.sh` (G9) ou `curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $FORJA_AGENT_TOKEN" "http://127.0.0.1:18095/project/archive?project_slug=validacao-botao-cloudif-iff1860746&ref=main"` | `200` e digest conferido pelo executor |
| **H4** | Paridade da chave Ed25519 real | `sudo openssl pkey -in /etc/cloudif/artifact-signing.key -pubout \| diff - /etc/cloudif/artifact-signing.pub` | sem saída (chave e pública casam) |
| **H5** | Decisão base congelada × DB Trivy (achado F1) | `docker run --rm -v /srv/cloudif/scanners/trivy-cache:/root/.cache/trivy $TRIVY_IMAGE image --skip-db-update --format json --severity HIGH,CRITICAL cgr.dev/chainguard/nginx@sha256:e4ff95…d72b7 \| python3 -c 'import json,sys,collections; d=json.load(sys.stdin); c=collections.Counter(v["Severity"] for r in d.get("Results") or [] for v in r.get("Vulnerabilities") or []); print(dict(c))'` | hoje: `{'CRITICAL': 36, 'HIGH': 34}`. Decidir: (a) re-pinar o digest da base no contrato e no catálogo, ou (b) pinar o DB/scanDate do catálogo na janela. Sem decisão = NO-GO | Decisão humana pendente: este módulo NÃO altera o digest da base nem o catálogo; registre a escolha aprovada antes da janela.
| **H6** | Instalação da unit, hardening e soak em `:19216` | §3.4–3.5 | 24 h verdes; `systemd-analyze verify` sem erro |
| **H7** | Ensaio de rollback na janela | §5 (stop Go → start Python) | volta em < 3 min, `/health` ok, `:18216` do Python |
| **H8** | Réplicas múltiplas | — | **Não suportado** nesta fase: lock é por processo (D-8). Manter 1 réplica |

## 7. Matriz Go/No-Go

| Item | Dono | Evidência | Status |
|---|---|---|---|
| G1–G10 do gate | operador | saída do `cutover-gate.sh` | ⬜ |
| H1 digests de scanner | operador | `awk` + `docker image inspect` | ⬜ |
| H2 export/import real | operador | `state-migrate` `imported/verified` | ⬜ |
| H3 Forja real | operador | `curl` 200 | ⬜ |
| H4 chave real | operador | `diff` vazio | ⬜ |
| H5 decisão F1 | operador + contrato | registro da decisão | ⬜ |
| H6 soak 24 h | operador | journal + métricas | ⬜ |
| H7 rollback ensaiado | operador | cronômetro + `/health` | ⬜ |
| Aprovação do pai/operador | operador | registro na janela | ⬜ |

**Regra:** qualquer item ⬜ = **NO-GO**. Cutover apenas com a matriz completa e
o Python parado por no máximo a janela acordada.

## 8. Pós-cutover

- `journalctl -u cloudif-artifact-executor-go.service -f` por 30 min.
- `curl -s localhost:18216/metrics` a cada 5 min: `builds_total{result=…}`,
  `builds_inflight`, `requests_total`.
- Confirmar que o state cresce só em `/var/lib/cloudif/artifact-executor/results/`
  e que `artifacts.sqlite3` permanece intacto e com o backup de §3.1.
- Só remover o código Python após o período de rollback acordado e aprovação
  explícita; até lá, `cloudif-artifact-executor.service` fica desabilitado, não
  removido.
