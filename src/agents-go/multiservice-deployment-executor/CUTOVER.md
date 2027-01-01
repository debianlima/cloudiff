# CUTOVER — multiservice-deployment-executor (Python → Go)

Runbook **gateado** para substituir `cloudif-multiservice-deployment-executor.py`
(release `t074-apponly-v2-20261205`, `10.62.91.2:18230`) pelo binário Go deste
diretório. Nada aqui foi executado em produção; cada passo exige janela
aprovada e o gate correspondente fechado.

Regra única: **nenhum gate é "provavelmente ok"**. Ou há evidência anexada ao
chamado, ou o cutover não começa.

---

## 0. Papéis e janela

| Papel | Responsável | Confirma |
|---|---|---|
| Operador da janela | _______ | executa §4 e §6 |
| Dono do `deployment-broker` | _______ | aprova §1 G2/G3 e o contrato |
| Dono do estado/Postgres | _______ | aplica o schema (G4) e valida o export (G5) |
| Observador pós-cutover | _______ | §7 por 60 min |

Janela: 60 min de execução + 60 min de observação. Fora de horário de
publicação. Sem deploys de produção agendados durante a janela (o broker deve
estar em pausa de fila).

---

## 1. Gates de entrada

Cada gate tem comando de verificação e artefato. Anexar a saída ao chamado.

| # | Gate | Verificação | Critério | Evidência |
|---|---|---|---|---|
| G1 | Artefato reprodutível | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/multiservice-deployment-executor ./cmd/multiservice-deployment-executor && sha256sum dist/multiservice-deployment-executor` | ELF estático `linux/amd64`, digest registrado e igual ao do ticket | `dist/SHA256SUMS` |
| G2 | Testes e vet limpos | `go test -count=1 ./... && go vet ./...` | 100% verde, 0 warnings | log do job |
| G3 | Contrato aprovado | leitura de `CONTRACT.md` §9 (D1–D12) | dono do broker assina as 12 diferenças | aprovação no ticket |
| G4 | Schema Postgres aplicado (se `STATE_DSN`) | `psql "$DSN" -f sql/0001_multiservice_deployment_state.sql`; conferir que o host do DSN está em `IPAddressAllow` do unit Go | 4 tabelas `cloudiff_executor.multiservice_*` existem; `\dt cloudiff_executor.*`; host do banco permitido (o exemplo `10.62.90.20/32` já está no unit; outro host exige editar `IPAddressAllow`) | `psql` output + linha do unit |
| G5 | Export SQLite→JSON conferido | `python3 tools/export_state.py --database /var/lib/cloudif/multiservice-deployment-executor/deployments.db --output /root/state-export.json` (de `MIGRATION.md §5`) e contagens por tabela comparadas com `select count(*)` | contagens iguais; `state.json` 0600 owner `cloudiff-exec`; origem SQLite não modificada | saída do exportador + contagens |
| G6 | Snapshots no lugar | `du -sb compose-snapshots` e `sha256sum` do `private-spec.json` de três snapshots aleatórios | todos os diretórios referenciados existem; espaço livre ≥ uso + 10% | `du`/`sha256sum` |
| G7 | Docker saudável para o usuário do serviço | `systemd-analyze verify deploy/cloudif-multiservice-deployment-executor-go.service` e `sudo -u cloudiff-exec docker version --format '{{.Server.Version}}'` | unit válida; responde versão; `docker ps` funciona | saída |
| G8 | Integração real executada (8 cenários) | `CLOUDIFF_MULTISERVICE_INTEGRATION=1 CLOUDIFF_INTEGRATION_BIND_MOUNTS=1 go test -count=1 -timeout 60m ./internal/integration/ -v` num host com Docker | 17/17 verdes, incluindo cenários 1–8 e bridges (ver §2) | `evidence/integration-final.log` ou log do host |
| G9 | Rollback ensaiado | §6 executado em homologação com o binário real | volta ao Python em ≤ 5 min, `/health` idêntico | cronômetro + diff |

`G8` fecha localmente (17/17 em Docker real), mas a validação de **produção**
do gate só vale no host de homologação: a borda W1/307 não é alcançável da
estação de desenvolvimento e o checkout Forgejo é sintético. Ver `BLOCKED-HOST.md`.

Evidência local desta rodada (`evidence/local-final.log`): `gofmt`, `go vet`,
`go test`, `go test -race` e build `linux/amd64` estático; testes novos
`TestLegacySQLiteExportParity` (G5), `TestHardenedUnitContract` (G7/G9) e
`TestReadinessFailsClosedWhenDockerUnavailable` (D2). Isso fecha o que é local;
G4/G5 sobre dados reais, G7, G8 no host (W1/307 + checkout Forgejo real) e G9
(homologação) continuam **BLOCKED** até a janela.

**No-Go antes de T0:** qualquer gate G1–G9 sem evidência anexada ao chamado
cancela a janela — não existe "provavelmente ok". **Abort durante a janela:**
qualquer gatilho do §6 dispara rollback imediato (§6, ≤ 5 min), sem tentar
corrigir produção no meio do cutover.

---

## 2. Cenários de equivalência (forja-code.md §11.2)

O pacote `internal/integration` implementa os oito cenários. Eles rodam contra
um daemon Docker real, criam imagens locais e limpam tudo ao final.

| # | Cenário | Teste | O que prova |
|---|---|---|---|
| 1 | Contrato | `TestScenario01ContractDeploy` | 201/headers, campos, labels reais no Docker, porta só loopback, DELETE remove container e rede |
| 2 | Idempotência | `TestScenario02IdempotentReplay` | replay byte-idêntico = 1 container, `idempotent:true`; plano diferente = 409 |
| 3 | Falha de Docker | `TestScenario03DockerUnavailable` | daemon indisponível falha fechado (`404 image_not_found`/502), `/readyz` 503, nada criado e nenhum deploy registrado |
| 4 | Timeout | `TestScenario04HealthTimeout` | budget de prontidão de 90 s do release é respeitado, container e rede removidos |
| 5 | Crash/restart | `TestScenario05RestartRecovery` | estado reaberto por novo processo, captura `capturing` vira `failed`, replay não duplica |
| 6 | Concorrência | `TestScenario06ConcurrencyLimit` | segundo deploy concorrente = `429 executor_busy`, sem criar objetos |
| 7 | Promoção H→P | `TestScenario07HomologationToProductionPromotion` | snapshot real de stack Compose, deploy homologação, promoção preserva containers, produção rejeitada |
| 8 | Borda W1/307 | `TestScenario08PreviewRuntimeSnapshot` | captura de app de preview real (`cloudif-p31-w1-preview-app`), manifest/private-spec, remoção |

Extras do mesmo pacote: `TestManagedMongoDBLifecycle` (imagem Chainguard pinada,
volume, admin/user, auth, reuso, credencial inválida), `TestPostgresBackendParity`,
`TestPostgresEngineEndToEnd`, `TestPostgresRefusesMissingSchema`,
`TestPostgresRejectsTLSDowngrade`, `TestPublicationBridgeLifecycle`,
`TestPublicationBridgeActivation`, `TestRollbackRemovesGoObjectsByLabel`,
`TestDockerLabelsAreStable`.

---

## 3. Pré-cutover (T-30 min)

1. Congelar a fila do `deployment-broker` (nenhum deploy novo).
2. Confirmar que **não há deploy em andamento**:
   `curl -fsS http://10.62.91.2:18230/health | jq .deployments` → apenas `running`
   estabilizado; nenhum `in_progress`.
