# CUTOVER — production-sealed-target (Python → Go)

Runbook do cutover e do rollback. **Este documento é executado no host, por um
operador, em janela aprovada.** Nada aqui foi executado contra produção a partir
deste workspace: não houve SSH, `systemctl`, escrita em `/opt`, `/srv` ou
`/var/lib/cloudif`, nem leitura de segredo. As evidências locais estão na §9.

| Item | Valor |
|---|---|
| Serviço / unidade | `cloudif-production-sealed-target.service` |
| Bind | `10.62.91.2:18218` |
| Estado | `/var/lib/cloudif/production-sealed-target/state.json` (somente leitura) |
| Versão Go | `0.1.0` |
| Oráculo Python congelado | `sha256:eaa9faec…d1c4a`, 19 linhas, 1.606 bytes |
| Artefato | `dist/cloudif-production-sealed-target-linux-amd64`, ELF estático |
| Downtime esperado no swap | segundos (stop do Python + start do Go na mesma porta) |

---

## 1. Portões antes da janela (nada avança com um item aberto)

- [ ] aprovação formal da janela (quem aprovou, quando, duração).
- [ ] oráculo inalterado: `sha256sum testdata/legacy/cloudif-production-sealed-target.py`
      = `eaa9faec4b3e4f674669f769048e90fde6fe72018da9e8f0a927b51ee90d1c4a`.
- [ ] artefato confere: sha256 do binário igual ao registrado na §9 e rebuild
      reprodutível (`./build.sh` → mesmo sha256).
- [ ] `go test ./...`, `go test -race ./...`, `go vet ./...`, `gofmt -l .` verdes.
- [ ] `python tools/equiv_check.py` → `24/24` congelados, `6/6` aditivos, 0 falhas.
- [ ] fase 2 (shadow) verde **no host** (§3), inclusive `/v1/status` idêntico com o
      `state.json` real.
- [ ] rollback arquivado antes de tocar em qualquer coisa (§6.1): unidade atual e
      drop-in copiados, caminho do binário Python anotado.
- [ ] `state.json` legível pelo usuário da unidade nova **ou** decisão registrada de
      manter `User=root` (ver §3.1).
- [ ] drop-in `network.conf` preservado (`IPAddressDeny=any` + allowlist) — é o
      controle de acesso real; não existe auth no serviço.

## 2. Artefato e verificação de integridade

No host, antes de instalar:

```bash
sha256sum cloudif-production-sealed-target-linux-amd64
# deve ser o sha256 da §9
file cloudif-production-sealed-target-linux-amd64
# ELF 64-bit LSB, x86-64, statically linked, stripped
./cloudif-production-sealed-target-linux-amd64 -version
# cloudif-production-sealed-target 0.1.0 (go1.x)
```

O binário é reconstruível byte a byte a partir de `build.sh`
(`-trimpath -buildid=`, sem dependência externa); qualquer divergência de sha256
significa árvore de fontes diferente — **não instalar**.

## 3. Fase 2 — shadow no host (`127.0.0.1:18221`)

Objetivo: provar equivalência contra a produção **sem** tocar na unidade atual.
O shadow lê o **mesmo** `state.json` (somente leitura) e escuta só em loopback.

```bash
install -d -m 0755 /opt/cloudiff-v2/sealed-target/0.1.0
install -m 0755 cloudif-production-sealed-target-linux-amd64 \
  /opt/cloudiff-v2/sealed-target/0.1.0/cloudif-production-sealed-target
ln -sfn /opt/cloudiff-v2/sealed-target/0.1.0 /opt/cloudiff-v2/sealed-target/current

systemd-run --unit=sealed-shadow --collect \
  --property=Restart=no --property=MemoryMax=32M \
  /opt/cloudiff-v2/sealed-target/current/cloudif-production-sealed-target \
  -addr 127.0.0.1:18221 \
  -state-file /var/lib/cloudif/production-sealed-target/state.json
```

### 3.1 Leitura do estado

A unidade atual roda como `root` e o `state.json` é `root`. A unidade proposta usa
`User=cloudif-sealed`.

