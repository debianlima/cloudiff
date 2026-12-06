# Autorização por grupos dos MCPs de shell

Este capítulo documenta os **MCPs de shell por projeto** publicados em `/ad2/mcp` e `/pelego/mcp`, o serviço `mcp-shell` que os executa e o modelo de autorização por grupos do Authentik. Ele complementa o capítulo [Acesso externo, Git, PostgreSQL, Supabase, MCP e OAuth](13-ACESSO-EXTERNO.md), que descreve o gateway MCP do control plane em `/cloudiff/mcp`.

> **São dois serviços diferentes.** O gateway do control plane (`/cloudiff/mcp`) expõe as ferramentas de projeto do Portal. Os endpoints `/ad2/mcp` e `/pelego/mcp` expõem o `mcp-shell`, com `run_shell`, `list_files` e `read_file`. Não trate um como substituto do outro.

## Endpoints e serviço

| Projeto | URL pública | Serviço interno | Grupo Autorizado |
|---|---|---|---|
| AD2 | `https://cloudiff.duckdns.org/ad2/mcp` | `mcp-shell` em `10.68.128.253:9443` | `CloudIFF-AD2-MCP` |
| Pelego | `https://cloudiff.duckdns.org/pelego/mcp` | `mcp-shell` em `10.68.128.252:9443` | `CloudIFF-Pelego-MCP` |

O `mcp-shell` é uma unidade systemd (`mcp-shell`) em cada host de projeto. A porta `9443` é interna: o Nginx Proxy Manager (NPM) em `cloudiff.duckdns.org` remove o prefixo `/ad2/` ou `/pelego/` e encaminha para o respectivo `:9443` com TLS. Não publique `9443` diretamente na internet.

O caminho público é reescrito pelo proxy. Exemplo do vhost do NPM:

```nginx
location /ad2/ {
    rewrite ^/ad2/(.*)$ /$1 break;
    proxy_pass https://10.68.128.253:9443;
    proxy_ssl_verify off;
}
```

O mesmo bloco existe para `/pelego/` apontando para `10.68.128.252:9443`.

## Ferramentas expostas

| Ferramenta | Efeito | Quem pode executar |
|---|---|---|
| `run_shell` | Executa um comando shell no host do MCP com os privilégios do serviço (`root`). | **Somente** `CloudIFF-Admin-MCP`. |
| `list_files` | Lista arquivos e diretórios no host do MCP. | Grupo do projeto **ou** `CloudIFF-Admin-MCP`. |
| `read_file` | Lê um arquivo no host do MCP. | Grupo do projeto **ou** `CloudIFF-Admin-MCP`. |

`run_shell` é a ferramenta de maior risco: ela não é apenas leitura e roda como `root`. A autorização por grupo é a barreira primária; não a trate como equivalente a uma aprovação humana do Portal.

O `tools/list` pode ser usado para descobrir o catálogo, mas **não presuma que toda ferramenta listada está liberada para o seu token**. A decisão é feita na chamada de cada ferramenta, no `mcp-shell`.

## Modelo de grupos

O nome segue o padrão já usado no Authentik (`CloudIFF-*`). Há um grupo administrativo e um grupo por projeto.

| Grupo | Acesso |
|---|---|
| `CloudIFF-Admin-MCP` | Acesso a todos os MCPs de shell. É o **único** grupo autorizado a executar `run_shell`. |
| `CloudIFF-AD2-MCP` | MCP do projeto AD2; `list_files` e `read_file`. |
| `CloudIFF-Pelego-MCP` | MCP do projeto Pelego; `list_files` e `read_file`. |
| `CloudIFF-Akadmin-MCP` | MCP do projeto Akadmin; `list_files` e `read_file`. |
| `CloudIFF-AgendaUnica-MCP` | MCP do projeto AgendaUnica; `list_files` e `read_file`. |
| `CloudIFF-Cadales-MCP` | MCP do projeto Cadales; `list_files` e `read_file`. |
| `CloudIFF-Cpuhub-MCP` | MCP do projeto Cpuhub; `list_files` e `read_file`. |
| `CloudIFF-LaboratorioDeHardware-MCP` | MCP do projeto LaboratorioDeHardware; `list_files` e `read_file`. |
| `CloudIFF-Paperclip-MCP` | MCP do projeto Paperclip; `list_files` e `read_file`. |
| `CloudIFF-Silvipro-MCP` | MCP do projeto Silvipro; `list_files` e `read_file`. |
| `CloudIFF-Msha-MCP` | MCP do projeto Msha; `list_files` e `read_file`. |

