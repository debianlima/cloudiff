# STATUS — artifact-executor (Go)

Última atualização: **2026-12-14** (implementação e validação local: Windows 11 +
WSL2 Ubuntu 24.04 como host Linux de laboratório). Nada foi executado no host
`forja`; nenhuma unidade, container de produção, chave ou segredo real foi lido
ou alterado. Nenhum outro módulo foi editado.

## 1. Entregue nesta rodada

| Item | Situação |
|---|---|
| `internal/artifact/store.go` — `FileStore.Records` e `FileStore.ImportRecord` (importação verbatim, 0600, validação de id/status/result) | pronto, testado |
| `internal/legacy` — leitura de `sqlite3 -json`, validação estrita, export SQL (rollback) e JSON (`sqlite3 -json` shape) | pronto, 7 testes |
| `cmd/state-migrate` — import com `-dry-run`/`-force`, verificação pós-import, `-export-sql`, `-export-json` | pronto, 7 testes |
| `internal/artifact/docker_integration_test.go` — integração real com Docker/Syft/Trivy (opt-in por env) | 2 testes reais PASS |
| `scripts/smoke-linux.sh` — smoke Linux do binário real (HTTP + Docker + arquivo + SIGTERM) | PASS em WSL |
| `scripts/smoke-forja.py` — stub local de `/project/archive` (apenas laboratório) | usado no smoke |
| `scripts/legacy-sqlite-fixture.py` — fixture SQLite legado reproduzível (create/dump/apply) | usado na evidência |
| `scripts/legacy-http-smoke.sh` — prova de que o servidor Go serve registros importados | PASS em WSL |
| `VALIDATION.md` — gates e evidências reais | pronto |
| `CUTOVER.md` — gate, soak, cutover, rollback e BLOCKED-HOST | pronto |
| `CONTRACT.md` §11/§13, `MIGRATION.md`, `README.md` | atualizados |

## 2. Verificação (real, resumida)

| Gate | Resultado |
|---|---|
| `gofmt -l .` | vazio |
| `go vet ./...` | limpo |
| `go test -count=1 ./...` | PASS — 60 testes (`artifact` 42, `state-migrate` 7, `legacy` 7, `config` 4) |
| `go test -race -count=1 ./...` | PASS |
| binário `linux/amd64` estático | 7.741.602 bytes, sha256 registrado em `VALIDATION.md` §1 |
| integração Docker real (2 testes) | PASS — build, prova de runtime, Syft, Trivy, proveniência Ed25519, reuso de toolchain |
| smoke Linux HTTP (binário real) | PASS — health, auth, `invalid_json` 400, `not_found` 404, `static-v1`, `classic-static-v2` via archive, `/metrics`, SIGTERM |
| import/export legado ida-e-volta | PASS — SQLite → JSON → evidência Go → SQL → SQLite idêntico (3 linhas) |

## 3. Achados de integração (importantes)

- **F1 — digest da base congelada está bloqueado pelo DB Trivy atual.** O
  pipeline clássico real construiu e provou a imagem, mas o scan do digest
  `cgr.dev/chainguard/nginx@sha256:e4ff95…d72b7` (ago/2026) com o DB de
  dez/2026 reporta **36 CRITICAL / 34 HIGH** (`nginx-mainline`, `libssl3`,
  `ca-certificates-bundle`). O resultado é `blocked`, `production_ready:false` —
  exatamente o que o Python faria com as mesmas imagens. Não é defeito do porto;
  é uma decisão de cutover (re-pinar a base ou pinar o DB do scanner).
- **F2 — semântica de replay confirmada.** `succeeded` replica com
  `idempotent:true`; `blocked`/`failed` são reprocessáveis e **não** replicam
  (contrato §9). O teste de integração cobre os dois caminhos.
- **F3 — `runtime_proof.user` é `65532:65532` porque a prova executa
  `docker run --user 65532:65532`; a config da imagem herda `User=65532` da base.
  É o mesmo valor observável do Python; não há divergência de contrato.
- **F4 — toolchain/application reais** funcionam contra uma base de laboratório
  `FROM scratch` (scan limpo): toolchain construída, Syft+Trivy reais,
  proveniência Ed25519 assinada e verificada, aplicação com `USER 65532:65532`,
  e a segunda execução **reusa** a toolchain (`built:false`, `reused:true`).
- **F5 — import legado é fiel.** `running` é preservado como `running` (o Python
  também não reconcilia), `result_json` NULL vira `artifact:null`, e o log é
  preservado. `GET /v1/artifacts/{id}` serve os três estados importados.

## 4. Bloqueios restantes (host) — ver `CUTOVER.md` §6

| ID | Bloqueio | Depende de |
|---|---|---|
| H1 | Digests reais de Syft/Trivy de produção (`/srv/cloudif/scanners/images.env`) | host `forja` |
| H2 | Export real do `artifacts.sqlite3` com `sqlite3 -json` | host `forja` |
| H3 | `/project/archive` real do Forja Agent (token interno) | host `forja` |
| H4 | Chave Ed25519 real e paridade `.key`/`.pub` | host `forja` (somente leitura) |
| H5 | Decisão sobre F1 (re-pinar base × pinar DB/catálogo) | operador + contrato |
| H6 | Instalação da unit, hardening e soak 24 h em `:19216` | host `forja` (janela) |
| H7 | Ensaio de rollback na janela (inclui `-export-sql` revisado) | host `forja` (janela) |
| H8 | Réplicas múltiplas | não suportado nesta fase (lock por processo, D-8) |

## 5. Decisão

Código **pronto para shadow/soak**. Cutover de produção permanece **NO-GO**
até H1–H7 serem fechados com a evidência descrita em `CUTOVER.md`. O Python
continua instalado e é o rollback; nenhum arquivo dele foi removido.


## 6. Rodada 2 (hardening local, sem producao)

- Gate `scripts/cutover-gate.sh` endurecido: exige `EXPECTED_SHA256`, valida
  dono/modo do env file, digest `@sha256:<64 hex>`, presenca local das imagens
  de scanner (inclusive override de `CLOUDIF_SCANNER_ENV`), arquivos de chave
  legiveis, base pinada no catalogo, port ocupada so pelo Python legado e usa
  `curl -K -` (token fora de argv).
- Unit: `deploy/soak.conf` inclui `ReadWritePaths` dos roots de soak e bind
  `127.0.0.1:19216` (sem isso `ProtectSystem=strict` bloqueava a escrita).
- Config estrita: inteiros invalidos e imagens nao pinadas falham no startup;
  `FileStore` valida build_id/slug/status; `legacy` rejeita `result_json`
  vazio e slug invalido; scanners do multiservice ganharam o mesmo sandbox do
  pipeline classico.
- Novos testes: 66 funcoes `Test*` (eram 60). Evidencias: `evidence/cutover-gate-lab.log`,
  `evidence/soak-check.log`, `evidence/legacy-migration-and-http.log`,
  `evidence/legacy-http-smoke.log`.
- **Decisao:** local **READY** para soak; cutover de producao **BLOCKED** em
  H1–H7 (host) e na decisao humana H5 (base digest x DB). O digest da base
  nao foi alterado.
