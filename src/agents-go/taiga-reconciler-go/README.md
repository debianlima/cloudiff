# taiga-reconciler (Go)

Porte fiel do serviço Python **`cloudif-taiga-reconciler` v0.4.1** (329 linhas)
para Go, sem deploy e sem tocar em produção. O Python original foi mantido no
lugar; este diretório é apenas o candidato Go, testado localmente contra o
baseline Python.

- Fonte Python local analisada:
  `C:/Users/aluno/AppData/Local/hermes/cache/scratch/taiga-reconciler.py`
  (329 linhas, SHA-256 `657d675b214bc1133111a826441e72ef0c1075d3077a46f766868e46adcb26fb`).
- Fonte original em produção (referência, não alterada):
  `/srv/cloudif/app-pointers/taiga-reconciler-current/cloudif-taiga-reconciler.py`
  no host deploy-20.
- Módulo Go: `cloudiff.local/agents/taiga-reconciler` — só biblioteca padrão.

## 1. Pré-estudo do protocolo (as-is)

### 1.1 Visão geral

O Python é um servidor `ThreadingHTTPServer` (`protocol_version` HTTP/1.0) que:

1. valida o corpo JSON e normaliza os campos em Python puro;
2. executa um script Django embutido **dentro do container do taiga-back** via
   `docker exec -i <container> /opt/venv/bin/python /taiga-back/manage.py shell -c <script>`;
3. lê a **última linha** do stdout que, após `strip()`, começa com `{`;
4. devolve esse JSON compacto (`ensure_ascii=False, separators=(',',':')`) com o
   status HTTP mapeado.

```
cliente ──HTTP──> auth Bearer (hmac.compare_digest)
                    │
                    ├─ validação/normalização (slug, membros, email, subject…)
                    ├─ docker exec -i <container> ... manage.py shell -c <script>  (stdin JSON)
                    ├─ última linha "{...}" do stdout  -> json.loads
                    └─ resposta JSON + status (200/400/401/404/413/502)
```

### 1.2 Configuração (variáveis de ambiente)

| Variável | Default | Uso |
|---|---|---|
| `TAIGA_RECONCILER_HOST` | `10.62.91.5` | bind |
| `TAIGA_RECONCILER_PORT` | `19010` | porta (inteiro) |
| `TAIGA_RECONCILER_TOKEN` | — | token Bearer; vazio → sai com `TAIGA_RECONCILER_TOKEN missing` (exit 1) |
| `TAIGA_BACK_CONTAINER` | `taiga-current-taiga-back-1` | container alvo do `docker exec` |

`os.environ.get` do Python: variável **definida como string vazia** continua
vazia (não cai no default). O Go reproduz isso com `os.LookupEnv`.

Variáveis **aditivas** do porte Go (não existem no Python; defaults iguais aos
valores fixos do original): `TAIGA_RECONCILER_DOCKER` (`docker`),
`TAIGA_RECONCILER_RECONCILE_TIMEOUT` (`120s`), `TAIGA_RECONCILER_GRANT_TIMEOUT`
(`60s`), `TAIGA_RECONCILER_DELETE_TIMEOUT` (`120s`),
`TAIGA_RECONCILER_SUMMARY_TIMEOUT` (`120s`),
`TAIGA_RECONCILER_SHUTDOWN_TIMEOUT` (`10s`).

### 1.3 Rotas, limites e status

Padrão de slug (linha 9): `^[a-z0-9][a-z0-9-]{0,62}$`.
Usuário/subject (linhas 112, 169, 269): `[A-Za-z0-9_.@-]{1,150}` (fullmatch).
Todas as rotas protegidas exigem `Authorization: Bearer <TOKEN>` exato; a
checagem vem **antes** do roteamento (rota desconhecida sem token → 401; com
token → 404). `GET /health` é a única sem auth e ignora a query string.