Os grupos acima foram confirmados no Authentik. A existência do grupo **não** significa que o endpoint público daquele projeto já esteja publicado; confirme o caminho no proxy antes de divulgar uma URL.

### Como a associação funciona

1. O usuário é adicionado ao grupo no Authentik (por exemplo, `CloudIFF-AD2-MCP`).
2. O cliente MCP solicita o escopo `groups` no fluxo OAuth.
3. O Authentik emite o token com a informação de grupos.
4. O `mcp-shell` decide por ferramenta: grupo do projeto para leitura; `CloudIFF-Admin-MCP` para `run_shell`.

Pertencer a `CloudIFF-Admin-MCP` não concede automaticamente papéis administrativos no Portal (`CloudIF-Tenants-Admin`, `CloudIF-Professor` ou owner de projeto). São autoridades diferentes: uma libera ferramentas MCP; a outra libera operações do Portal.

### Fail-closed

O contrato é **fail-closed**:

- requisição sem token: `401` com `WWW-Authenticate: Bearer ...`;
- token sem nenhum grupo autorizado: a chamada é negada quando a restrição por grupos está ativa;
- token de um projeto não executa ferramenta de outro projeto;
- token de projeto não executa `run_shell`;
- somente `CloudIFF-Admin-MCP` executa `run_shell`.

A checagem efetiva acontece no `mcp-shell`, não no cliente. Um cliente que "esconde" uma ferramenta não é controle de segurança.

## OAuth e OIDC no Authentik

O Authorization Server é o Authentik, aplicação `cloudiff-mcp`:

```text
https://authiff.duckdns.org/application/o/cloudiff-mcp/
```

Cada projeto anuncia o seu próprio issuer e os seus endpoints públicos:

| Metadado | AD2 | Pelego |
|---|---|---|
| Protected Resource Metadata | `https://cloudiff.duckdns.org/ad2/.well-known/oauth-protected-resource` | `https://cloudiff.duckdns.org/pelego/.well-known/oauth-protected-resource` |
| Authorization Server Metadata | `https://cloudiff.duckdns.org/ad2/.well-known/oauth-authorization-server` | `https://cloudiff.duckdns.org/pelego/.well-known/oauth-authorization-server` |
| Issuer | `https://cloudiff.duckdns.org/ad2` | `https://cloudiff.duckdns.org/pelego` |
| Authorize | `https://cloudiff.duckdns.org/ad2/authorize` | `https://cloudiff.duckdns.org/pelego/authorize` |
| Token | `https://cloudiff.duckdns.org/ad2/token` | `https://cloudiff.duckdns.org/pelego/token` |
| Registro dinâmico (DCR) | `https://cloudiff.duckdns.org/ad2/register` | `https://cloudiff.duckdns.org/pelego/register` |
| UserInfo | `https://cloudiff.duckdns.org/ad2/userinfo` | `https://cloudiff.duckdns.org/pelego/userinfo` |
| JWKS | `https://authiff.duckdns.org/application/o/cloudiff-mcp/jwks/` | idem |

Características do cliente:

| Item | Valor |
|---|---|
| Tipo de cliente | Público |
| `token_endpoint_auth_method` | `none` |
| PKCE | `S256` (obrigatório) |
| Client secret | Não se aplica |
| Registro dinâmico | `POST /ad2/register` e `POST /pelego/register` |
| Escopos | `openid profile email mcp offline_access groups` |

