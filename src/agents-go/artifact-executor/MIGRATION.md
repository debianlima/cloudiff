# MIGRATION — `cloudif-artifact-executor` (Python) → `artifact-executor` (Go)

Migração paralela, sem tocar em produção. O Python permanece instalado como
rollback até a aprovação do pai e o cutover assistido.

## 0. Pré-requisitos

- Go **1.26.3** (build), Docker Engine na forja, Syft/Trivy fixados por digest.
- `sqlite3` CLI 3.33+ na forja (apenas para o export `-json` do estado legado).
- Tokens e chave Ed25519 já existentes em `/etc/cloudif` (nada novo é criado por
  este documento).
- Contrato lido e aceito: `CONTRACT.md` (diferenças D-1..D-20).
- Evidência de laboratório lida: `VALIDATION.md`; gate e rollback detalhados em
  `CUTOVER.md`.
- Janela de cutover combinada; `cloudif-artifact-executor.service` parado só
  dentro da janela.

## 1. Build e verificação (fora de produção)

```bash
cd agents/artifact-executor
gofmt -l .            # vazio
go vet ./...          # limpo
go test ./...         # inclui os goldens do Python original

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=$(git rev-parse --short HEAD)" \
  -o bin/artifact-executor ./cmd/artifact-executor
file bin/artifact-executor       # ELF 64-bit, statically linked
sha256sum bin/artifact-executor
```

O teste `TestValidateRequestMatchesPythonGolden` compara campo a campo o JSON
normalizado com o produzido pelo Python 3.11; qualquer divergência de contrato
falha o build.

## 2. Instalação lado a lado (sem substituir o Python)

```bash
sudo install -d -m 0755 /opt/cloudiff/artifact-executor
sudo install -m 0755 bin/artifact-executor /opt/cloudiff/artifact-executor/artifact-executor
sudo install -m 0755 bin/state-migrate /opt/cloudiff/artifact-executor/state-migrate
sudo install -d -m 0700 /var/lib/cloudif/artifact-executor
```

Arquivos do Python **não são removidos**:
`/srv/cloudif/app-pointers/artifact-executor-current/` permanece intacto.

## 3. Env file (segredos fora do repositório)

```bash
sudo install -m 0600 /dev/null /etc/cloudif/artifact-executor-go.env
```

Conteúdo mínimo (valores reais vêm do cofre/operador, nunca do Git):

```ini
CLOUDIF_ARTIFACT_EXECUTOR_TOKEN=<required-secret>
CLOUDIFF_ARTIFACT_CLASSIC_TOKEN=<optional-secret>
SYFT_IMAGE=<pinned-digest>
TRIVY_IMAGE=<pinned-digest>
FORJA_AGENT_TOKEN=<required-secret>
CLOUDIF_ARTIFACT_SIGNING_KEY=/etc/cloudif/artifact-signing.key
CLOUDIF_ARTIFACT_SIGNING_PUBLIC_KEY=/etc/cloudif/artifact-signing.pub
CLOUDIF_TOOLCHAIN_CATALOG=/etc/cloudif/toolchain-catalog-v2.json
```

Defaults já iguais ao original: bind `10.62.91.2`, porta `18216`, roots
`/srv/cloudif/artifacts`, cache Trivy `/srv/cloudif/scanners/trivy-cache`,
`SITES` com os três slugs legados.

## 4. Unit systemd (hardening)

`deploy/cloudif-artifact-executor-go.service`:

```ini
[Unit]
Description=CloudIFF artifact build, SBOM and scan executor (Go)
Documentation=file:///opt/cloudiff/artifact-executor/CONTRACT.md
After=docker.service network-online.target cloudif-forja-agent.service
Requires=docker.service cloudif-forja-agent.service
PartOf=docker.service
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
User=root
Group=root
EnvironmentFile=/etc/cloudif/artifact-executor-go.env
Environment=CLOUDIF_FORJA_LOCAL_URL=http://127.0.0.1:18095
ExecStart=/opt/cloudiff/artifact-executor/artifact-executor
Restart=on-failure
RestartSec=5s
TimeoutStopSec=40
KillSignal=SIGTERM
NoNewPrivileges=true
PrivateTmp=true
ProtectHome=true
ProtectSystem=strict
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
RestrictRealtime=true
LockPersonality=true
MemoryDenyWriteExecute=true
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
ReadWritePaths=/srv/cloudif/artifacts /var/lib/cloudif/artifact-executor /var/run/docker.sock
ReadOnlyPaths=/etc/cloudif/artifact-executor-go.env /etc/komodo/stacks /srv/cloudif/scanners /opt/cloudiff/artifact-executor
MemoryMax=1G
TasksMax=256
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

Diferenças deliberadas em relação à unit Python (`forja-rea.md`, T-074):

- `Restart=on-failure` + `RestartSec` + `StartLimit*`: falha de dependência não
  deixa mais o executor parado até intervenção manual;
- `PartOf=docker.service`: reinício do Docker reinicia o executor;
- `TimeoutStopSec=40` compatível com o shutdown gracioso (30 s por default);
- hardening adicional (`ProtectKernel*`, `Restrict*`, `MemoryDenyWriteExecute`,
  `SystemCallArchitectures`, `MemoryMax`, `TasksMax`).

O socket do Docker continua necessário para build/scan/prova; o executor não
publica portas de containers de artefato.

## 5. Soak em porta alternativa (recomendado antes do cutover)

O soak usa roots separados para não contaminar o estado/artefatos reais:

```bash
sudo install -m 0644 deploy/cloudif-artifact-executor-go.service \
  /etc/systemd/system/cloudif-artifact-executor-go.service