3. Exportar o estado SQLite (`MIGRATION.md §5`) e conferir contagens (G5).
4. Copiar `compose-snapshots/` se o disco novo for outro (G6).
5. Registrar no ticket: digest G1 e horário de início.

## 4. Cutover (T0, ~10 min)

```bash
# 4.1 parar o Python (mesmo nome de unit)
systemctl stop cloudif-multiservice-deployment-executor.service
systemctl is-active cloudif-multiservice-deployment-executor.service || true

# 4.2 diretórios e estado
install -d -o cloudiff-exec -g cloudiff-exec -m 0700 \
  /var/lib/cloudif/multiservice-deployment-executor \
  /var/lib/cloudif/multiservice-deployment-executor/compose-snapshots \
  /var/lib/cloudif/multiservice-deployment-executor/compose-runtime \
  /var/lib/cloudif/multiservice-deployment-executor/bridges
install -o cloudiff-exec -g cloudiff-exec -m 0600 /root/state-export.json \
  /var/lib/cloudif/multiservice-deployment-executor/state.json

# 4.3 release + pointer (side by side)
install -o root -g root -m 0755 dist/multiservice-deployment-executor \
  /srv/cloudif/app-releases/multiservice-deployment-executor/go-<version>/bin/
ln -sfn /srv/cloudif/app-releases/multiservice-deployment-executor/go-<version> \
  /srv/cloudif/app-pointers/multiservice-deployment-executor-go

# 4.4 unit Go endurecida (deploy/), side by side com a Python
install -o root -g root -m 0644 deploy/cloudif-multiservice-deployment-executor-go.service \
  /etc/systemd/system/cloudif-multiservice-deployment-executor-go.service
systemctl daemon-reload
systemctl start cloudif-multiservice-deployment-executor-go.service
```