### O escopo `groups` é obrigatório

O cliente precisa solicitar `groups` no `authorize`. Sem esse escopo, o token não carrega a informação de grupos e o `mcp-shell` não tem como autorizar `list_files`, `read_file` ou `run_shell`. O resultado esperado é negação, não acesso anônimo.

Use `offline_access` quando o cliente precisar de refresh token. O acesso continua sujeito aos mesmos grupos: renovar o token não amplia a autorização.

### Descoberta: use o caminho do projeto

O `/.well-known/oauth-protected-resource` da raiz do domínio é um JSON estático do NPM que aponta para o AD2 e **não inclui `groups`** na lista de escopos. Ele existe por compatibilidade, mas não é a fonte correta para um cliente que precisa de autorização por grupo.

Para o modelo deste capítulo, use sempre:

```text
https://cloudiff.duckdns.org/ad2/.well-known/oauth-protected-resource
https://cloudiff.duckdns.org/pelego/.well-known/oauth-protected-resource
```

Esses dois respondem com `scopes_supported` contendo `groups`. O `WWW-Authenticate` dos endpoints também anuncia o escopo `groups`.

## Sessão, memória e restart

O `mcp-shell` mantém o estado de sessão/token em memória. Consequências:

- reiniciar o `mcp-shell` (deploy, correção, reboot) derruba a sessão MCP;
- o cliente precisa reconectar e, se receber `401`, refazer o fluxo OAuth;
- um token ainda válido no Authentik não garante que a sessão do servidor MCP exista;
- não há persistência de sessão entre réplicas ou hosts diferentes.

O `mcp-session-id` retornado no `initialize` é parte do handshake MCP. Se o servidor usar sessão, envie `Mcp-Session-Id` nas chamadas seguintes. Se o cliente não receber o header, siga o que o servidor retornar no `initialize`.

## Diagnóstico de TLS no Nginx Proxy Manager

O vhost de `cloudiff.duckdns.org` tem verificação de certificado de cliente configurada de forma opcional:

```nginx
ssl_client_certificate /data/nginx/custom/cloudiff-agent-client-ca.pem;
ssl_verify_client optional;
ssl_verify_depth 3;
```

Com `optional`, o cliente **pode** apresentar certificado. Se apresentar um certificado que o NPM não consegue validar, o nginx trata como erro de certificado de cliente e responde antes de chegar ao `location` do MCP. O sintoma observado com o cliente do ChatGPT era:

```text
400 The SSL certificate error
```

A correção não foi desligar a verificação no vhost inteiro. Foi criar um fallback específico para o caminho do MCP:

```nginx
error_page 495 = @cloudiff_mcp_tls_fallback;

location @cloudiff_mcp_tls_fallback {
    if ($host != cloudiff.duckdns.org) { return 400; }
    if ($request_uri !~ "^/(ad2|pelego)/") { return 400; }
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto https;
    proxy_ssl_verify off;
    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;
    proxy_buffering off;
    proxy_pass $cloudiff_mcp_upstream$cloudiff_ad2_path;
}
```

O fallback só aceita `/ad2/` e `/pelego/`, remove o prefixo e encaminha para o upstream correto:

```nginx
map $request_uri $cloudiff_ad2_path {
    ~^/ad2/([^?]*)     /$1;
    ~^/pelego/([^?]*)  /$1;
    default            "";
}

map $request_uri $cloudiff_mcp_upstream {
    ~^/ad2/     https://10.68.128.253:9443;
    ~^/pelego/  https://10.68.128.252:9443;
    default     "";
}
```

O objetivo é preservar a verificação de cliente para o restante do domínio e tolerar o cliente MCP que apresenta um certificado não verificável. Não remova `ssl_verify_client optional` nem o CA global para "resolver" o MCP.

## Como testar

Pré-requisitos: `curl`, `openssl` e um navegador. Use um usuário de teste e o grupo do projeto. Não use um token de produção em exemplos, issues ou logs.

