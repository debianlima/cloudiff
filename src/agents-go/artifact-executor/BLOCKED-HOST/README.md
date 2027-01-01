# BLOCKED-HOST — artifact-executor (porta 18216)

Este diretorio lista o que **nao pode ser executado** no workspace local e o
comando exato que o operador deve rodar no host `forja`. Nada aqui foi
executado em producao. Ver tambem `../CUTOVER.md` §6 e `../STATUS.md`.

Regras: nao imprimir segredos; nao passar token em argv (use `curl -K -`);
Python e `artifacts.sqlite3` continuam intactos e sao o rollback.

| ID | Bloqueio | Comando exato no host | Criterio |
|---|---|---|---|
| H1 | Digests reais de Syft/Trivy | `sudo awk -F= "/^(SYFT_IMAGE|TRIVY_IMAGE)=/{print $1, $2}" /etc/cloudif/artifact-executor-go.env /srv/cloudif/scanners/images.env` e `sudo docker image inspect "$SYFT_IMAGE" >/dev/null && sudo docker image inspect "$TRIVY_IMAGE" >/dev/null` | ambos `@sha256:<64 hex>` e presentes localmente |
| H2 | Export/import real do SQLite | `sudo sqlite3 -json /var/lib/cloudif/artifact-executor/artifacts.sqlite3 "select * from artifacts" | sudo tee /root/cloudiff-cutover/artifacts.json >/dev/null && sudo /opt/cloudiff/artifact-executor/state-migrate -rows /root/cloudiff-cutover/artifacts.json -state /var/lib/cloudif/artifact-executor -dry-run` | `rows=N records=N`; import real depois com `mismatches=0` |
| H3 | `/project/archive` real do Forja | `sudo cutover-gate.sh` (G9) ou `curl -sS -o /dev/null -w "%{http_code}
" -K <(printf "header = "Authorization: Bearer %s"
" "$FORJA_AGENT_TOKEN") "http://127.0.0.1:18095/project/archive?project_slug=validacao-botao-cloudif-iff1860746&ref=main"` | `200` |
| H4 | Paridade da chave Ed25519 | `sudo openssl pkey -in /etc/cloudif/artifact-signing.key -pubout | diff - /etc/cloudif/artifact-signing.pub` | sem saida |
| H5 | **Decisao humana pendente**: base congelada `e4ff95...d72b7` x DB Trivy atual (36 CRITICAL / 34 HIGH) | rodar o scan descrito em `CUTOVER.md` §6/H5 com `TRIVY_IMAGE` real e registrar a decisao aprovada | **nao decidido**: este modulo NAO altera `BaseImage`, `CONTRACT.md` nem o catalogo. Sem decisao registrada = NO-GO |
| H6 | Unit + hardening + soak 24 h em `:19216` | `sudo install -m 0644 deploy/cloudif-artifact-executor-go.service /etc/systemd/system/`; `sudo install -d -m 0755 /etc/systemd/system/cloudif-artifact-executor-go.service.d`; `sudo install -m 0644 deploy/soak.conf /etc/systemd/system/cloudif-artifact-executor-go.service.d/soak.conf`; `sudo systemctl daemon-reload`; `sudo systemctl enable --now cloudif-artifact-executor-go.service`; `scripts/soak-check.sh` | `/readyz` 200 (o drop-in precisa de `ReadWritePaths`), 24 h sem erro, `systemd-analyze verify` limpo |
| H7 | Ensaio de rollback na janela | `sudo systemctl stop cloudif-artifact-executor-go.service && sudo systemctl disable cloudif-artifact-executor-go.service && sudo systemctl enable --now cloudif-artifact-executor.service`; depois `curl -s localhost:18216/health` | < 3 min, Python ativo em `:18216`; backup SQLite antes de aplicar `go-evidence.sql` |
| H8 | Multiplas replicas | — | nao suportado (lock por processo, D-8); manter 1 replica |

## Decisao

Cutover de producao: **BLOCKED** enquanto H1–H7 nao forem fechados com a
evidencia acima. O codigo, o gate local, o soak isolado e o rollback
SQLite->Go->SQLite estao prontos e foram reexecutados localmente (ver
`../VALIDATION.md` §10).