```bash
# se a unidade nova for rodar como cloudif-sealed:
sudo -u cloudif-sealed test -r /var/lib/cloudif/production-sealed-target/state.json \
  && echo READABLE || echo NOT-READABLE
```

`NOT-READABLE` → manter `User=root` na unidade da janela e registrar a exceção no
log de cutover (§11). Trocar o dono do arquivo **é** escrita em produção: fora do
escopo desta janela.

### 3.2 Diff lado a lado

Rodar contra as duas portas, com `--path-as-is` (sem ele o `curl` colapsa `//` e o
teste não vê a normalização do CPython):

```bash
LIVE=10.62.91.2:18218
SHADOW=127.0.0.1:18221

check() {
  local method=$1 path=$2
  local a=$(curl -s --path-as-is -X "$method" -o /tmp/a.body -w '%{http_code}' "http://$LIVE$path")
  local b=$(curl -s --path-as-is -X "$method" -o /tmp/b.body -w '%{http_code}' "http://$SHADOW$path")
  if [ "$a" = "$b" ] && cmp -s /tmp/a.body /tmp/b.body; then
    echo "OK   $method $path ($a, $(wc -c </tmp/a.body) bytes)"
  else
    echo "DIFF $method $path: live=$a shadow=$b"
    cmp /tmp/a.body /tmp/b.body
  fi
}

for p in /health //health ///health /v1/status //v1/status /nope / /v1/deploy \
         '/health?probe=1' /health/ /health// /%68ealth; do check GET "$p"; done
for p in /v1/status /health //health; do check POST "$p"; done
```

Critério de saída da fase 2: **todos** os casos acima `OK`. `/v1/status` é
determinístico porque o arquivo existe — se ele mudar entre as duas leituras,
repetir o par.

Rotas aditivas não têm contraparte no Python; conferir só no shadow:

```bash
for p in /healthz /readyz /metrics '/metrics?x=1'; do
  printf '%-16s %s\n' "$p" "$(curl -s -o /dev/null -w '%{http_code}' "http://$SHADOW$p")"
done   # esperado: 200, 200, 200, 200
```

Valores de referência (corpo exato, sem newline):

| Corpo | Bytes | sha256 prefixo |
|---|---:|---|
| `/health` | 157 | `0cbdf6b7…` |
| 503 `production_target_sealed` | 180 | `ddcc009c…` |
| 405 `effects_not_supported` | 109 | `6fd17a26…` |
| 501 `unsupported_method` | 65 | `b56a9287…` |
| `/healthz` | 102 | `14b97451…` |
| `/readyz` (`state_source=file`) | 107 | `7692b7bd…` |

RSS do shadow no host (o número que a §9 não pode provar):

```bash
systemctl show sealed-shadow -p MemoryCurrent -p TasksCurrent
# repetir depois de rajada: ab -n 400 -c 16 http://127.0.0.1:18221/v1/status
```

Limpeza do shadow (sempre ao fim da fase 2, verde ou não):

```bash
systemctl stop sealed-shadow 2>/dev/null || true
```

## 4. Fase 3 — janela de produção

Cada passo tem verificação. Qualquer verificação falha → **§6** imediatamente.

### 4.1 Capturar o estado de referência

```bash
TS=$(date +%Y%m%dT%H%M%S)
ARCHIVE=/root/sealed-cutover-$TS
install -d -m 0700 "$ARCHIVE"
systemctl cat cloudif-production-sealed-target.service > "$ARCHIVE/unit.before"
systemctl show cloudif-production-sealed-target.service \
  -p FragmentPath -p ExecStart -p User -p IPAddressDeny -p IPAddressAllow \
  -p MemoryMax -p Restart > "$ARCHIVE/show.before"
cat /etc/systemd/system/cloudif-production-sealed-target.service.d/network.conf \
  > "$ARCHIVE/network.conf" 2>/dev/null || true
curl -s --path-as-is -o "$ARCHIVE/status.before" http://10.62.91.2:18218/v1/status
sha256sum "$ARCHIVE"/* | tee "$ARCHIVE/sha256.before"
```