### 1. Confirmar o 401 sem token

AD2:

```bash
curl -sS -i -X POST https://cloudiff.duckdns.org/ad2/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

Esperado: `HTTP/2 401` e um cabeçalho semelhante a:

```text
www-authenticate: Bearer resource_metadata="https://cloudiff.duckdns.org/ad2/.well-known/oauth-protected-resource", scope="openid profile email mcp offline_access groups"
```

Pelego:

```bash
curl -sS -i -X POST https://cloudiff.duckdns.org/pelego/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

Esperado: `401` com `missing_token`.

> **Diferença observada:** no AD2, até o `initialize` sem token retorna `401`. No Pelego, o `initialize` sem token retorna `200` (handshake público), mas o `tools/list` e as chamadas de ferramenta continuam exigindo token. Não conclua que o Pelego está aberto só porque o `initialize` responde.

### 2. Conferir os metadados

```bash
curl -sS https://cloudiff.duckdns.org/ad2/.well-known/oauth-protected-resource
curl -sS https://cloudiff.duckdns.org/ad2/.well-known/oauth-authorization-server
```

Confira:

- `scopes_supported` contém `groups`;
- `code_challenge_methods_supported` contém `S256`;
- `token_endpoint_auth_methods_supported` contém `none`;
- `registration_endpoint` aponta para `/ad2/register`.

Repita com `/pelego/` para o outro projeto.

### 3. Registrar um cliente público (DCR)

```bash
curl -sS -X POST https://cloudiff.duckdns.org/ad2/register \
  -H 'Content-Type: application/json' \
  -d '{
    "client_name": "teste-mcp-ad2",
    "redirect_uris": ["http://127.0.0.1:8765/callback"],
    "grant_types": ["authorization_code", "refresh_token"],
    "response_types": ["code"],
    "token_endpoint_auth_method": "none",
    "scope": "openid profile email mcp offline_access groups"
  }'
```

A resposta contém um `client_id`. Guarde-o em uma variável. Não há `client_secret` para cliente público; se algum exemplo pedir segredo, ele não se aplica a este fluxo.

```bash
CLIENT_ID='<client_id retornado pelo DCR>'
```

> Se o servidor de registro recusar o campo `scope`, remova-o do corpo do DCR e solicite os escopos no `authorize`. O importante é que `groups` esteja no pedido de autorização.

### 4. Gerar PKCE e autorizar

```bash
CODE_VERIFIER=$(openssl rand -base64 64 | tr -d '\n=+/' | cut -c1-64)
CODE_CHALLENGE=$(printf '%s' "$CODE_VERIFIER" | openssl dgst -sha256 -binary | openssl base64 -A | tr '+/' '-_' | tr -d '=')
```

Abra a URL abaixo no navegador, autentique-se no Authentik e autorize o cliente:

```bash
echo "https://cloudiff.duckdns.org/ad2/authorize?response_type=code&client_id=$CLIENT_ID&redirect_uri=http%3A%2F%2F127.0.0.1%3A8765%2Fcallback&scope=openid%20profile%20email%20mcp%20offline_access%20groups&state=teste-doc&code_challenge=$CODE_CHALLENGE&code_challenge_method=S256"
```

Depois do login, o navegador redireciona para `http://127.0.0.1:8765/callback?code=...&state=teste-doc`. Copie o valor de `code` da barra de endereço. O servidor local não precisa estar no ar para este teste; o código aparece na URL.

```bash
CODE='<code copiado da URL>'
```

O `redirect_uri` precisa ser **exatamente** o mesmo no `authorize`, no `token` e no registro DCR. O `state` deve ser conferido na volta.

### 5. Trocar o código por token

```bash
curl -sS -X POST https://cloudiff.duckdns.org/ad2/token \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data-urlencode 'grant_type=authorization_code' \
  --data-urlencode "code=$CODE" \
  --data-urlencode 'redirect_uri=http://127.0.0.1:8765/callback' \
  --data-urlencode "client_id=$CLIENT_ID" \
  --data-urlencode "code_verifier=$CODE_VERIFIER" \
  -o token.json
```