| Método | Rota | Auth | Corpo | Timeout Django | Sucesso | Erros |
|---|---|---|---|---|---|---|
| GET | `/health` | não | — | — | 200 `{"ok":true,"service":"cloudif-taiga-reconciler","version":"0.4.1"}` | — |
| GET | `/v1/projects/{slug}/summary` | sim | — | 120s | 200 JSON do script | 502 qualquer `ok` falso (inclui `invalid_slug`, `invalid_subject`, `invalid_django_response`, `invalid_json_response`, `django_summary_failed`); 404 `project_not_found` |
| POST | `/v1/projects/{slug}/access/grant` | sim | 1..8192 bytes | 60s | 200 JSON do script | 413 `invalid_size`; 400 `invalid_json`; 400 `invalid_slug`/`invalid_payload`/`invalid_username`/`invalid_email`/`email_required`; 404 `project_not_found`; 502 resto (inclui `django_grant_failed`) |
| POST | `/v1/projects/{slug}/delete` | sim | 1..4096 bytes | 120s | 200 JSON do script | 413 `invalid_size`; 400 `invalid_json`; 400 `invalid_confirmation`; 502 resto (inclui `project_not_found` e `django_delete_failed`) |
| POST | `/v1/projects/{slug}/reconcile` | sim | 1..200000 bytes | 120s | 200 JSON do script | 413 `invalid_size`; 400 `invalid_json`; 502 resto (inclui `invalid_slug`, `invalid_payload`, `invalid_members`, `invalid_django_response`, `invalid_json_response`, `django_reconcile_failed`) |
| outro | qualquer | não | — | — | — | 501 do `BaseHTTPRequestHandler` (HTML `Unsupported method`) |

Observações de fio:

- `Content-Length` ausente/0/negativo → `n<1` → 413 `invalid_size` (no Python,
  requisição chunked não tem `Content-Length` e também cai em 413). O Go usa
  `r.ContentLength` justamente para preservar isso.
- `json.loads` falhou → 400 `invalid_json` (o handler lê `n` bytes do corpo).
- Query do summary: `urllib.parse.parse_qs` com `keep_blank_values=False` e
  separador `&` (Python 3.10+); valores repetidos → primeiro; `+` vira espaço;
  escapes `%XX` inválidos ficam literais; `subject`/`include_members` vazios são
  descartados. `include_members` é verdadeiro só para `1`, `true`, `yes`
  (case-insensitive, sem trim).
- `POST /v1/projects/{slug}/reconcile` força `payload["slug"] = <slug da URL>`
  antes de chamar `reconcile(payload)`.
- `POST /v1/projects/{slug}/delete` exige `confirm_slug` exatamente igual ao
  slug da URL.
- Respostas JSON: compactas, UTF-8 sem escapar `<`, `>`, `&`; `Content-Type:
  application/json`; `Server: cloudif-taiga-reconciler/0.4.1` (o Python acrescenta
  ` Python/<versão>`).

### 1.4 Normalização e validação (Python → Go)

- `reconcile(payload)`:
  - `payload` não-dict → `invalid_payload` (no handler HTTP o Python quebra em
    `payload['slug']=slug` antes disso — ver §6).
  - `slug = str(payload.get('slug') or '')` e fullmatch do padrão.
  - `desired_members = payload.get('desired_members') or []`: pela semântica
    `or` do Python, `null`, `""`, `0`, `false`, `{}` e `[]` viram lista vazia;
    qualquer outro não-lista ou lista com mais de 500 itens → `invalid_members`.
  - `name = str(payload.get('name') or slug)[:200]`,
    `description = str(payload.get('description') or '')[:2000]`,
    `owner = str(payload.get('owner') or '')[:150]` (cortes em **code points**).
  - Para cada membro que for dict: `username = str(username or '').strip().lower()`
    (precisa passar no regex); `email = str(email or '')[:320].lower()` (corte
    antes do lower, **sem strip**); `full_name = str(full_name or username)[:200]`;
    `is_owner = bool(...)` no sentido Python (string `"false"` é verdadeira).
- `grant_access(slug, payload)`:
  - `username = str(username or '').strip().lower()` + regex;
  - `email = str(email or '').strip().lower()`; se não vazio, `len(email)>320`
    (code points) ou sem `@` → `invalid_email`;
  - `full_name = str(full_name or username).strip()[:200]`.
- `delete_project(slug)`: só valida o slug.
- `project_summary(slug, subject, include_members)`:
  - `subject = str(subject or '').strip().lower()`; se não vazio precisa passar
    no regex de usuário, senão `invalid_subject`.
  - `include_members = bool(include_members)`.
- Reaproveitamento obrigatório de `py.Truthy`, `py.Or`, `py.Str`, `py.Runes`,
  `py.Lower`, `py.Strip` para manter a semântica nos casos de borda (o teste
  golden cobre `desired_members` como `{}`, `""`, `0`, `null`, nomes/descrições
  não-string, truncamento com `é`/`😀`, membros inválidos etc.).

### 1.5 Protocolo com o Django