O `status.before` é a referência do `/v1/status`: depois do cutover, o corpo tem de
ser **byte a byte** o mesmo (mesmo arquivo, mesma ordem de chaves, mesmo
`Content-Length`).

### 4.2 Instalar a versão

```bash
install -d -m 0755 /opt/cloudiff-v2/sealed-target/0.1.0
install -m 0755 cloudif-production-sealed-target-linux-amd64 \
  /opt/cloudiff-v2/sealed-target/0.1.0/cloudif-production-sealed-target
ln -sfn /opt/cloudiff-v2/sealed-target/0.1.0 /opt/cloudiff-v2/sealed-target/current
sha256sum /opt/cloudiff-v2/sealed-target/current/cloudif-production-sealed-target
```

### 4.3 Trocar a unidade (mesmo nome, mesmo drop-in)

A unidade da §4 do `MIGRATION.md` — versionada em
`deploy/cloudif-production-sealed-target.service` — substitui o `ExecStart` do
Python e preserva as linhas de `IPAddressDeny`/`IPAddressAllow` e `User`, que
passam a viver no arquivo principal. O drop-in `network.conf` **não** é removido:
as linhas podem estar nos dois lugares sem conflito, e removê-lo é o risco
operacional nº 1.

```bash
install -m 0644 deploy/cloudif-production-sealed-target.service \
  /etc/systemd/system/cloudif-production-sealed-target.service
systemctl daemon-reload
systemctl show cloudif-production-sealed-target.service \
  -p IPAddressDeny -p IPAddressAllow -p MemoryMax -p User
# IPAddressDeny=any e as quatro allowlists têm de aparecer
```

### 4.4 Swap e smoke

```bash
systemctl stop cloudif-production-sealed-target.service
ss -ltn | grep -q ':18218' && echo "PORTA AINDA OCUPADA — ABORTAR" || echo "porta livre"
systemctl start cloudif-production-sealed-target.service
sleep 1
systemctl is-active cloudif-production-sealed-target.service
```

Smoke obrigatório (todos têm de passar):

```bash
curl -s -o /tmp/h.body -w 'health=%{http_code} ' http://10.62.91.2:18218/health
wc -c </tmp/h.body          # 157
sha256sum /tmp/h.body       # 0cbdf6b71c0fa47930c741a0f1b3629af9a293fa75702ac4037c0bf94d20a805

curl -s --path-as-is -o /tmp/s.body -w 'status=%{http_code} ' http://10.62.91.2:18218/v1/status
cmp /tmp/s.body "$ARCHIVE/status.before" && echo "status byte-identical"

curl -s -o /dev/null -w 'sealed=%{http_code}\n'   http://10.62.91.2:18218/nope      # 503
curl -s -o /dev/null -w 'dblslash=%{http_code}\n' --path-as-is http://10.62.91.2:18218//health  # 200
curl -s -o /dev/null -w 'post=%{http_code}\n' -X POST http://10.62.91.2:18218/v1/status        # 405
curl -s -o /dev/null -w 'metrics=%{http_code}\n' http://10.62.91.2:18218/metrics                # 200
journalctl -u cloudif-production-sealed-target.service -n 20 --no-pager
```

### 4.5 Critérios de abortar (rollback imediato, §6)

| Sintoma | Ação |
|---|---|
| unidade não fica `active` em 10 s | rollback |
| `/health` ≠ 200, ≠ 157 bytes ou sha256 diferente | rollback |
| `/v1/status` ≠ `status.before` (byte a byte) | rollback |
| `/nope` ≠ 503, `//health` ≠ 200, POST ≠ 405 | rollback |
| `IPAddressDeny`/allowlist ausentes no `systemctl show` | rollback |
| RSS > 12 MB ocioso ou > 32 MB em pico | rollback e reavaliar `GOMAXPROCS` |
| erro de permissão no `state.json` no journal | rollback |

## 5. Fase 4 — observação de 24 h