Extraia o token sem imprimi-lo:

```bash
ACCESS_TOKEN=$(python3 -c 'import json; print(json.load(open("token.json"))["access_token"])')
```

O arquivo `token.json` contém credencial. Apague-o ao final:

```bash
rm -f token.json
```

### 6. Fazer `initialize` e `tools/list`

AD2:

```bash
INIT_HEADERS=$(mktemp)
curl -sS -D "$INIT_HEADERS" -o init.json -X POST https://cloudiff.duckdns.org/ad2/mcp \
  -H "Authorization: Bearer $ACCESS_TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"teste-doc","version":"0"}}}'

SID=$(awk 'BEGIN{IGNORECASE=1}/^mcp-session-id:/{print $2}' "$INIT_HEADERS" | tr -d '\r')

curl -sS -o /dev/null -X POST https://cloudiff.duckdns.org/ad2/mcp \
  -H "Authorization: Bearer $ACCESS_TOKEN" \
  -H "Mcp-Session-Id: $SID" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","method":"notifications/initialized"}'

curl -sS -X POST https://cloudiff.duckdns.org/ad2/mcp \
  -H "Authorization: Bearer $ACCESS_TOKEN" \
  -H "Mcp-Session-Id: $SID" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
```

Esperado: as ferramentas `run_shell`, `list_files` e `read_file` no resultado. Se `SID` vier vazio, o servidor pode não usar sessão; nesse caso, remova o header `Mcp-Session-Id` e repita.

Para o Pelego, troque `/ad2` por `/pelego` em todas as URLs. O `initialize` pode ser feito sem token, mas mantenha o `Authorization` para que o `tools/list` e as chamadas seguintes sejam autorizados.

### 7. Testar a autorização por grupo

O teste decisivo é a **chamada de ferramenta**, não o `tools/list`.

| Cenário | Resultado esperado |
|---|---|
| Token sem `groups` | `401`/`403`; ferramentas negadas |
| Token do grupo `CloudIFF-AD2-MCP` chamando `list_files` no AD2 | permitido |
| Token do grupo `CloudIFF-Pelego-MCP` chamando `list_files` no AD2 | negado |
| Token de projeto chamando `run_shell` | negado |
| Token de `CloudIFF-Admin-MCP` chamando `run_shell` | permitido |

Se for testar `run_shell`, use apenas um comando inofensivo (`id -un`) e somente em ambiente controlado. Não execute comandos destrutivos para "provar" o acesso.

Para `list_files`, use os argumentos que o `tools/list` declarar. Exemplo genérico:

```bash
curl -sS -X POST https://cloudiff.duckdns.org/ad2/mcp \
  -H "Authorization: Bearer $ACCESS_TOKEN" \
  -H "Mcp-Session-Id: $SID" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_files","arguments":{"path":"."}}}'
```

Se o servidor usar outro nome de argumento, o erro de validação indicará o contrato correto; não invente caminhos absolutos nem leia arquivos fora do escopo do projeto.

### 8. Limpeza

- apague `token.json`, `init.json` e os arquivos temporários;
- remova a conexão MCP do cliente de teste;
- se o cliente guardou o token, revogue-o no Authentik ou remova a sessão conforme o suporte do provedor;
- não deixe um cliente DCR de teste com `redirect_uri` de terceiros.

## Diagnóstico rápido