Argv idêntico (linhas 114, 172, 199, 271):

```
docker exec -i <TAIGA_BACK_CONTAINER> /opt/venv/bin/python \
  /taiga-back/manage.py shell -c <SCRIPT>
```

Os quatro scripts foram extraídos **byte a byte** do Python para
`internal/django/scripts/*.py` e embarcados com `go:embed`; o teste
`TestScriptsMatchPythonSHA256` confere os hashes:

| Operação | Arquivo | SHA-256 (idêntico ao constante Python) |
|---|---|---|
| `reconcile` | `reconcile.py` (DJANGO) | `fa8a75d888a9ee9735d9d960acd79a62388a4dbf652d94536a195ec3be205c75` |
| `grant` | `grant_access.py` (DJANGO_GRANT_ACCESS) | `97d956df757ddd8b976ae06e2bd177b3d9b941c35d929460d7dd59506e578e47` |
| `delete` | `delete_project.py` (DJANGO_DELETE) | `f2a7f870bf7e3d3021e9b3732a1f5124077d3c13264d143b4c3ad4563cf53640` |
| `summary` | `project_summary.py` (DJANGO_SUMMARY) | `bf83a3e1e022dfbc99020691fdf68c1a22b4a15ac0bf693e29745b84fe9a8f67` |

O que cada script faz (inalterado):

- **reconcile**: cria/atualiza `User` por username (email `@pending.cloudif.invalid`
  quando vazio/colisão; senha inutilizável), cria `Project` com template
  `scrum` se não existir, garante papel `cloudiff-member` clonando permissões do
  primeiro papel computable, usa `product-owner` para o owner, cria/atualiza
  `Membership` por `user_id` (role/admin), remove memberships fora do desejado;
  devolve `status` (`ready`/`waiting_identity`), `created_users`, `added`,
  `removed`, `kept`, `pending_identity`, `desired_count`, etc.
- **grant_access**: busca projeto, cria/atualiza usuário e membership admin com
  papel `product-owner`.
- **delete_project**: apaga o projeto (cascata) e conta memberships; nunca apaga
  usuários globais (`global_users_deleted: 0`).
- **project_summary**: contagens de tasks/user stories/milestones/members,
  métricas por usuário (`subject`/`include_members`), timeline das últimas 100
  entradas de histórico não ocultas.

**stdin** é `json.dumps(safe)` com os defaults do Python:
`ensure_ascii=True`, `separators=(', ', ': ')`, ordem de inserção do dict. O
pacote `internal/py` reproduz isso byte a byte (inclusive escapes
`\uXXXX`/pares substitutos), o que também torna o stdin 100% ASCII e imune a
locale do container. O teste `TestPythonGolden` compara o stdin exato em 51
vetores gerados do Python.

**stdout**: `splitlines()` do Python; seleciona as linhas cujo `strip()` começa
com `{`; usa a **última**; `json.loads` estrito (um único valor, sem lixo após).
Sem linha `{` → `invalid_django_response`; JSON inválido → `invalid_json_response`.
`returncode != 0` → `{ok:false,error:"django_<op>_failed",error_type:"subprocess",returncode:<rc>}`.

Respostas de erro do Python no subprocesso (mesmas chaves/ordem semântica):
`invalid_payload`, `invalid_slug`, `invalid_members`,
`invalid_username`, `invalid_email`, `invalid_subject`,
`invalid_django_response`, `invalid_json_response`,
`django_reconcile_failed`, `django_grant_failed`, `django_delete_failed`,
`django_summary_failed`.

## 2. Layout do projeto Go

```
main.go                              wiring: config, DockerRunner, service, http.Server, shutdown
go.mod                               módulo cloudiff.local/agents/taiga-reconciler (stdlib only)
internal/config/                     env legado + overrides aditivos, validação
internal/py/                         semântica Python: Truthy/Or/Str/Runes/Lower/Strip,
                                     json.dumps (ensure_ascii, separadores default), SplitLines,
                                     DecodeJSON estrito, MarshalCompactNoEscape
internal/django/scripts/*.py         os 4 scripts Django embarcados (byte-idênticos)
internal/django/scripts.go           go:embed + mapa operação → script
internal/django/runner.go            DockerRunner (argv, stdin, timeouts, exit code)
internal/django/parse.go             extração da última linha "{" e parse
internal/reconciler/service.go       regras de negócio dos 4 endpoints
internal/httpapi/handler.go          rotas, auth, limites, status, query parse_qs, JSON
internal/httpapi/testdata/contract-golden.json  40 requisições gravadas do baseline Python
internal/reconciler/testdata/python-golden.json 51 vetores de stdin/resultado do Python
tools/dockerstub/                    stub de `docker` para testes/benchmark (sem Docker/Taiga)
scripts/generate_python_golden.py    regera os 51 vetores a partir do Python
scripts/generate_contract_golden.py  sobe o Python + stub e grava os 40 casos HTTP
scripts/bench_vs_python.py           benchmark HTTP Go vs Python (stub, mesma carga)
bench/results.json                   resultado real do último benchmark
```

