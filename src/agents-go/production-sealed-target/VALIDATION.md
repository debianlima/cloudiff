# VALIDATION — production-sealed-target (Go)

Validação independente do módulo `agents/production-sealed-target` antes do
cutover. Executada em 2026-12-14, **sem tocar em produção**: nenhum SSH, nenhum
segredo lido, nenhuma escrita em `/srv`, `/opt`, `/var/lib/cloudif` ou em
qualquer outro módulo. A leitura do serviço de produção foi feita na cópia
read-only do repositório (`E:/pgh-work/repos/cloudiff-work`).

Base documental: `forja-code.md` §1/§2.3/§8.1/§9.1/§10.2–§10.5, `forja-rea.md`
§5.4/§10/§12/§13, `ADR-0001-GO-AGENTS.md`.

Ambientes usados:

| Ambiente | Uso |
|---|---|
| Windows 11, Go 1.26.3, Python 3.11.15 | build, `go test`/`vet`/`gofmt`, cross-build, equivalência lado a lado |
| WSL Ubuntu 24.04 (kernel 6.18), Python 3.12.3 | execução do **ELF real**, smoke, RSS Linux, equivalência Linux × Linux |

`GOCACHE`/`GOTMPDIR` em `C:/Users/aluno/AppData/Local/hermes/cache`.

---

## 1. Release candidate (RC)

Não existe repositório git neste workspace (`git rev-parse` falha); o RC é
identificado por hash de conteúdo.

| Item | Valor |
|---|---|
| Fingerprint da árvore de fontes/docs | `sha256:646ba5bb3304ceafa11288382a1678cbd992c898e32dc6ef8f80409027af2114` |
| Binário `linux/amd64` | `sha256:becdf4e7ffdc3eb16249e876ed58bc70675230b62c8ff6ce1394ef3c328c3477` |
| Tamanho | 6.164.606 bytes (5,88 MiB) |
| Tipo | ELF 64-bit LSB, x86-64, **statically linked, stripped** |
| Oráculo congelado | `sha256:eaa9faec…d1c4a`, 19 linhas, 1.606 bytes |
| `go.mod` | `cloudiff.local/agents/production-sealed-target`, go 1.26.3, **sem `require`** |
| Dependências externas | nenhuma (`go list -m all` = só o módulo) |
| Linhas de código | 800 (`*.go` não-teste) + 736 (`*_test.go`) |
| Cobertura (`internal/sealed`) | **89,7%** |

**Build reprodutível confirmado:** o binário reconstruído a partir da árvore
atual é **byte-idêntico** ao artefato já presente em `dist/` (`cmp` = 0, mesmo
sha256). `-trimpath -buildid=` fazem o hash depender só do fonte.

> **Números desta seção são do RC original.** Depois da correção do RC-1 o
> artefato foi reconstruído: fingerprint `3fcf2f5f…`, binário `ae71e61e…`,
> 6.172.798 bytes — ver §11.6.

O fingerprint cobre `build.sh`, `cmd/**`, `internal/**`, `go.mod`,
`testdata/legacy/*.py`, `testdata/state.example.json`, `tools/equiv_check.py`,
`README.md`, `CONTRACT.md`, `MIGRATION.md`; não cobre `dist/` (gitignored) nem
este `VALIDATION.md`. Reproduzir com:

```bash
find . -type f \( -name "*.go" -o -name "*.md" -o -name "*.mod" -o -name "*.sh" -o -name "*.py" -o -name "*.json" \) -not -path "./dist/*" -not -name "VALIDATION.md" | sort | xargs sha256sum | sha256sum
# 646ba5bb...  (reproduzido apos esta validacao: a arvore nao foi alterada)
```

### 1.1 O oráculo é cópia verbatim — provado

| Item | Fonte de produção | `testdata/legacy` |
|---|---|---|
| Linhas | 19 | 19 |
| Bytes | 1.606 | 1.606 |
| sha256 | `eaa9faec…d1c4a` | `eaa9faec…d1c4a` |

`cmp` = idêntico, byte a byte. Fonte lida:
`E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/production-sealed-target-current/cloudif-production-sealed-target.py`.

`TestLegacyOracleIsFrozen` fixa o mesmo sha256 **e** as 19 linhas: qualquer
mudança de contrato quebra o teste de propósito. **A equivalência é medida
contra o código real de produção, não contra uma paráfrase.**

---

## 2. Build e verificações estáticas

Todas executadas nesta validação, com `-count=1` (sem cache de resultado).