Smoke imediato (token vem do env, nunca da linha de comando):

```bash
curl -fsS http://10.62.91.2:18230/healthz
curl -fsS http://10.62.91.2:18230/readyz
curl -fsS http://10.62.91.2:18230/health | jq .
journalctl -u cloudif-multiservice-deployment-executor -n 50 --no-pager
```

Paridade somente-leitura (comparar com o snapshot pré-cutover):

```bash
curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://10.62.91.2:18230/v1/projects/<slug>/runtime-state?environment=homologation" | jq .
curl -fsS -H "Authorization: Bearer $TOKEN" \
  "http://10.62.91.2:18230/v1/compose-sources/<slug>" | jq '.source_digest, .edge_commit'
```

## 5. Canário (T+10 a T+25)

1. Deploy de homologação de projeto descartável pelo broker normal.
2. Conferir: `deployments[].status=running`, containers com label
   `org.cloudiff.deployment=<dep_id>`, porta só em 127.0.0.1, `/metrics` sem 5xx.
3. `DELETE` do canário e conferir remoção de containers, rede e runtime-state.
4. Só então liberar a fila do broker.

## 6. Rollback (≤ 5 min, sem perda)

Gatilhos — **qualquer um** dispara rollback imediato, sem discussão:

- `/readyz` falha 2× consecutivas (30 s);
- qualquer `5xx` em rotas `/v1/*` que o Python não produzia;
- deploy de canário falha ou fica `failed`;
- divergência de paridade em `/health`, runtime-state ou `/v1/compose-sources`;
- `journalctl` com `"level":"ERROR"` em recuperação de boot;
- decisão do operador da janela (critério humano).

Ensaio local já coberto: `TestRollbackRemovesGoObjectsByLabel` (17/17) e
`TestHardenedUnitContract` (unit side-by-side + `Conflicts=` + `TimeoutStopSec`
≥ 30 s). O ensaio no host de homologação com o binário real continua sendo o
fechamento do G9.

```bash
# 6.1 parar o Go
systemctl stop cloudif-multiservice-deployment-executor-go.service

# 6.2 subir a unit Python original: nada foi trocado no lugar dela
systemctl start cloudif-multiservice-deployment-executor.service
systemctl is-active cloudif-multiservice-deployment-executor.service

# 6.3 smoke do Python
curl -fsS http://10.62.91.2:18230/health | jq .service
```

Pós-rollback (auditoria obrigatória):

```bash
docker ps -a --filter label=org.cloudiff.deployment --format '{{.Names}} {{.Status}}'
docker network ls --filter label=org.cloudiff.deployment
docker volume ls --filter label=org.cloudiff.project
```

Containers criados pelo Go são objetos Docker normais com os mesmos nomes e
labels; o Python os inspeciona e remove normalmente. Se um deploy Go estiver em
andamento no momento do rollback, desative-o pela API Python
(`/v1/deployments/deactivate`) ou remova por label `org.cloudiff.deployment`.

O que **não** precisa ser feito no rollback (e por quê):

- `deployments.db` nunca foi escrito pelo binário Go → fica íntegro;
- `compose-snapshots/` é append-only e com o mesmo layout/nomes;
- `state.json` pode ser apagado (histórico derivado dos deploys vivos) — mas
  **não apagar antes** de capturar a lista de deploys para a auditoria;
- bridges usam o mesmo `nginx.conf` e os mesmos nomes de container.

## 7. Observação pós-cutover (60 min)

- `/readyz` a cada 30 s; alerta após 2 falhas.
- `/metrics`: `cloudiff_executor_requests_total{code="5xx"}`, `cloudiff_executor_inflight`,
  p99 do histograma.
- `journalctl -u cloudif-multiservice-deployment-executor -g '"level":"ERROR"'`.
- Disco: crescimento de `compose-snapshots/`, tamanho de `state.json`.
- Se `STATE_DSN` estiver ativo: erros de conexão/`pg_stat_activity` no Postgres
  (o `/readyz` cobre Docker, não o banco) e `pg_dump -n cloudiff_executor` no
  backup diário.
- Docker: nenhum container com `org.cloudiff.deployment` órfão após deploy falho.

## 8. Encerramento

1. Registrar no ticket: início/fim, gates, canário, incidentes, decisão.
2. Manter o release Python e `deployments.db` por um ciclo de retenção
   (`MIGRATION.md §10`).
3. Não apagar `state.json` nem snapshots: são o único registro dos deploys da
   era Go até o Postgres assumir (ou até o próximo ciclo).
4. Se `STATE_DSN` foi usado, `pg_dump -n cloudiff_executor` entra no backup
   diário antes de declarar o cutover concluído.