Testes: `internal/config/config_test.go`, `internal/py/py_test.go`,
`internal/django/{scripts,parse,runner}_test.go`,
`internal/reconciler/golden_test.go`,
`internal/httpapi/{handler,contract}_test.go`.

## 3. Build, testes e verificação (executados nesta máquina)

Ambiente: Windows 11, `go1.26.3 windows/amd64`, Python 3.11.15, sem daemon
Docker ativo (por isso o `dockerstub`).

```bash
cd C:/Users/aluno/pgh-work/cloudiff-go/agents/taiga-reconciler-go

gofmt -l .                        # sem saída
go vet ./...                      # sem erros
go build ./...                    # ok
go test -count=1 ./...            # ok (config, django, httpapi, py, reconciler)
go build -trimpath -o bin/taiga-reconciler.exe .
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -o bin/taiga-reconciler-linux-amd64 .
```

Cobertura de paridade executada:

- `TestPythonGolden` — 51 vetores do Python (validator, stdin exato, argv,
  timeouts 120/60/120/120, códigos de erro, parsing de stdout).
- `TestScriptsMatchPythonSHA256` — 4 scripts idênticos ao Python.
- `TestContractGoldenReplay` — 40 requisições HTTP gravadas do baseline Python
  (`scripts/generate_contract_golden.py`) reexecutadas contra a cadeia Go
  completa (handler + HTTP + reconciler + DockerRunner + dockerstub): status e
  JSON idênticos em todos os casos.
- `TestDockerRunnerInvokesDockerWithExactArgv` — argv real `exec -i <container>
  /opt/venv/bin/python /taiga-back/manage.py shell -c <script>`, stdin e output.
- `TestDockerRunnerNonZeroExitIsResult`, `TestDockerRunnerTimeout`,
  `TestDockerRunnerStartFailureAndUnknownOp` — falhas de subprocesso.
- `TestHealthNoAuthAndHeaders`, `TestAuthBeforeRouting`,
  `TestMethodsOtherThanGetPostReturn501`, `TestSummaryQueryParsing`,
  `TestGrantEndpoint`, `TestDeleteEndpoint`, `TestReconcileEndpoint`,
  `TestPathRegexParity`, `TestParseQueryMatchesPython`,
  `TestReadBodyShortContentLength`, `TestLoadDefaults`, `TestLoadOverrides`,
  `TestLoadTokenRequired`, `TestLoadRejectsBadValues`.
- Smoke do binário real `bin/taiga-reconciler.exe`: sem token →
  `TAIGA_RECONCILER_TOKEN missing` exit 1; `GET /health` 200; `reconcile` 200;
  `summary` 200; token errado 401.

## 4. Benchmark Go vs baseline Python

Método (`scripts/bench_vs_python.py`): sobe o Python original e o binário Go em
portas loopback distintas, ambos com o mesmo `tools/dockerstub` como `docker`
(não há daemon Docker nem Taiga nesta máquina), 200 requisições por cenário,
concorrência 8, 10 de warmup, **uma conexão TCP nova por requisição** com
`Connection: close` (o Python é HTTP/1.0 e fecha a cada resposta). Resultado
salvo em `bench/results.json` (Windows 11, Go 1.26.3, Python 3.11.15).

