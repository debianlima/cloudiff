# MIGRATION — production-sealed-target (Python → Go)

Fase 1 da ordem de adoção de `forja-code.md` §10.5: o agente de 19 linhas, sem
Docker, superfície mínima. Nada aqui foi executado contra produção: sem SSH, sem
segredos, sem escrita em `/srv`, `/opt` ou `/var/lib/cloudif`.

## 1. Baseline (Python, em produção hoje)

Fonte lida em `E:/pgh-work/repos/cloudiff-work/components/runtime/`:

| Item | Valor | Evidência |
|---|---|---|
| Linhas | 19 | `wc -l` |
| Bind | `10.62.91.2:18218` | constante `HOST`/`PORT` |
| Estado | `state.json`, leitura por requisição | constante `STATE` |
| Rotas | `GET /health`, `GET /v1/status`; resto 503; POST 405 | código |
| Auth | nenhuma | código + unidade |
| Docker/SQLite | não | código + unidade sem `Requires=docker.service` |
| RSS medido | 19,9 MB | `forja-code.md` §8.1 |
| Unidade | `cloudif-production-sealed-target.service`, `User=root`, `ProtectSystem=strict`, `IPAddressDeny=any` + allowlist | `components/runtime/etc/systemd/system/` |

A unidade é a única da família que **não** depende de `docker.service`; por isso
foi a única que subiu no boot quebrado de 2026-12-13 (`forja-code.md` §9.1). O Go
mantém essa propriedade: zero dependências de runtime.

## 2. O que foi entregue

```
agents/production-sealed-target/
├── go.mod                      # stdlib only, sem dependências
├── cmd/cloudif-production-sealed-target/main.go
├── internal/sealed/
│   ├── config.go               # env + flags + validação
│   ├── state.go                # leitura read-only, fallback legado
│   ├── server.go               # contrato HTTP congelado + shutdown gracioso
│   ├── metrics.go              # Prometheus sem dependência
│   ├── server_test.go          # contrato, auth, concorrência, shutdown
│   ├── state_test.go
│   └── contract_test.go        # oráculo Python congelado (sha256)
├── testdata/legacy/cloudif-production-sealed-target.py   # oráculo verbatim
├── testdata/state.example.json
├── tools/equiv_check.py        # comparação lado a lado Python × Go (local)
├── tools/cutover_rehearsal.py  # ensaio Python → Go → Python na mesma porta
├── README.md
├── CONTRACT.md
├── MIGRATION.md
├── CUTOVER.md                  # runbook do cutover e do rollback
└── build.sh
```

Build verificado nesta máquina (Go 1.26.3, Windows 11, 2026-12-13):

```
$ ./build.sh
dist/cloudif-production-sealed-target-linux-amd64: ELF 64-bit LSB executable,
  x86-64, statically linked, stripped
6.172.798 bytes  (5,89 MiB)
```

Referência: os binários Go shadow em produção (0.17–0.27-shadow) têm 1,35–2,08 MB
de arquivo e 9,4–17,1 MB de RSS (`forja-code.md` §2.3 e §8.1) — builds de outra
geração, não comparáveis byte a byte. O alvo do ADR é RSS ≤ 12 MB no modo
`sealed`; o binário aqui tem 5,89 MiB em disco.

Smoke local no host de desenvolvimento (Windows, `127.0.0.1:18221`,
`testdata/state.example.json`):

```
GET /health   200  157 bytes
GET /v1/status 200  {"ok":true,"state":{...,"created_at":1765660000},"secrets_exposed":false}
GET /readyz   200  {"ok":true,...,"state_source":"file","secrets_exposed":false}
GET /healthz  200  {"ok":true,...,"live":true,"version":"0.1.0",...}
GET /v1/status/ 503 production_target_sealed
POST /v1/status 405 effects_not_supported
RSS idle: 9,2 MB working set / 3,1 MB private, 1 thread (Windows)
```

Threads não são comparáveis entre plataformas: o runtime Go em Linux abre 7–9
threads ocioso e até ~24 sob 16 conexões concorrentes. O RSS Linux está na §4 e
na §8.5.

Ressalva: medição em Windows; não é comparável ao RSS Linux de 19,9 MB do
Python. O número Linux deve ser confirmado na fase 2 (host de shadow).

### Equivalência lado a lado (executada)

`tools/equiv_check.py` roda uma **cópia local** do Python (só `HOST`, `PORT` e
`STATE` patchados para `127.0.0.1:18223` e `testdata/state.example.json`) ao lado
do binário Go (`127.0.0.1:18222`, mesmo `state.json`) e compara status, corpo
byte a byte, `Content-Type`, `Cache-Control`, `X-Content-Type-Options` e
`Content-Length`:

```
$ python tools/equiv_check.py
24/24 frozen cases byte-identical
4/4 501 bodies agree on the status code
6/6 additive routes answered as documented
0 failure(s)
```

24 casos congelados + 6 aditivos, medidos em Windows (Python 3.11) e Linux
(Python 3.12, ELF real): idêntico nas duas plataformas. É a mesma comparação que
a fase 2 fará no host, executada aqui sem tocar em produção.

O ensaio de cutover/rollback (`tools/cutover_rehearsal.py`) põe as duas versões
na **mesma porta**, em sequência, e re-mede o contrato a cada passo: 7/7 probes
reproduzidos pelo Go no cutover, 7/7 de volta no rollback, 0 vazamento. Runbook e
evidências: `CUTOVER.md`.

## 3. Testes e verificação

```
$ go test ./...        # ok
$ go test -race ./...  # ok
$ go vet ./...         # ok
$ gofmt -l .           # vazio
```

Cobertura de contrato: ver `CONTRACT.md` §5. O teste `TestLegacyOracleIsFrozen`
fixa o sha256 do Python de produção; qualquer mudança de contrato quebra o teste
de propósito.

## 4. systemd (proposta, não aplicada)

Alvo: `/opt/cloudiff-v2/sealed-target/<versão>/cloudif-production-sealed-target`,
ponteiro `current`, estado lido de `/var/lib/cloudif/production-sealed-target/state.json`.

A unidade abaixo é **versionada** em `deploy/cloudif-production-sealed-target.service`
e passou `systemd-analyze verify` sem erro de sintaxe ou de diretiva; no WSL ele
ainda avisa sobre os bits de permissão do mount `drvfs` e sobre o `ExecStart`
inexistente antes da instalação — ambos esperados.

```ini
[Unit]
Description=CloudIFF sealed production target (Go)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=cloudif-sealed
Group=cloudif-sealed
ExecStart=/opt/cloudiff-v2/sealed-target/current/cloudif-production-sealed-target \
  -addr=10.62.91.2:18218 \
  -state-file=/var/lib/cloudif/production-sealed-target/state.json
Restart=on-failure
RestartSec=2s
TimeoutStopSec=35s
Environment=GOMAXPROCS=2

NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
RestrictAddressFamilies=AF_INET AF_INET6
RestrictNamespaces=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
ReadOnlyPaths=/var/lib/cloudif/production-sealed-target/state.json

IPAddressDeny=any
IPAddressAllow=localhost
IPAddressAllow=10.62.91.2/32
IPAddressAllow=10.62.91.3/32
IPAddressAllow=172.23.0.0/16

MemoryMax=32M
TasksMax=16
LimitNOFILE=256
```

Decisões e ressalvas:

- **A allowlist de IP é o controle de acesso real** (não há auth). Ela vive na
  unidade, não no app. Substituir a unidade sem `IPAddressDeny=any` expõe a porta
  na rede de gerência. O drop-in `production-sealed-target.service.d/network.conf`
  atual já é a fonte dessas linhas — preservar.
- `User=cloudif-sealed` é mais restritivo que o `root` atual. Exige que o
  `state.json` seja legível por esse usuário (hoje `root`). Se a leitura não for
  possível sem mudar o dono do arquivo (o que tocaria em produção), manter
  `User=root` e registrar a exceção; o restante do hardening continua válido.
- `MemoryDenyWriteExecute=yes` é seguro para Go (sem JIT).
- `Environment=GOMAXPROCS=2`: o serviço é I/O-bound (um probe por vez), e o
  runtime dimensiona threads/GC por `GOMAXPROCS`. Medido no kernel Linux
  (WSL, 28 CPUs visíveis, 400 requisições com 16 workers, 4 rajadas): 10,9 MB
  com `GOMAXPROCS=2` contra **11,9–13,6 MB** com o default (28). Sem o pin, o
  RSS sob rajada passa do teto de 12 MB do ADR; com o pin, fica ~1,1 MB abaixo.
  Se o host tiver poucos núcleos, o pin é inócuo; se tiver muitos, é o que
  mantém o teto. Ocioso é ~7,5 MB nos dois casos.
- `TimeoutStopSec=35s` > `-shutdown-timeout` padrão de 30 s: o systemd espera o
  drain terminar antes de enviar SIGKILL.
- Sem `Requires=docker.service` — igual ao original e à recomendação de
  `forja-code.md` §10.3 (item 9).

## 5. Plano de cutover