| Comando | Resultado |
|---|---|
| `gofmt -l .` | vazio |
| `go vet ./...` | exit 0, sem diagnósticos |
| `go test ./...` | **ok**, 24 testes de topo + 18 subtestes, 3,65 s |
| `go test -race ./...` | **ok**, 7,07 s, nenhum data race |
| `go build ./cmd/...` (host) | ok |
| cross-build `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` | ok, ELF estático, 6.164.606 bytes |
| sha256 do cross-build vs `dist/` | **idêntico** |
| `-version` | `cloudif-production-sealed-target 0.1.0 (go1.26.3)` |
| config inválida (`-addr=not-an-addr`) | exit 1, mensagem tipada, sem panic |
| `grep` por `TODO`/`FIXME`/`panic(` | nenhum |
| `grep` por escrita em arquivo fora de teste | nenhuma (só `http.ResponseWriter.Write`) |
| varredura de segredo no módulo | nada (o único "token" é literal de teste) |

O claim do `README.md` — "24 testes" — confere: 24 funções `Test*`, 89,7% de
cobertura na única package com lógica. `cmd/` é wrapper fino sem teste (0%).

---

## 3. Equivalência de fio

Três medições independentes, todas com o Python legado e o Go servindo o
**mesmo** `state.json` em portas diferentes, comparando status, corpo byte a
byte, `Content-Type`, `Cache-Control`, `X-Content-Type-Options` e
`Content-Length`.

### 3.1 Harness do próprio módulo

`python tools/equiv_check.py` → `7/7 cases identical`, exit 0.

### 3.2 Matriz ampliada (18 casos, Windows e Linux)

Além dos 7 casos do harness: caminho raiz, `/v1/deploy`, barra final em
`/v1/status`, `//health`, `/%68ealth`, fragmento, `PUT`/`PATCH`/`DELETE`/`HEAD`.

| Caso | Python | Go | Veredito |
|---|---:|---:|---|
| `GET /health` | 200 | 200 | **idêntico** |
| `GET /v1/status` (arquivo presente) | 200 | 200 | **idêntico** |
| `GET /` | 503 | 503 | **idêntico** |
| `GET /nope` | 503 | 503 | **idêntico** |
| `GET /v1/deploy` | 503 | 503 | **idêntico** |
| `GET /health?probe=1` | 503 | 503 | **idêntico** |
| `GET /health/` | 503 | 503 | **idêntico** |
| `GET /v1/status/` | 503 | 503 | **idêntico** |
| `GET /%68ealth` | 503 | 503 | **idêntico** |
| `GET /health#frag` | 503 | 503 | **idêntico** |
| `POST /v1/status` | 405 | 405 | **idêntico** |
| `POST /health` | 405 | 405 | **idêntico** |
| `POST /` | 405 | 405 | **idêntico** |
| `PUT /health` | 501 | 501 | código igual; corpo/headers diferem — **diferença #8 documentada** |
| `DELETE /v1/status` | 501 | 501 | idem |
| `PATCH /health` | 501 | 501 | idem |
| `HEAD /health` | 501 | 501 | código igual, corpo vazio nos dois; headers diferem (idem) |
| `GET //health` | **200** | **503** | **divergência NÃO documentada — ver §4, RC-1; corrigida e revalidada em §11.2** |

Resultado idêntico nas duas plataformas (Windows/Python 3.11 e
Linux/Python 3.12). O `Content-Length: 157` do `/health` confere com o valor
declarado no `CONTRACT.md`.

### 3.3 Fallback (arquivo de estado ausente)

Python e Go devolveram **o mesmo corpo, byte a byte, incluindo `created_at`**
(same second), na mesma ordem de chaves:

```
{"ok":true,"state":{"project_slug":"atalhos-cloudif-iff1860746","sealed":true,
"activation_allowed":false,"production_effects_enabled":false,"active_release_id":null,
"artifact_alias_attached":false,"published_ports":[],"created_at":…},"secrets_exposed":false}
```

Este é o caminho que o alvo usa quando nasce sem estado — o mais provável no
boot. Está fiel.

### 3.4 Documento de estado: o que o Go ecoa vs o que o Python recodifica

O Python faz `json.load` + `json.dumps` (decodifica e reencoda); o Go faz
`json.Compact` (só remove espaço). Medido com arquivos de estado sintéticos:

| Conteúdo do `state.json` | Python | Go | Situação |
|---|---|---|---|
| `{"note":"caf\u00e9"}` | `caf\u00e9` | `caf\u00e9` | **idêntico** |
| `{"note":"café"}` (UTF-8 cru) | `caf\u00e9` | `café` | difere em bytes; JSON semanticamente igual — diferença #5 |
| `{"a":1,"a":2}` | `{"a":2}` | `{"a":1,"a":2}` | diferença #4 documentada |
| `{"n":1.0}` | `1.0` | `1.0` | **idêntico** |
| `{"n":1e3}` | `1000.0` | `1e3` | difere; **não** está na tabela do `CONTRACT.md` |
| `{"note":"a\/b"}` | `a/b` | `a\/b` | difere; **não** está na tabela |
| `{"n":NaN}` | `NaN` | fallback | difere; **não** está na tabela |
| `  {"padded": true }  \n` | compactado | compactado | **idêntico** |

O caso que importa na prática é o primeiro: o `state.json` é escrito pela
plataforma Python com `ensure_ascii=True` por default, então não-ASCII aparece
no arquivo como `\uXXXX` e o Go **reproduz byte a byte**. `\/`, `1e3` e `NaN`
não são produzidos por um escritor Python (`json.dumps` não escapa `/`, emite
`1000.0` e não gera `NaN` a partir do esquema selado). São bordas teóricas, mas
o `CONTRACT.md` §4 deveria mencioná-las na mesma linha de "normalização de
escape/número" — ver M-4.

---

## 4. Achados

### RC-1 (bloqueia o cutover de produção) — `//` no início do caminho

**Sintoma:** `GET //health` e `GET //v1/status` respondem **200 no Python** e
**503 no Go**. Reproduzido em Windows (Python 3.11) e Linux (Python 3.12).

**Causa raiz:** o `CONTRACT.md` §1 afirma que o Python comparava `self.path` e
que o Go replica isso "contra o request target cru". Isso é verdade para a
query string, mas **não** para barras duplicadas: o
`BaseHTTPRequestHandler.parse_request` do CPython normaliza o alvo **antes** da
comparação —

```python
# http/server.py (CPython, parse_request)
if self.path.startswith('//'):
    self.path = '/' + self.path.lstrip('/')  # Reduce to a single /
```

— enquanto o Go compara `r.RequestURI` verbatim no `serveGET`. Portanto a divergência de wire existe e não está em nenhuma das 12 linhas da
tabela de diferenças.

**Impacto:** um monitor ou proxy que emita `//health` (rewrite de path, cliente
mal formado) recebe 200 hoje e 503 depois do cutover — falso negativo de saúde
justamente na janela de observação de 24 h. Nenhum consumidor documentado usa
essa forma, então o risco é baixo, mas o modo de falha é ruim (503
`production_target_sealed`, que um monitor ingênuo pode ler como "selado" em vez
de "quebrado").

**Correção sugerida (três linhas novas em `internal/sealed/server.go`), espelhando o CPython:**

```go
raw := r.RequestURI
if raw == "" { // HTTP/2 requests do not carry RequestURI.
    raw = r.URL.RequestURI()
}
if strings.HasPrefix(raw, "//") {
    raw = "/" + strings.TrimLeft(raw, "/")
}
```

`strings` já está importado. Adicionar em `TestLegacyWireContract`:

```go
{"double slash is normalized", http.MethodGet, "//health", http.StatusOK, wantHealthBody},
```

e atualizar `CONTRACT.md` §1 (a frase sobre comparação crua) e §5.
Alternativa aceitável: **não** corrigir e registrar a divergência como
diferença #13 na tabela do §4 — decisão explícita do operador, por escrito.

### M-1 — Token opt-in cobre só `/v1/status`

O `forja-code.md` §10.3 regra 2 pede token obrigatório "fora de
`/healthz`/`/metrics`". No módulo, com `CLOUDIFF_SEALED_TOKEN` configurado,
`/health` e `/readyz` continuam abertos. O `CONTRACT.md` §3 documenta o
comportamento, mas não o enquadra como desvio da regra §10.3. Risco real ~0
(respostas são constantes, `secrets_exposed:false`); falta só a linha de
enquadramento.

### M-2 — `forja-code.md` §10.2 não lista `/health` nem `/metrics` no modo `sealed`

A linha do modo `sealed` em §10.2 pede só `/healthz`, `/readyz`, `/v1/status`;
a regra §10.3.7 exige `/metrics` para todas as roles. O módulo implementa o
**superconjunto** (`/health` legado + `/healthz` + `/readyz` + `/metrics` +
`/v1/status`), que é a leitura correta. A inconsistência é do documento, não do
código — vale corrigir §10.2 para não induzir o próximo agente a remover
`/health`.

### M-3 — `forja-rea.md` §10.2/§10.3 descrevem uma API de jobs que não existe