| Cenário | RPS Python | RPS Go | RPS Go/Python | p50 Python | p50 Go | p95 Python | p95 Go | erros |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `GET /health` | 323.7 | 1874.3 | 5.79x | 3.28 ms | 3.18 ms | 15.99 ms | 4.41 ms | 0/0 |
| `GET summary` sem auth (401) | 316.4 | 1633.9 | 5.16x | 2.07 ms | 3.01 ms | 21.92 ms | 4.80 ms | 0/0 |
| `GET summary` (subprocesso) | 240.8 | 300.6 | 1.25x | 29.83 ms | 22.82 ms | 47.99 ms | 39.87 ms | 0/0 |
| `POST grant` (subprocesso) | 229.5 | 327.4 | 1.43x | 29.77 ms | 22.77 ms | 52.20 ms | 30.43 ms | 0/0 |
| `POST delete` (subprocesso) | 226.9 | 304.5 | 1.34x | 29.88 ms | 22.49 ms | 59.00 ms | 38.51 ms | 0/0 |
| `POST reconcile` (subprocesso) | 231.7 | 297.8 | 1.29x | 28.73 ms | 23.06 ms | 47.47 ms | 38.51 ms | 0/0 |

Leitura: a camada HTTP/auth/validação do Go é ~5x mais rápida; nos endpoints
com `docker exec` o custo dominante é o spawn do processo `docker` (stub), e o
Go ainda fica ~1,25–1,43x em RPS e ~1,2–1,7x melhor em p95. Em produção o custo
real será dominado pelo Django dentro do taiga-back, então a diferença de
latência do endpoint tende a ser ainda menor; o ganho garantido está em
HTTP/validação e no menor p95 sob concorrência. Números variam entre execuções
no Windows (houve uma execução com p95 de health/disparidades por agendamento);
`bench/results.json` guarda a execução reportada com timestamp.

## 5. Checklist de paridade

- [x] 4 scripts Django copiados byte a byte e embarcados (`go:embed`), SHA-256
      conferido contra o Python.
- [x] 4 endpoints + `/health`, mesmos regexes de slug/rota e mesmos limites de
      corpo (8192 / 4096 / 200000).
- [x] Auth Bearer com comparação de tempo constante, fail-closed para token
      vazio, auth antes do roteamento, `/health` isento e ignorando query.
- [x] `parse_qs` (keep_blank_values=False, `&`, prioridade do primeiro valor,
      `+`, `%XX` inválido, `include_members` em `1/true/yes`).
- [x] Semântica `or`/truthiness do Python (inclusive `desired_members` como
      `{}`, `""`, `0`, `null`), cortes em code points e regra de email.
- [x] `stdin` `json.dumps` idêntico (ASCII escapado, ordem de inserção,
      separadores default) — 51 vetores golden.
- [x] argv, timeouts (120/60/120/120) e tratamento de `returncode != 0`,
      timeout e falha de spawn.
- [x] Extração da última linha `{` do stdout e `invalid_django_response` /
      `invalid_json_response`.
- [x] Mapeamento de status por endpoint (200/400/401/404/413/502; 501 para
      métodos não suportados).
- [x] Replay HTTP de 40 casos gravados do baseline Python: 0 divergências de
      status/JSON.
- [x] Binário Windows e build Linux estático `CGO_ENABLED=0` verificados.
- [x] Benchmark Go vs Python executado e salvo.
- [ ] Teste contra um `taiga-back` real (Django + PostgreSQL): não executado
      aqui (sem daemon Docker/Taiga nesta máquina; nenhum acesso ou alteração
      de produção). Pré-requisito antes de qualquer cutover.
- [ ] Deploy, unit systemd, troca de ponteiro/porta e aposentadoria do Python:
      **fora do escopo**, nada foi alterado em produção.

## 6. Lacunas de paridade e divergências declaradas

1. **Payload JSON não-objeto em `reconcile`/`delete`**: o Python quebra com
   `TypeError`/`AttributeError` antes de responder (fecha a conexão sem HTTP);
   o Go responde 502 `invalid_payload` (reconcile) ou 400
   `invalid_confirmation` (delete). Em `grant` ambos respondem 400
   `invalid_payload`.
2. **Timeout do subprocesso** (120s/60s): o Python deixa `subprocess.TimeoutExpired`
   escapar e fecha a conexão sem resposta; o Go responde 502 com
   `error_type:"timeout"` (e o respectivo `django_*_failed`).
3. **Falha ao iniciar o `docker`** (binário inexistente): o Python fecha a
   conexão com `FileNotFoundError`; o Go responde 502 com
   `error_type:"subprocess","returncode":-1`.
4. **Métodos HTTP diferentes de GET/POST**: status 501 é igual, mas o Python
   envia HTML (`text/html;charset=utf-8`, página padrão do
   `BaseHTTPRequestHandler`) e o Go envia JSON
   `{"ok":false,"error":"not_implemented"}`. `Content-Type` difere.