```bash
# 5xx tem de ser zero (o serviço não tem caminho 5xx fora de falha de encode)
curl -s http://10.62.91.2:18218/metrics | grep 'requests_total'
# latência p99 alvo ≤ 20 ms: usar o histograma
curl -s http://10.62.91.2:18218/metrics | grep 'request_duration_seconds_bucket'
systemctl show cloudif-production-sealed-target.service -p MemoryCurrent -p TasksCurrent
journalctl -u cloudif-production-sealed-target.service --since '24 hours ago' -p warning
```

Critérios: zero `code="5xx"`, `MemoryCurrent` estável abaixo de 12 MB ocioso,
nenhum `state_unreadable` repetido além do esperado, `/readyz` 200. Só depois das
24 h a fase 5 é autorizada.

## 6. Rollback

### 6.1 Antes da janela (arquivar)

```bash
# já feito na §4.1: $ARCHIVE tem unit.before, show.before, network.conf,
# status.before. Anotar também o ExecStart do Python:
systemctl show cloudif-production-sealed-target.service -p ExecStart
```

### 6.2 Execução (alvo: < 2 minutos, sem perda de dados)

```bash
systemctl stop cloudif-production-sealed-target.service

# restaurar a unidade e o drop-in exatamente como estavam
install -m 0644 "$ARCHIVE/unit.before" \
  /etc/systemd/system/cloudif-production-sealed-target.service
[ -f "$ARCHIVE/network.conf" ] && install -d -m 0755 \
  /etc/systemd/system/cloudif-production-sealed-target.service.d && \
  install -m 0644 "$ARCHIVE/network.conf" \
  /etc/systemd/system/cloudif-production-sealed-target.service.d/network.conf

systemctl daemon-reload
systemctl start cloudif-production-sealed-target.service
sleep 1
systemctl is-active cloudif-production-sealed-target.service

curl -s -o /tmp/r.body -w 'rollback health=%{http_code} ' http://10.62.91.2:18218/health
wc -c </tmp/r.body          # 157
curl -s -o /tmp/r.body -w 'rollback status=%{http_code}\n' http://10.62.91.2:18218/v1/status
cmp /tmp/r.body "$ARCHIVE/status.before" && echo "status byte-identical to pre-cutover"
```

Observações:

- Não há migração de dados: o `state.json` é lido, nunca escrito
  (`TestStoreNeverWrites`). Nenhum SQLite, nenhum artefato, nenhuma credencial.
- As rotas aditivas (`/healthz`, `/readyz`, `/metrics`) **desaparecem** no
  rollback — o Python responde 503 nelas. Monitores que passaram a usá-las durante
  a janela voltam ao comportamento antigo, que é o esperado.
- O binário Go pode ficar em `/opt/cloudiff-v2/sealed-target/0.1.0` (não é
  carregado se a unidade não aponta para ele); remover só depois do encerramento.
- Se o rollback também falhar, o último recurso é subir o Python direto com o
  `ExecStart` arquivado em `$ARCHIVE/show.before` — o processo não depende de
  Docker, SQLite ou de qualquer serviço da família.

### 6.3 Ensaio local do rollback (executado neste workspace)

`python tools/cutover_rehearsal.py` põe as duas versões na **mesma porta**, em
sequência, e re-mede o contrato a cada passo:

```
1. python serving (baseline)
  snapshot A: 7 frozen probes, additive /healthz=503, /readyz=503, /metrics=503
2. cutover -> go on the same port
  snapshot B, ready in 53 ms: 7 frozen probes, additive /healthz=200, /readyz=200, /metrics=200
3. rollback -> python on the same port
  snapshot C: 7 frozen probes, additive /healthz=503, /readyz=503, /metrics=503

cutover: 7/7 frozen probes reproduced by Go
rollback: 7/7 frozen probes back to the baseline, 0 additive route(s) leaked
0 failure(s)
```

Cobre o swap de processo na mesma porta e o contrato; **não** cobre `systemctl`,
`IPAddressDeny`, cgroup nem o `state.json` real. Esses ficam para a janela (§4).