O REA propõe `POST /v1/jobs`, `GET/DELETE /v1/jobs/{id}` para todas as roles e
diz que o `sealed-target` "grava artefato selado" por stream de bytes. O código
de produção não tem `do_POST` além do 405 e não tem efeito nenhum. O módulo
segue o código — correto pelo ADR ("contrato equivalente ao agente atual"). O
REA deve ser lido como hipótese, não como especificação, para esta role.

### M-4 — Tabela de diferenças (§4) incompleta na normalização do estado

Faltam as linhas de `1e3`/`\/`/`NaN` medidas em §3.4. Sugestão: uma única linha
"normalização de escape e número — o Python decodifica/reencoda, o Go compacta"
com a nota de que o escritor real é Python (`ensure_ascii`), então o caso
realista é idêntico.

### M-5 — `/metrics`, `/healthz`, `/readyz` também exigem alvo exato

Como são rotas **aditivas** (não existiam no Python), não há contrato legado a
preservar: seria melhor comparar só o *path* e ignorar a query. Hoje
`/metrics?x=1` devolve 503. Um `params:` no scrape config do Prometheus
derrubaria o scrape silenciosamente. O `MIGRATION.md` §8.3 registra o risco,
mas o custo de eliminá-lo é menor que o de monitorá-lo.

### M-6 — `README.md` diz "1 thread"; Linux mostra 9

A medição de thread no Windows conta threads do processo; um binário Go em
Linux abre ~9 threads de runtime (`GOMAXPROCS` + sysmon + GC). Número correto
para o README: **9 threads** em idle no Linux.

### M-7 — Atribuição de porta divergente entre os dois documentos

`forja-rea.md` §5.4 deixa a porta do sealed-target como `?` e atribui a 18228 ao
socket de ingresso v2; `forja-code.md` §3 mapeia 18218 →
`cloudif-production-sealed-target` **[C][R]**. O oráculo resolve em favor de
18218 (`PORT=18218` é constante no código de produção, e é o default do Go).
Não é bloqueio; é ruído documental.

### Observações sem ação

- `User=cloudif-sealed` na unidade proposta exige que o `state.json` (hoje
  `root`) seja legível por esse usuário. O `MIGRATION.md` §4 já trata a
  alternativa (`User=root` + exceção registrada) — correto.
- A unidade de produção **não** tem `Requires=docker.service` (verificado:
  outras 9 unidades da família têm). O `MIGRATION.md` preserva essa
  propriedade, que é exatamente o que fez o serviço subir no boot quebrado de
  2026-12-13.
- A allowlist do drop-in `network.conf` (`localhost`, `10.62.91.2/32`,
  `10.62.91.3/32`, `172.23.0.0/16`) é reproduzida **exatamente** na unidade
  proposta. É o controle de acesso real — não há auth.

---

## 5. Smoke no Linux com o ELF real

O binário `linux/amd64` **foi executado** (WSL Ubuntu 24.04, kernel 6.18,
`/tmp/sealed-rc/sealed`, sha256 confere com o RC). Não é o host de produção, mas
é um kernel Linux real — vale como prova de execução, não como medição do host.

| Teste | Resultado |
|---|---|
| `GET /health` | 200, 157 bytes |
| `GET /v1/status` | 200, eco do `state.json` |
| `GET /nope`, `GET /health?probe=1` | 503 `production_target_sealed` |
| `GET /healthz` | 200 `{"ok":true,…,"live":true,"version":"0.1.0",…}` |
| `GET /readyz` (arquivo válido) | 200 `"state_source":"file"` |
| `GET /readyz` (arquivo corrompido) | 503 `"ready":false,"state_source":"fallback","error":"state_unreadable"` |
| `GET /v1/status` com estado corrompido | **200** com fallback (igual ao Python) |
| `GET /metrics` | 200, `text/plain; version=0.0.4` |
| `POST /v1/status` | 405 `effects_not_supported` |
| `PUT /health` | 501 `unsupported_method` |
| `SIGTERM` | loga `draining`/`stopped`, sai 0, porta fecha |
| Token opt-in ligado | sem header 401, token errado 401, token certo 200, `/health` 200, token não aparece em corpo |
| 400 requisições / 16 workers concorrentes | **400× 200**, `requests_total{route="status",code="200"} 400` |

Headers observados em `/health`:

```
HTTP/1.1 200 OK
Cache-Control: no-store
Content-Length: 157
Content-Type: application/json
X-Content-Type-Options: nosniff
Date: …
```