sudo install -d -m 0755 /etc/systemd/system/cloudif-artifact-executor-go.service.d
sudo install -m 0644 deploy/soak.conf /etc/systemd/system/cloudif-artifact-executor-go.service.d/soak.conf
# o drop-in inclui ReadWritePaths dos roots de soak (ProtectSystem=strict)
sudo mkdir -p /srv/cloudif/artifacts-soak /var/lib/cloudif/artifact-executor-soak
sudo systemctl daemon-reload
sudo systemctl enable --now cloudif-artifact-executor-go.service
```

Checklist de equivalência (rodar contra `127.0.0.1:19216`):

```bash
curl -s localhost:19216/health
curl -s localhost:19216/healthz
curl -s localhost:19216/readyz
curl -s -o /dev/null -w '%{http_code}\n' localhost:19216/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef   # 401
curl -s -X POST -H "Authorization: Bearer $TOKEN" -d '{' localhost:19216/v1/artifacts                            # invalid_json
curl -s -H "Authorization: Bearer $TOKEN" localhost:19216/v1/artifacts/01234567-89ab-cdef-0123-456789abcdef     # artifact_not_found (ou registro)
curl -s localhost:19216/metrics | head
```

Build de fumaça (slug permitido, `build_id` novo, sem tocar em produção):

```bash
BUILD_ID=$(python3 -c 'import uuid;print(uuid.uuid4())')
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"project_slug\":\"validacao-botao-cloudif-iff1860746\",\"build_id\":\"$BUILD_ID\"}" \
  localhost:19216/v1/artifacts | python3 -m json.tool
curl -s -H "Authorization: Bearer $TOKEN" localhost:19216/v1/artifacts/$BUILD_ID | python3 -m json.tool
```

Conferir no JSON: `ok`, `artifact_image_id` (`sha256:…`), `sbom_sha256`,
`scanner_blocked`, `runtime_proof` (`user 65532:65532`, `read_only`, `cap_drop
["ALL"]`, `published_ports []`, `listen_port 8080`). Repetir o `POST` com o
mesmo `build_id` deve devolver `idempotent:true` sem novo `docker build`.

### 5.1 Import do estado legado (uma vez, antes do primeiro start real)

`state-migrate` lê o JSON de `sqlite3 -json`, valida cada linha e grava
`state/results/<build_id>.json` (0600). Não abre SQLite, Docker ou rede e não
altera o banco do Python. `running` é preservado como `running`; `blocked` e
`failed` mantêm `artifact:null` quando o `result_json` era NULL.

```bash
sudo install -d -m 0700 /root/cloudiff-cutover
sudo sqlite3 /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
  ".backup '/root/cloudiff-cutover/artifacts-$(date +%Y%m%d-%H%M%S).sqlite3'"
sudo sqlite3 -json /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
  'select * from artifacts' | sudo tee /root/cloudiff-cutover/artifacts.json >/dev/null
sudo /opt/cloudiff/artifact-executor/state-migrate \
  -rows /root/cloudiff-cutover/artifacts.json \
  -state /var/lib/cloudif/artifact-executor -dry-run
sudo /opt/cloudiff/artifact-executor/state-migrate \
  -rows /root/cloudiff-cutover/artifacts.json \
  -state /var/lib/cloudif/artifact-executor
# esperado: imported=N kept=0 verified=N mismatches=0
```

Se um `build_id` já existir no estado Go com evidência diferente (por exemplo,
um build de soak que reutilizou o mesmo id), o import mantém o existente e a
verificação falha com `verify mismatch`. Não use `-force` sem backup: ele
substitui a evidência. O caminho recomendado é importar **antes** de qualquer
build Go no estado real (o soak usa `/var/lib/cloudif/artifact-executor-soak`).

Para reverter o sentido (Go → SQLite) durante um rollback, ver `CUTOVER.md` §5.

## 6. Cutover (porta 18216)

```bash
sudo systemctl stop cloudif-artifact-executor.service
sudo systemctl disable cloudif-artifact-executor.service      # mantém o arquivo para rollback

