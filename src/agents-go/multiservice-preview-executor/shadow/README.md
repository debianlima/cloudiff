# shadow — equivalência Go × Python (multiservice-preview-executor)

Harness diferencial que roda o binário Go **e** o executor Python de referência,
sem modificá-lo, contra a mesma matriz de casos, cada um com seu próprio Docker
falso em processo. Compara status HTTP, headers, corpo JSON normalizado e o
**estado Docker resultante** (nomes, labels, rede interna, hardening, binding de
loopback, aliases).

Não usa daemon Docker, imagem, registry, rede externa ou segredo. Tudo escuta em
`127.0.0.1` efêmero.

## Como rodar

```bash
cd agents/multiservice-preview-executor/shadow
export GOCACHE=... GOTMPDIR=...       # se o cache padrão estiver em disco cheio
python shadow.py                      # ~5 min nesta máquina (spawn é caro)
echo $?                               # 0 = gate verde
```

Saída: `out/report.md` (tabela por caso), `out/report.json` (detalhe), `out/run.log`,
`out/work/` (estado e logs dos dois executores). Exit code `2` quando há
`MISMATCH` ou `CONTRACT-FAIL`.

Smoke do gate (não substitui o shadow, roda em segundos):

```bash
python smoke_strict.py     # SMOKE OK
```

A referência Python é localizada por `CLOUDIF_PREVIEW_REFERENCE` (default:
`E:/pgh-work/repos/cloudiff-work/components/runtime/current-apps/multiservice-preview-executor-current/cloudif-multiservice-preview-executor.py`).

## Peças

| Caminho | Papel |
|---|---|
| `engine/main.go` | Docker falso: subconjunto da Engine API que o cliente Go usa (`_ping`, `images/*/json`, `networks/*`, `containers/*`) + `/__cli` para o caminho CLI do Python + `/__state`, `/__seed`, `/__kill`, `/__fail`. Containers são servidores HTTP em processo (`/`, `/echo`, `/big`, `/redirect`, `/cookie`). |
| `dockercli/main.go` | `docker.exe` de mentira: encaminha `argv` para `/__cli` do engine. É o que permite rodar o Python **sem patch**. |
| `shadow.py` | Matriz de 67 casos, hooks (matar container, forçar falha do Engine, fast-forward de TTL), normalização e diff. |
| `smoke_strict.py` | Smoke do gate de cutover no binário real: `STRICT=1` recusa extensão do `u47` (422) sem efeito; modo default aceita e incrementa o contador. |
| `inspect.py`, `states.py` | Depuração: um caso do relatório / estado persistido dos dois executores. |

O módulo é separado (`shadow/go.mod`) para não entrar no `go vet ./...` nem no
build do binário de produção.

## Vereditos

| Veredito | Significado |
|---|---|
| `MATCH` | Go e Python idênticos (após normalizar timestamps). |
| `DECLARED-DIFF` | diferença prevista no `CONTRACT.md` §9 — não falha o gate, mas é impressa. |
| `DECLARED-NO-DIFF` | a diferença declarada não reproduziu nesta rodada (aviso, não falha). |
| `GO-ONLY` | o legado falha no cliente (ex.: reset por corpo > 2 MiB não drenado); o Go é verificado só contra a expectativa de contrato. |
| `CONTRACT-FAIL` | o Go não cumpriu a expectativa fixada no caso (status/código/campo/header). |
| `MISMATCH` | diferença não declarada contra o Python. |

## O que a matriz cobre

- protocolo: `/health` sem auth, 401 sem Bearer, 404 de rota, método não suportado;
- criação: 1 serviço, 2 serviços/3 rotas com `stripPrefix`, 16 serviços (teto),
  17/0 serviços, strings numéricas, defaults legados;
- validação completa: IDs, digests, TTL 299/300/7200/7201, revisão 0, serviço
  duplicado, porta 1023/65536/fracionária, healthcheck inválido, rotas sem `/`,
  duplicadas, `//`, serviço inexistente, corpo não-objeto, JSON inválido, corpo
  vazio e > 2 MiB;
- prova de imagem: label divergente, usuário root, imagem inexistente;
- idempotência (replay e conflito de plano) e conflito após reconciliação;
- proxy: query, strip, maior prefixo, corpo POST, `HEAD`, filtro de
  `cookie`/`authorization`/headers de cliente, `X-Forwarded-Prefix`, `Set-Cookie`
  removido, `Cache-Control` preservado, 3xx repassado, resposta > 2 MiB, 410 após TTL;
- reconciliação: container morto → `failed`/`preview_container_missing`; terminal
  persistido; delete de preview falho; delete duas vezes;
- TTL: fast-forward de `expires_at` (SQLite no Python, `previews.json` + restart no
  Go) → proxy 410 e linha terminal;
- falha do Engine no `run` → `502 docker_operation_failed`.

## Limites conhecidos do harness

- Os containers são servidores HTTP em processo: não há namespace, cgroup ou
  imagem real. Isolamento é verificado **no pedido** ao Engine (flags e payload),
  não no kernel.
- Spawn de processo nesta máquina custa ~3–5 s, então o caminho CLI do Python
  domina o tempo de execução; o timeout do cliente é 600 s.
- `status-expired` é sensível a corrida: o `expire_loop` do Python (10 s fixos)
  pode remover o preview antes do proxy e gravar o erro de reconciliação na linha
  terminal; por isso o caso é declarado §9.4 e pode sair como `DECLARED-NO-DIFF`.
- Os dois executores usam `preview_id` iguais em **engines separados**; rodar os
  dois contra o mesmo Docker real duplicaria os efeitos.