5. **Protocolo/headers**: Python fala HTTP/1.0 e fecha a conexão; Go fala
   HTTP/1.1 (com `Connection: close` suportado) e aceita keep-alive. O header
   `Server` do Python é `cloudif-taiga-reconciler/0.4.1 Python/<versão>`; o Go
   envia `cloudif-taiga-reconciler/0.4.1`. `Date` é automático nos dois.
6. **Ordem de chaves no JSON de resposta**: o Python preserva a ordem de
   inserção dos dicts; o Go serializa `map[string]any` em ordem alfabética de
   chave. O JSON é semanticamente idêntico (os testes comparam valores
   parseados). O Go também escapa U+2028/U+2029 como `\u2028`/`\u2029`; o
   Python com `ensure_ascii=False` emite os caracteres crus.
7. **Aceitação de JSON exótico**: `json.loads` aceita `NaN`/`Infinity` e
   surrogates isolados; `encoding/json` do Go rejeita NaN/Infinity
   (`invalid_json`) e troca surrogate inválido por U+FFFD. Coerção
   `str()` de listas/dicts em campos como `name` usa repr Python (ordem de
   inserção, aspas simples); o `py.Str` do Go aproxima com ordem de chaves
   ordenada. Strings, bools, inteiros e floats usuais (incluindo `1e2` →
   `100.0`) foram verificados contra o Python.
8. **Unicode case mapping**: `str.lower()` do Python usa mapeamento completo
   (ex.: U+0130 → `i\u0307`, sigma final grego); `strings.ToLower` do Go usa
   mapeamento simples. Para slugs/usuários/emails ASCII (o caso real e o único
   aceito pelos regexes) não há diferença. `strip` usa `TrimSpace` (conjunto
   Unicode ligeiramente diferente do `isspace` do Python em controles raros).
9. **Content-Length malformado** (não-inteiro/duplicado inválido): o
   `net/http` rejeita a requisição com 400 antes do handler; o Python levanta
   exceção no `int(...)` e fecha a conexão. Corpo curto com prefixo JSON
   válido é parseado nos dois; chunked sem Content-Length → 413 `invalid_size`
   nos dois.
10. **Configuração**: o Go aceita variáveis aditivas de timeout/binário
    (defaults idênticos) e rejeita `TAIGA_RECONCILER_PORT` fora do formato
    `strconv.Atoi` (o Python `int()` aceita `_` e `+`); mensagem de token
    ausente e exit 1 são iguais.
11. **Logs/shutdown**: o Python não loga nada e morre com SIGTERM; o Go loga
    início/shutdown em stderr (sem corpo de requisição nem token) e faz
    shutdown gracioso com `TAIGA_RECONCILER_SHUTDOWN_TIMEOUT` (default 10s).
    O `ReadHeaderTimeout` de 10s e `IdleTimeout` de 60s são endurecimentos
    aditivos; não há `WriteTimeout` para não cortar chamadas Django de até 120s.
12. **Dependência real**: o porte não reimplementa Django/PostgreSQL; o
    comportamento de criação/alteração de usuários, papéis, memberships,
    projetos e histórico continua 100% nos scripts embutidos, executados no
    container. Sem um `taiga-back` real não foi possível validar efeitos
    colaterais nem tempo de resposta do Django.

## 7. Próximos passos (gate antes de qualquer cutover)

1. Subir o binário Go em staging com `TAIGA_BACK_CONTAINER` apontando para um
   taiga-back de homologação e rodar os mesmos 40 casos + cenários de escrita
   (criar/atualizar membership, remover membro, criar projeto, apagar projeto)
   comparando respostas e efeitos no banco descartável.
2. Comparar em modo shadow (mesmas entradas no Python e no Go) sem trocar a
   porta de produção; validar que respostas e efeitos coincidem.
3. Só então preparar unit systemd, env file 0600, checagem de porta
   (`ss -ltnp`), arquivamento do Python em backup separado e troca autorizada —
   nada disso foi feito aqui.

## 8. Referências

- `C:/Users/aluno/AppData/Local/hermes/cache/scratch/taiga-reconciler.py`
- `/srv/cloudif/app-pointers/taiga-reconciler-current/cloudif-taiga-reconciler.py`
  (deploy-20, não acessado/alterado)
- `scripts/generate_python_golden.py`, `scripts/generate_contract_golden.py`,
  `scripts/bench_vs_python.py`
- `bench/results.json`, `internal/httpapi/testdata/contract-golden.json`,
  `internal/reconciler/testdata/python-golden.json`