| Fase | Ação | Critério de saída |
|---|---|---|
| 0 | Contrato congelado (este módulo) | `go test`, `go vet`, oráculo fixo |
| 1 | Build reprodutível `build.sh` | binário estático, sha256 registrado |
| 2 | Shadow no host: porta `127.0.0.1:18221`, **mesmo** `state.json`, sem tocar na unidade atual | `curl` comparado lado a lado Python × Go: `/health`, `/v1/status`, `/nope`, POST idênticos |
| 3 | Janela aprovada: instalar versão, subir unidade nova em `10.62.91.2:18218` | `/health` 200, `/v1/status` 200, smoke do consumidor |
| 4 | Observar 24 h (`/metrics`, logs JSON, RSS) | p99 `/health` ≤ 20 ms, RSS ≤ 12 MB, zero 5xx |
| 5 | Marcar Python como rollback por 1 release | unidade antiga preservada |

Fase 2 não exige mudança de contrato: o serviço é stateless e o estado é o mesmo
arquivo. Comparação de equivalência: capturar os corpos com `curl -s` nas duas
portas e diffar byte a byte (o `created_at` do fallback muda; comparar com o
arquivo de estado presente, que é determinístico).

O passo a passo executável de cada fase (comandos, critérios de abortar, janela e
rollback) está em **`CUTOVER.md`**. As fases 0–2 têm evidência local; as fases 3–5
exigem host e janela e continuam pendentes.

## 6. Rollback

1. `systemctl disable --now cloudif-production-sealed-target.service` (unidade Go).
2. Restaurar a unidade Python (mesmo `ExecStart` do baseline) e `daemon-reload`.
3. `systemctl start cloudif-production-sealed-target.service` e conferir `/health`.

Não há migração de dados: o `state.json` é somente leitura e nunca é reescrito
pelo Go (`TestStoreNeverWrites`). Não há SQLite novo. O Python continua sendo o
rollback até a fase 5.

O procedimento foi **ensaiado** (`tools/cutover_rehearsal.py`, mesma porta,
Python → Go → Python): 7/7 probes voltam ao baseline e as rotas aditivas
desaparecem com o Python, como esperado. O ensaio cobre o processo e o contrato,
não o `systemctl`; a execução no host continua sendo o item aberto do ADR
(`CUTOVER.md` §5).

## 7. Critérios de aceite do ADR-0001

- [x] contrato e mensagens equivalentes — 17 casos literais em `TestLegacyWireContract`,
  12 no teste de regressão de `//`, 24/24 casos congelados byte-idênticos no
  `equiv_check` (Windows e Linux);
- [x] health/ready e métricas — `/health` legado + `/healthz`, `/readyz`, `/metrics`;
- [x] timeouts, retry e shutdown gracioso — timeouts de header/IO e drain de 30 s;
  retry de aplicação não se aplica (não há dependência externa), `Restart=on-failure` cobre o processo;
- [x] testes unitários e de contrato — `go test ./...`, `-race`;
- [x] comparação com o comportamento documentado — ver `CONTRACT.md` §4;
- [ ] cutover com rollback testado — **ensaio local feito** (`tools/cutover_rehearsal.py`,
  mesma porta, cutover 7/7 e rollback 7/7); falta a execução no host, que exige
  aprovação e janela. Ver `CUTOVER.md`.

## 8. Riscos e lacunas

1. **Esquema do `state.json` não está versionado** no repositório de referência;
   o default foi inferido do literal Python. O Go ecoa o arquivo, então campos
   novos passam sem mudança de código — mas `/readyz` só valida JSON, não esquema.
2. **`/healthz` não existia no Python.** A documentação (`forja-code.md` §10.2)
   listava `/healthz` e `/readyz` para o modo `sealed`, mas o código real só tem
   `/health`. O Go preserva `/health` e adiciona os dois; consumidores antigos não
   são afetados, mas um monitor que já chame `/healthz` contra o Python recebia
   503 e agora recebe 200 — mudança de observabilidade, documentada.
3. **Query string**: `/health?x=1` continua 503 (igual ao Python). Nas rotas
   **aditivas** (`/healthz`, `/readyz`, `/metrics`) a query é ignorada por
   decisão: um `params:` no scrape do Prometheus não pode virar 503. Ver
   `CONTRACT.md` §2 e diferença #13.
4. **Allowlist de IP**: se a unidade Go for instalada sem `IPAddressDeny=any`,
   a porta fica aberta na rede de gerência. É o risco operacional principal.
5. **RSS Linux** medido no kernel do WSL (ELF real): 7,5–7,8 MB ocioso; 10,3–10,9 MB
   sob rajada de 400 requisições com 16 workers **quando `GOMAXPROCS` ≤ 2**;
   11,9–13,6 MB em quatro rajadas com o default (28 CPUs visíveis). O teto de
   12 MB do ADR depende do pin da unidade (§4). O número do host ainda deve ser
   confirmado com `systemctl show -p MemoryCurrent` na fase 2 — WSL não tem o
   mesmo cgroup.
