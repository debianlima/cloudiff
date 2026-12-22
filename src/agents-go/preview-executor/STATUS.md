# STATUS — preview-executor (Go)

Sessões: 2026-12-13 (implementação + validação) e 2026-12-14 (fechamento dos
bloqueios possíveis, shadow/gate, systemd, rollback e retomada do trabalho
interrompido). Fase: migração paralela, **sem produção**. Nada foi instalado,
iniciado ou alterado no host Forja; nenhum segredo foi lido.

## 1. Entregue

- [x] `go.mod` (Go 1.26.3, zero dependências externas)
- [x] `cmd/preview-executor` — `serve`, `import-legacy`, `shadow`, `shadow-gate`, `version`
- [x] `internal/preview` — contrato de fio congelado, validação na ordem legada,
      idempotência por `preview_id`, semáforo, Docker Engine API sem dependências
      (API negociada em `GET /version`, piso 1.43), Store memória/JSON atômico,
      import legado atômico com `-expect` e recusa de duplicados
- [x] `internal/shadow` — harness diferencial Python×Go, ledger JSONL encadeado
      por SHA-256, gate de 24 h (span, gap, idade, versão, API Docker, falhas)
- [x] `deploy/cloudif-preview-executor-go.service` e
      `deploy/cloudif-preview-executor-shadow.service` — unidades endurecidas,
      `Wants=`/`After=` + `Restart=on-failure`, sem abrir socket no boot;
      `ReadOnlyPaths` tolera `/run/docker.sock` ausente no arranque
- [x] `deploy/preflight.sh`, `deploy/cutover.sh`, `deploy/rollback.sh`,
      `deploy/run-shadow-soak.sh` e scripts de laboratório em `deploy/lab/`
- [x] Correções da retomada: `shadow-gate` com `-max-age` de 10 m em preflight e
      cutover; instalação de release sem autossubstituição quando `current` já
      aponta para a mesma versão; `cutover.sh` persiste o boot (habilita Go e
      desabilita a unidade Python); rollback reabilita a unidade Python; token
      Bearer fora do argv do curl via config 0600; `shadow` reutiliza o
      `run_id` do ledger ao retomar; checagem rootless e hex do soak alinhadas
      ao serviço
- [x] `STATUS.md`, `CONTRACT.md`, `MIGRATION.md`, `CUTOVER.md`, `VALIDATION.md`,
      `BLOCKED-HOST.md`, `README.md`
- [x] Evidência local da retomada em `deploy/evidence/2026-12-14-retomada.md`

## 2. Verificação executada (Windows 11 + Go 1.26.3)

```text
gofmt -l .                       -> sem saída
go vet ./...                     -> exit 0
go test ./... -count=1           -> ok (cmd, internal/preview, internal/shadow)
go test -race ./... -count=1     -> ok (cmd, internal/preview, internal/shadow)
bash -n deploy/cutover.sh deploy/preflight.sh deploy/rollback.sh deploy/run-shadow-soak.sh
                                 -> exit 0
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w ...' -> 7.377.058 B
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '-s -w ...' -> 6.815.906 B
```

Evidência de laboratório anterior (mantida em `CUTOVER.md` §6): Docker real
29.10.1/API 1.52 com create/replay/get/remove e envelope de segurança;
systemd `exposure 1.5`, `MemoryCurrent` 4,2 MB, `kill -9` recuperado, Docker
atrasado absorvido sem restart; import atômico; rollback com SQLite intacto;
shadow de 3 ciclos com gate e detecção de adulteração.

## 3. Bloqueios de cutover (host-only / decisão)

| # | Bloqueio | Evidência / comando | Quem fecha |
|---:|---|---|---|
| 1 | Shadow real de 24 h contra o Python do Forja, com Docker real, sem falha, gap ≤ 5 min e API ≥ 1.43 | `BLOCKED-HOST.md` §1 / `shadow-gate` | host Forja |
| 2 | Export real do SQLite do Forja com contagem e hash conferidos (`-dry-run -json -expect N`) | `BLOCKED-HOST.md` §2 | host Forja |
| 3 | Usuário/diretórios/unidade reais no Forja e decisão `SupplementaryGroups=docker` vs socket-proxy | `BLOCKED-HOST.md` §3 | operador |
| 4 | Ensaio de rollback com a unidade Python real e SQLite real | `BLOCKED-HOST.md` §4 | host Forja |
| 5 | Aprovação explícita do pai e do operador (`CLOUDIFF_CUTOVER_CONFIRM=YES`) | `CUTOVER.md` §2 item 9 | operador |

D3 (corpo vazio → `invalid_preview_id`) e D4 (replay ecoa commit gravado) estão
fechados no código e no contrato; D4 tem teste dedicado. Se o Python real
divergir na amostra `negative.empty_create_body`, o gate falha de propósito e
a decisão precisa ser revista com o operador — não mascarar no harness.

## 4. Veredito

**BLOCKED para cutover de produção.** O módulo está pronto para shadow
(`go test`, `-race`, `vet`, `gofmt`, builds e scripts validados); o cutover
continua bloqueado pelos itens host-only acima e pela aprovação. Não houve
push, SSH, segredo ou alteração de outro módulo.