O ensaio escolhe a porta por teste de bind (`18320`, `19220`, `20320`, `21320`) e
aborta se o processo iniciado não for o esperado — na primeira execução, uma porta
fixa estava ocupada por outro serviço do ambiente e o "baseline" medido era o
processo alheio. Se for rodar o ensaio num host com serviços vizinhos, mantenha
essa checagem em vez de fixar porta.

## 7. Fase 5 — retirar o Python

Só depois de 24 h verdes e de uma release:

1. manter `$ARCHIVE` por 30 dias (é o rollback documental);
2. remover a unidade de shadow e o diretório `/opt/cloudiff-v2/sealed-target/<versão antiga>`;
3. atualizar `MIGRATION.md` §7 marcando o critério de cutover como executado, com
   data, operador e sha256 do binário em produção.

## 8. Falhas conhecidas que **não** são regressão

| Sintoma | Explicação |
|---|---|
| `PUT`/`DELETE`/`HEAD` respondem JSON e o Python respondia HTML | diferença #8 do `CONTRACT.md`; o código 501 é o mesmo |
| `/healthz`, `/readyz`, `/metrics` respondem 200 no Go e 503 no Python | rotas aditivas (ADR-0001), `CONTRACT.md` §2 |
| `state.json` com `1e3`, `\/` ou `NaN` ecoa diferente | o Python decodifica e recodifica; o Go compacta. O escritor real é `json.dumps` (`ensure_ascii`), que não produz essas formas — diferença #14 |
| `Server:` ausente e HTTP/1.1 com keep-alive | diferenças #1 e #2, benignas |
| `/v1/status` com JSON inválido responde 200 com o documento default | igual ao Python; `/readyz` é quem sinaliza 503 |

## 9. Evidências deste workspace

| Item | Valor |
|---|---|
| Binário `linux/amd64` | `ae71e61e90d9216479cd7cc176fd191604af67a1a9c374f097093fd759d9a3c3`, 6.172.798 bytes, ELF estático stripped |
| Oráculo | `eaa9faec…d1c4a`, 19 linhas, 1.606 bytes, `cmp` verbatim contra a cópia de produção usada na validação |
| `go test ./...` | 27 testes de topo, 90,2% de cobertura em `internal/sealed` |
| `go test -race ./...` | ok, sem data race |
| Equivalência Windows (Python 3.11.15 × Go) | 24/24 congelados byte a byte, 4/4 código 501, 6/6 aditivos |
| Equivalência Linux (Python 3.12.3 × ELF) | idem 24/24, 4/4, 6/6 |
| Ensaio de cutover/rollback | 7/7 e 7/7, 0 vazamento, Go pronto em 53 ms |
| RSS Linux (WSL, kernel 6.18) | 7,5–7,8 MB ocioso; com pin `GOMAXPROCS=1/2`: 10,3/10,9 MB; no default (28 CPUs), quatro rajadas de 400 req/16 workers: 11,9–13,6 MB |
| `SIGTERM` | drena, loga `draining`/`stopped`, exit 0, porta fecha |

Reprodução: `MIGRATION.md` §2 e §3; `python tools/equiv_check.py`;
`python tools/cutover_rehearsal.py`.

## 10. O que este runbook não prova

1. `IPAddressDeny=any` + allowlist — é do systemd; só o host exercita.
2. RSS sob o cgroup real (`MemoryMax=32M`) e o `state.json` de produção.
3. Janela, aprovação e a execução do `systemctl` — nenhum comando deste documento
   foi rodado contra produção.
4. Soak longo (> 24 h) e comportamento sob HTTP/2/TLS (fora de escopo: o serviço é
   HTTP/1.1 em texto claro, como o original).

## 11. Log da janela (preencher)

| Campo | Valor |
|---|---|
| Data/hora início | |
| Operador | |
| Aprovador / ticket | |
| sha256 do binário instalado | |
| `state.json` legível pelo usuário da unidade? | |
| `User` usado | |
| `status.before` sha256 | |
| Fase 2 (shadow) — resultado | |
| Smoke pós-swap — resultado | |
| Rollback necessário? | |
| Observação 24 h — resultado | |
| Encerramento (fase 5) | |