Sem `Server:` (diferença #2), HTTP/1.1 com keep-alive (diferença #1).

### 5.1 RSS Linux — lacuna do `MIGRATION.md` §8.5 fechada (parcialmente)

| Cenário | VmRSS |
|---|---:|
| idle, após 200 requisições | **8.932 kB** (8,7 MiB) |
| 400 requisições / 16 workers | **11.528 kB** (11,3 MiB) |
| threads (idle) | 9 |

Alvo do `forja-code.md` §10.4 para o modo `sealed`: **≤ 12 MB**. Baseline
Python medido no host: 19,9 MB. O alvo é **cumprido**, mas a margem sob carga é
de ~0,7 MB — apertada. `MemoryMax=32M` na unidade proposta dá folga para picos;
ainda assim, a medição precisa ser repetida **no host** (WSL não tem o mesmo
`systemd`, cgroup nem kernel), e é o único número do relatório que não pode ser
chamado de prova de produção.

---

## 6. Conformidade com ADR-0001 e com os documentos

| Critério do ADR-0001 | Status | Evidência |
|---|---|---|
| contrato e mensagens equivalentes | **cumprido** | §3.1–3.3; 18 casos, 13 idênticos byte a byte, 4 diferenças documentadas de método, 1 divergência nova (RC-1) |
| health/ready e métricas | **cumprido** | `/health` legado + `/healthz` + `/readyz` + `/metrics` (§5) |
| timeouts, retry, shutdown gracioso | **cumprido** | `ReadHeaderTimeout` 5 s, leitura/escrita 10 s, idle 60 s, drain 30 s testado (§5) |
| testes unitários e de contrato | **cumprido** | 24 testes, `-race`, 89,7% (§2) |
| comparação com o comportamento documentado | **cumprido** | §3 + §4 |
| cutover com rollback **testado** | **pendente** | exige host e janela; nunca executado |

Rotas aditivas — conferido se estão documentadas:

| Rota | `CONTRACT.md` §2 | `README.md` | `MIGRATION.md` | `forja-code` §10.2 |
|---|---|---|---|---|
| `GET /healthz` | sim | sim | sim (§8.2) | sim |
| `GET /readyz` | sim | sim | sim | sim |
| `GET /metrics` | sim | sim | sim | **não** (M-2) |

As três adições estão documentadas no módulo, com semântica, corpo e a ressalva
de que `/healthz` no Python respondia 503. Não há consumidor antigo quebrado
por elas; há um monitor que passa a ver 200 onde via 503 — registrado em
`MIGRATION.md` §8.2.

---

## 7. Veredito

> **Atualização (§11):** o RC-1 foi corrigido e a matriz refeita em 24/24 casos
> idênticos; cutover e rollback foram ensaiados na mesma porta. O bloqueio **de
> código** caiu. O que resta é a janela no host. Veredito vigente: §11.9.

**RC aprovado para a fase 2 (shadow). Cutover de produção: NÃO liberado ainda —
condicionado a RC-1.**

| Fase do `MIGRATION.md` §5 | Situação |
|---|---|
| 0 — contrato congelado | **pronta** |
| 1 — build reprodutível | **pronta** (sha256 fixo, rebuild byte-idêntico) |
| 2 — shadow no host (`127.0.0.1:18221`) | **liberada** |
| 3 — janela de produção | **bloqueada por RC-1** (ou por aceite formal e escrito da divergência) |
| 4 — observação 24 h | não iniciada |
| 5 — Python como rollback | não iniciada |

O que sustenta o veredito: o oráculo é cópia verbatim do código de produção
(hash igual), 13 dos 18 casos de fio são byte-idênticos, o fallback é
byte-idêntico inclusive em `created_at`, o build é reprodutível, não há
dependência externa, não há escrita, não há segredo, e o binário roda em Linux
real dentro do orçamento de memória com shutdown gracioso.

O que impede o verde cheio: uma divergência de contrato **não documentada** no
caminho de saúde (`//health` 200 → 503), que é justamente a rota que os
monitores usam, e que o próprio `CONTRACT.md` afirma estar coberta por
"comparação exata contra o request target cru". Custa três linhas de código e um
caso de teste.

### Ações antes da fase 3

1. **RC-1** — corrigir a normalização de `//` (ou registrar a diferença #13 por
   escrito, com o operador ciente de que `/health` muda de 200 para 503 nessa
   forma).
2. Re-rodar `go test ./...`, `-race`, e a matriz de §3.2 após a correção.
3. Fase 2 no host: `/health`, `/v1/status`, `/nope`, `/health?probe=1`, `POST`
   lado a lado nas duas portas, diff byte a byte (com o `state.json` real
   presente, que é determinístico).
4. Medir RSS no host (`systemctl show -p MemoryCurrent`) antes da janela.
5. Instalar a unidade **com** `IPAddressDeny=any` + allowlist. Sem isso a porta
   fica aberta na rede de gerência — é o risco operacional nº 1 do
   `MIGRATION.md` §8.4.

### Rollback

Trivial e já descrito (`MIGRATION.md` §6): não há migração de dados, o
`state.json` é read-only (`TestStoreNeverWrites`), e a unidade Python antiga
continua no lugar. O rollback ser "fácil" não substitui testá-lo — continua
como item aberto do ADR.

---

## 8. Como reproduzir

```bash
export GOCACHE=C:/Users/aluno/AppData/Local/hermes/cache/go-build
export GOTMPDIR=C:/Users/aluno/AppData/Local/hermes/cache/go-tmp
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/production-sealed-target

gofmt -l . ; go vet ./... ; go test ./... -count=1 ; go test -race ./... -count=1
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -tags netgo,osusergo \
  -ldflags "-s -w -buildid= -X cloudiff.local/agents/production-sealed-target/internal/sealed.Version=0.1.0" \
  -o /tmp/sealed ./cmd/cloudif-production-sealed-target
sha256sum /tmp/sealed        # becdf4e7…
python tools/equiv_check.py  # 7/7
```

Execução Linux real (ELF):

```bash
wsl -d Ubuntu-24.04 -- /tmp/sealed -addr 127.0.0.1:18218 -state-file /tmp/sealed-rc/state.json &
curl -s localhost:18218/health ; curl -s localhost:18218/v1/status ; curl -s localhost:18218/metrics
grep VmRSS /proc/<pid>/status
kill -TERM <pid>
```

Conferência do oráculo contra a produção:

```bash
cmp E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/\
production-sealed-target-current/cloudif-production-sealed-target.py \
testdata/legacy/cloudif-production-sealed-target.py && echo VERBATIM
```

---

## 9. O que **não** foi verificado

1. **RSS no host de produção** — medido em WSL (8,7 MiB idle / 11,3 MiB sob
   carga). Fecha a lacuna do `MIGRATION.md` §8.5 como *ordem de grandeza*, não
   como medição do host.
2. **cutover e rollback executados** — nenhuma escrita em `/opt`,
   `/srv`, `/var/lib/cloudif`; nenhum `systemctl`.
3. **`state.json` real de produção** — só o `state.example.json` e arquivos
   sintéticos; o esquema real não está versionado (risco já declarado em
   `MIGRATION.md` §8.1).
4. **Comportamento sob `IPAddressDeny`** — a allowlist é do systemd; não
   exercitada aqui.
5. **HTTP/2, TLS, socket activation** — fora de escopo (o serviço é HTTP/1.1
   em texto claro, como o original).
6. **Concorrência de longa duração / leak de goroutine** — só 400 requisições
   em 16 workers e um ciclo de shutdown; não houve soak.

---

## 10. Resumo em uma linha (do RC original, pré-correção)

Módulo de 19 linhas reproduzido fielmente: oráculo verbatim, build
reprodutível, 13/18 casos de fio byte-idênticos e o resto documentado; uma
divergência real e não documentada (`//health`) precisa de decisão antes da
janela de produção — **shadow liberado, produção condicionada**. Correção e
revalidação: §11.

---

## 11. Remediação do RC-1 e revalidação (pós-correção)

Esta seção substitui as §1–§10 onde houver divergência: elas foram escritas sobre
o RC **antes** da correção.

### 11.1 O que mudou

`internal/sealed/server.go`:

| Mudança | Efeito |
|---|---|
| `normalizeRequestTarget` | reproduz `if self.path.startswith('//'): self.path = '/' + self.path.lstrip('/')` do CPython, aplicada uma vez e antes do corte da query |
| `serveGET` em dois estágios | `/health` e `/v1/status` continuam com comparação **exata** do alvo; as aditivas (`/healthz`, `/readyz`, `/metrics`) casam pelo caminho |
| `requestPath` | corta a query sem decodificar `%XX` |
| `routeLabel` | `/metrics?x=1` passa a contar como `route="metrics"`, não `other` |

Três frentes, exatamente as pedidas pela §4: RC-1, M-4 (documentação) e M-5
(query nas aditivas). Nenhum corpo, header ou código de rota congelada mudou — a
matriz §11.2 prova.

### 11.2 Matriz de fio (24 casos, pós-correção)

Windows 11 / Python 3.11.15 × Go 1.26.3 **e** Linux / Python 3.12.3 × ELF
estático: mesmo resultado nas duas plataformas.

| Caso | Python | Go | Corpo | Veredito |
|---|---:|---:|---|---|
| `GET /health` | 200 | 200 | igual | idêntico |
| `GET /v1/status` | 200 | 200 | igual | idêntico |
| `GET /` | 503 | 503 | igual | idêntico |
| `GET /nope` | 503 | 503 | igual | idêntico |
| `GET /v1/deploy` | 503 | 503 | igual | idêntico |
| `GET /health/` | 503 | 503 | igual | idêntico |
| `GET /v1/status/` | 503 | 503 | igual | idêntico |
| `GET /health?probe=1` | 503 | 503 | igual | idêntico |
| `GET /v1/status?compact=1` | 503 | 503 | igual | idêntico |
| `GET /health#frag` | 503 | 503 | igual | idêntico |
| `GET /%68ealth` | 503 | 503 | igual | idêntico |
| `GET //health` | **200** | **200** | igual | **idêntico — RC-1 fechado** |
| `GET ///health` | **200** | **200** | igual | idêntico |
| `GET ////health` | **200** | **200** | igual | idêntico |
| `GET //v1/status` | **200** | **200** | igual | idêntico |
| `GET //health?probe=1` | 503 | 503 | igual | idêntico |
| `GET //nope` | 503 | 503 | igual | idêntico |
| `GET //` | 503 | 503 | igual | idêntico |
| `GET //health/` | 503 | 503 | igual | idêntico |
| `GET /health//` | 503 | 503 | igual | idêntico |
| `POST /v1/status` | 405 | 405 | igual | idêntico |
| `POST /health` | 405 | 405 | igual | idêntico |
| `POST /` | 405 | 405 | igual | idêntico |
| `POST //health` | 405 | 405 | igual | idêntico |
| `PUT`/`PATCH`/`DELETE`/`HEAD` | 501 | 501 | difere | código igual, corpo JSON — diferença #8 |
| `/healthz`, `/readyz`, `/metrics` (± query) | 503 | 200 | difere | aditivas, `CONTRACT.md` §2 |

**24/24 casos congelados byte-idênticos**, 4/4 métodos 501 com o mesmo código,
6/6 rotas aditivas como documentado (`tools/equiv_check.py`, exit 0).

### 11.3 Testes

| Item | Antes | Depois |
|---|---|---|
| Testes de topo | 24 | **27** |
| Cobertura (`internal/sealed`) | 89,7% | **90,2%** |
| `TestLegacyWireContract` | 11 casos | **17** |
| Regressão de `//` | — | `TestDoubleSlashTargetsMatchLegacy` (12 alvos, socket cru) |
| Aditivas | — | `TestAdditiveRoutesTolerateQuery` (4×200, 7×503), `TestAdditiveRouteLabelsCoverQueryTargets` |
| `go test -race ./...` | ok | ok |

A regressão usa **socket cru**: o teste não depende de o cliente HTTP repassar
`//health`. Medido à parte: o `http.Client` do Go repassa o alvo verbatim
(`//health`, `///health`, `//health?probe=1`), então os casos da tabela também são
reais, mas o socket cru fecha a porta a mudanças de biblioteca.

### 11.4 RSS Linux (retificado)

A §5.1 tinha **uma** amostra (11.528 kB). Repetido, o número varia com o número de
threads/GC — e a leitura do teto de 12 MB depende disso:

| Cenário | VmRSS |
|---|---|
| ocioso | 7.464–7.764 kB (7,3–7,6 MiB) |
| 200 requisições sequenciais | 8.532–8.800 kB |
| 400 req / 16 workers, default (28 CPUs visíveis) | 11.892 / 12.772 / 12.896 / 13.640 kB em quatro rajadas |
| idem, `GOMAXPROCS=2` | 10.916 kB |
| idem, `GOMAXPROCS=1` | 10.288 kB |
| 120 s após a rajada | não volta ao ocioso (11.892 → 12.204 kB no mesmo ciclo) |

Leitura: o pico é função de threads/GC (22–24 threads), não do roteamento — o
patch acrescentou ~8 KB de código. Com o teto lido como 12 MiB, passa; lido como
12 MB decimal, **estoura no default** e cabe com `GOMAXPROCS=2`. Por isso a
unidade versionada fixa `GOMAXPROCS=2`. Continua sendo WSL: o cgroup real do host
precisa confirmar (`MemoryCurrent`), e isso está no `CUTOVER.md` §3.2/§5.

### 11.5 Cutover e rollback

`tools/cutover_rehearsal.py` (novo) faz o swap na **mesma porta** — Python → Go →
Python — e re-mede 7 probes congelados e as 3 rotas aditivas a cada passo:

```
cutover: 7/7 frozen probes reproduced by Go
rollback: 7/7 frozen probes back to the baseline, 0 additive route(s) leaked
0 failure(s)
```

- Go pronto em **53 ms** no Linux (2.485 ms no Windows, custo de spawn).
- As aditivas aparecem no cutover (200) e **desaparecem** no rollback (503): é o
  Python antigo, comportamento esperado.
- `systemd-analyze verify` na unidade versionada (`deploy/cloudif-production-sealed-target.service`):
  sem erro de sintaxe/diretiva; só avisa do `ExecStart` inexistente antes da
  instalação e dos bits de permissão no mount `drvfs` do WSL.
- Não cobre `systemctl`, `IPAddressDeny`, cgroup nem o `state.json` real — isso é
  a janela, `CUTOVER.md` §4–§6.

### 11.6 Artefato revalidado

| Item | Valor |
|---|---|
| Fingerprint da árvore | `sha256:3fcf2f5f88331703a7210c6a59007fd8b64acb4507841776083d5d00967a48ed` |
| Binário `linux/amd64` | `sha256:ae71e61e90d9216479cd7cc176fd191604af67a1a9c374f097093fd759d9a3c3` |
| Tamanho | 6.172.798 bytes |
| Rebuild | dois `./build.sh` seguidos → mesmo sha256 |
| Oráculo | inalterado: `eaa9faec…d1c4a`, 19 linhas, 1.606 bytes |
| Dependências | nenhuma (`go.mod` sem `require`) |
| Código | 846 linhas `*.go` não-teste + 891 de teste |

O fingerprint passou a incluir `deploy/*.service` e `CUTOVER.md`:

```bash
find . -type f \( -name "*.go" -o -name "*.md" -o -name "*.mod" -o -name "*.sh" \
  -o -name "*.py" -o -name "*.json" -o -name "*.service" \) \
  -not -path "./dist/*" -not -name "VALIDATION.md" | sort | xargs sha256sum | sha256sum
# 3fcf2f5f…
```

### 11.7 Achados da §4: o que foi tratado

| Item | Situação |
|---|---|
| **RC-1** `//health` | **corrigido** com teste de regressão; `CONTRACT.md` §1 reescrito |
| **M-1** token cobre só `/v1/status` | **documentado** como desvio consciente da §10.3 (`CONTRACT.md` §3): respostas de `/health`/`/readyz` são constantes e sem segredo; mantê-las abertas preserva o liveness dos monitores |
| **M-2** `/health` e `/metrics` no modo `sealed` | documento de outro dono (`forja-code.md` §10.2) — o módulo já implementa o superconjunto; nada a mudar aqui |
| **M-3** API de jobs do REA | documento de outro dono — o módulo segue o oráculo, como o ADR manda |
| **M-4** normalização de escape/número | **documentado** como diferença #14 + nota das linhas 4/5/14 |
| **M-5** query nas rotas aditivas | **corrigido** (`CONTRACT.md` §2 e #13) |
| **M-6** "1 thread" | **corrigido** em `MIGRATION.md` §2 |
| **M-7** porta 18218 vs 18228 | ruído documental do `forja-rea.md`; oráculo e default do Go são 18218 |

### 11.8 O que continua aberto

1. execução no host (fases 3–5) — nenhum `systemctl` foi rodado;
2. RSS no cgroup real (`MemoryMax=32M`, `MemoryCurrent`);
3. `state.json` real de produção;
4. `IPAddressDeny=any` + allowlist sob o systemd do host;
5. soak > 24 h.

### 11.9 Veredito revisado

**RC aprovado. Shadow liberado (fase 2). Produção liberada para a janela do
`CUTOVER.md`** — não há mais bloqueio de código; falta operação (aprovação,
janela, medição no host).

| Fase (`MIGRATION.md` §5) | Situação |
|---|---|
| 0 — contrato congelado | pronta |
| 1 — build reprodutível | pronta (sha fixo, rebuild byte-idêntico) |
| 2 — shadow | **liberada** |
| 3 — janela de produção | **liberada** — runbook `CUTOVER.md` §4 |
| 4 — observação 24 h | não iniciada |
| 5 — Python como rollback | não iniciada (ensaio de processo feito) |

Em uma linha: a divergência que bloqueava sumiu, o contrato ficou mais bem medido
que antes (24 casos, duas plataformas), o teto de memória passou a depender de um
pin explícito na unidade, e cutover/rollback têm ensaio e runbook.