# importar o snapshot legado (ver §5.1) — antes de subir o Go no estado real
sudo /opt/cloudiff/artifact-executor/state-migrate \
  -rows /root/cloudiff-cutover/artifacts.json \
  -state /var/lib/cloudif/artifact-executor

# remover o drop-in de soak e subir na porta do contrato
sudo rm -f /etc/systemd/system/cloudif-artifact-executor-go.service.d/soak.conf
sudo rmdir /etc/systemd/system/cloudif-artifact-executor-go.service.d 2>/dev/null || true
sudo systemctl daemon-reload
sudo systemctl enable --now cloudif-artifact-executor-go.service

systemctl status cloudif-artifact-executor-go.service --no-pager
ss -ltnp | grep 18216
curl -s localhost:18216/health
```

Observações operacionais:

- O Python usa SQLite e o Go não lê esse banco (D-1). Com `state-migrate` (§5.1),
  os builds feitos antes do cutover **passam a aparecer** em
  `GET /v1/artifacts/{id}` no Go; sem o import, apenas builds feitos pelo Go
  aparecem. Durante a janela, o Python continua sendo a autoridade de estado
  (`legacySharedStateAuthority`). Não apagar
  `/var/lib/cloudif/artifact-executor/artifacts.sqlite3`.
- `SITES` é single-tenant por construção; para um segundo projeto use
  `CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON` (aditivo, sem alterar o default).
- A unidade `cloudiff-v2-artifact-executor-shadow` (:18226) não é afetada.

## 7. Rollback

```bash
sudo systemctl stop cloudif-artifact-executor-go.service
sudo systemctl disable cloudif-artifact-executor-go.service
sudo systemctl enable --now cloudif-artifact-executor.service
ss -ltnp | grep 18216
curl -s localhost:18216/health
```

Rollback é imediato porque nada do Python foi removido nem migrado: o Go grava
apenas evidências próprias em `/var/lib/cloudif/artifact-executor/results/`
(podem ser inspecionadas e descartadas).

Se builds feitos pelo Go precisarem continuar visíveis **no Python** após o
rollback, exporte a evidência e aplique no SQLite com o Python parado:

```bash
sudo /opt/cloudiff/artifact-executor/state-migrate \
  -state /var/lib/cloudif/artifact-executor -export-sql |
  sudo tee /root/cloudiff-cutover/go-evidence.sql >/dev/null
sudo systemctl stop cloudif-artifact-executor.service
sudo sqlite3 /var/lib/cloudif/artifact-executor/artifacts.sqlite3 \
  < /root/cloudiff-cutover/go-evidence.sql
sudo systemctl start cloudif-artifact-executor.service
```

O SQL faz `DELETE`+`INSERT` na tabela `artifacts` e contém todos os registros do
estado Go; revise antes de aplicar. Runbook completo em `CUTOVER.md` §5.

## 8. Pós-cutover

- `journalctl -u cloudif-artifact-executor-go.service -f` (logs estruturados).
- `curl -s localhost:18216/metrics` para `builds_total{result=…}`,
  `build_seconds_*`, `builds_inflight`.
- Revisar `CONTRACT.md` §11 com o pai; qualquer mudança de contrato exige novo
  golden gerado do Python e bump documentado.
- Só remover o código Python após o período de rollback acordado e aprovação
  explícita.

## 9. Checklist de aceite

- [ ] `gofmt -l .`, `go vet ./...`, `go test ./...` limpos;
- [ ] binário estático linux/amd64 com sha256 registrado;
- [ ] goldens do Python verdes (normalização, política, digests);
- [ ] `/health` idêntico ao original (mesmas chaves/valores);
- [ ] 401/400/404/422/409/500 com os mesmos corpos;
- [ ] build de fumaça com `ok`, SBOM, scan e `runtime_proof` conferidos;
- [ ] replay idempotente em `succeeded`; `blocked`/`failed` reprocessáveis;
- [ ] `state-migrate -dry-run`/import com `mismatches=0` no snapshot real;
- [ ] `cutover-gate.sh` com `FAIL=0`;
- [ ] integração Docker real (2 testes) verde no host Linux;
- [ ] smoke Linux do binário real (HTTP, archive, métricas, SIGTERM) verde;
- [ ] unit com `Restart`/`PartOf` e hardening aplicada;
- [ ] soak 24 h em `:19216` com roots separados;
- [ ] rollback ensaiado dentro da janela (e `-export-sql` revisado);
- [ ] `artifacts.sqlite3` e código Python preservados.