| Sintoma | Causa provável | Ação |
|---|---|---|
| `401 missing_token` | Falta `Authorization: Bearer`. | Obter token e repetir. |
| `401 invalid_token` | Token expirado ou sessão do `mcp-shell` perdida após restart. | Refazer OAuth; reconectar. |
| `403` ou ferramenta negada | Token sem o grupo do projeto, ou tentativa de `run_shell` sem `CloudIFF-Admin-MCP`. | Adicionar o grupo correto e emitir **novo** token. |
| `400 The SSL certificate error` | Cliente apresentou certificado não verificável; NPM barrou antes do MCP. | Validar o fallback `error_page 495` e testar `/ad2/` e `/pelego/` separadamente. |
| `tools/list` vazio ou `401` | Escopo `groups` ausente, token inválido ou `initialize` não concluído. | Conferir escopos, token e handshake. |
| `run_shell` negado para admin | Token emitido antes da associação ao grupo, ou grupo não incluído no escopo. | Emitir novo token depois de ajustar o grupo. |
| Funciona no `curl` e falha no ChatGPT | Certificado de cliente ou metadado de descoberta antigo. | Testar o caminho `/ad2/`; conferir `resource_metadata` e escopo `groups`. |

## Segurança operacional

- `run_shell` executa como `root`: mantenha `CloudIFF-Admin-MCP` pequeno e auditável.
- Não coloque tokens em issues, README, prompts, logs ou histórico do shell.
- Não publique a porta `9443`; o único caminho é o proxy HTTPS.
- Não desligue `ssl_verify_client` no domínio inteiro para contornar o erro de certificado; use o fallback restrito.
- A autorização é por grupo e por ferramenta; não confie no `tools/list` como prova de permissão.
- O token sem grupo é negação, não "modo somente leitura".
- Revise a associação aos grupos quando alguém sai do projeto; a remoção do grupo só vale para tokens emitidos depois da mudança (ou após o refresh, conforme o provedor).

## Divergências e pendências conhecidas

1. **Capítulo 13 x este capítulo.** O capítulo [13-ACESSO-EXTERNO.md](13-ACESSO-EXTERNO.md) documenta o gateway do control plane (`/cloudiff/mcp`) e um cliente confidencial para GPT Actions. Ele não menciona `mcp-shell`, `/ad2`, `/pelego` nem o modelo de grupos. Os dois contratos coexistem; não substitua um pelo outro sem decisão explícita.
2. **Descoberta na raiz.** `/.well-known/oauth-protected-resource` retorna um JSON estático do NPM apontando para o AD2 e **sem** o escopo `groups`. Use o metadado do projeto (`/ad2/...` ou `/pelego/...`).
3. **`/pelego/*` e o fallback 495.** O relato operacional dizia que `/pelego/*` ainda não estava corrigido. Na configuração verificada em 06/12/2026, `server_proxy.conf` e `http_top.conf` já incluem `/pelego/` no fallback e o `location /pelego/` encaminha para `10.68.128.252:9443`. A configuração sozinha não prova que o cliente ChatGPT passa pelo caminho 495 no Pelego: valide com o cliente real antes de declarar paridade com o AD2.
4. **Comportamento de `initialize`.** O AD2 exige token já no `initialize`; o Pelego responde `200` ao `initialize` sem token e só exige token no `tools/list`/chamadas. Isso é uma diferença de implementação, não uma autorização de ferramenta.
5. **Serviço interno.** As unidades `mcp-shell` e os endereços `10.68.128.253`/`10.68.128.252` não são acessíveis a partir do host de referência (`forja`); eles são alcançáveis pelo proxy. Este capítulo documenta o contrato público; a inspeção interna do serviço deve ser feita no host do projeto.

## Referências

- [Acesso externo, Git, PostgreSQL, Supabase, MCP e OAuth](13-ACESSO-EXTERNO.md)
- [Arquitetura operacional atual](12-ARQUITETURA-OPERACIONAL-ATUAL.md)
- [Catálogo de rotas](../CATALOGO-DE-ROTAS.md)
- [Catálogo de serviços](../CATALOGO-DE-SERVICOS.md)
- Metadados públicos: `/ad2/.well-known/oauth-protected-resource`, `/ad2/.well-known/oauth-authorization-server`, `/pelego/.well-known/oauth-protected-resource`, `/pelego/.well-known/oauth-authorization-server`.
