# CONTRACT — artifact-executor (Go)

Contrato **congelado** do executor de artefatos. A referência é o
`cloudif-artifact-executor.py` de 75 linhas e seus helpers
(`cloudif_multiservice_artifact.py`, `cloudif_toolchain_policy.py`) da forja,
mais o schema `contratos/artifact-executor.schema.json` e o ADR-0001.

Regra de ouro: **entrada e saída preservadas**. Porta, rotas, headers, códigos de
status, formato de mensagem, política de scanner, prova de runtime, limites e
idempotência são os do original. As diferenças estão listadas em §11 e são
todas justificadas por contrato ou por defeito comprovado do original.

## 1. Transporte

- HTTP/1.1, JSON compacto (sem indentação), UTF-8.
- Toda resposta JSON traz:
  - `Content-Type: application/json`
  - `Cache-Control: no-store`
  - `X-Content-Type-Options: nosniff`
  - `Content-Length` exato
- Nomes de chave em `snake_case` no pipeline clássico e `camelCase` nas rotas
  multiservice/toolchain — exatamente como no Python.
- Ordem de chaves não é contrato (Go ordena; Python preserva inserção). A
  comparação de equivalência é semântica (JSON canônico), ver §10.

## 2. Autenticação

- Esquema `Bearer` no header `Authorization`.
- Token padrão: `CLOUDIF_ARTIFACT_EXECUTOR_TOKEN`.
- Token clássico opcional: `CLOUDIFF_ARTIFACT_CLASSIC_TOKEN`.
- Comparação em **tempo constante** (`crypto/subtle`).
- `GET /health`, `/healthz`, `/readyz`, `/metrics` são públicos.
- Token vazio (padrão não configurado) ⇒ toda rota autenticada responde 401.
- Escopo do token clássico (schema `classic_ingress_auth`):
  - token padrão em `POST /v1/build` com `profile=classic-static-v2` ⇒ **403**
    `classic_token_required`;
  - token clássico em qualquer outra rota (`GET` inclusive) ⇒ **403**
    `artifact_token_scope`;
  - token clássico em `POST /v1/build` `classic-static-v2` ⇒ permitido.
- Sem `Authorization` válido ⇒ 401 `{"ok":false,"error":"unauthorized"}`.

## 3. Rotas

### 3.1 `GET /health` (sem auth)

```json
{"ok":true,"service":"artifact-executor","base_image":"cgr.dev/chainguard/nginx@sha256:e4ff957080737c90a9ecfeaa40e3d19ea9d687e9cacda2f2a031c75ffcdd72b7","secrets_exposed":false}
```

### 3.2 `GET /v1/artifacts/{build_id}` (Bearer)

- `build_id` precisa casar `^[0-9a-f-]{36}$`; caminho fora disso ⇒ 404
  `not_found`.
- Registro ausente ⇒ 404 `artifact_not_found`.
- Registro presente ⇒ 200:

```json
{"ok":true,"status":"succeeded","artifact":{/* result_json ou null */}
```

`status` ∈ `running | succeeded | blocked | failed`. Enquanto `running`,
`artifact` é `null`.

### 3.3 `POST /v1/artifacts` (Bearer)

Corpo: `{"project_slug":"<slug permitido>","build_id":"<uuid36>"}`.
Executa o pipeline `static-v1` (§4). Resposta 200 mesmo quando o scan bloqueia
(`ok:false`, `scanner_blocked:true`).

### 3.4 `POST /v1/build` (Bearer)

- `profile` ausente/vazio ⇒ 422 `invalid_profile`.
- `profile=static-v1` ⇒ pipeline clássico (§4).
- `profile=classic-static-v2` ⇒ pipeline por archive (§5), exige token clássico.
- `profile=multiservice-v1` ⇒ §6.
- Qualquer outro ⇒ 422:

```json
{"ok":false,"error":{"code":"invalid_profile","message":"profile deve ser static-v1 ou multiservice-v1."}}
```

### 3.5 `POST /v1/multiservice/build` (Bearer)

- `profile` ausente ⇒ assume `multiservice-v1`.
- `profile=static-v1` ⇒ cai no pipeline clássico (comportamento do original).
- `profile=multiservice-v1` ⇒ §6.

### 3.6 `POST /v1/toolchain/validate` (Bearer)

Validação **sem efeitos**: busca o archive, extrai em diretório temporário,
valida catálogo/script/rede por serviço. Resposta:

```json
{"ok":true,"valid":true,"sideEffectFree":true,
 "projectSlug":"...","ref":"...","archiveSha256":"...","configRevision":3,
 "configDigest":"...","requestedToolchainDigest":"...","toolchainSetDigest":"<sha256>",
 "services":[{"service":"web","ok":true,"buildable":true,"toolchainDigest":"...", "...":"..."}],
 "blockers":[],"warnings":[],"imagesCreated":0,"containersChanged":false,"secretValuesIncluded":false}
```

### 3.7 `POST /v1/toolchain/build` (Bearer)

Valida e constrói as toolchains estáticas, assina a proveniência e grava
`<multiservice-root>/<job_id>/toolchain-result.json` (0600). Resposta:

```json
{"ok":true,"status":"ready","jobId":"...","projectSlug":"...","ref":"...",
 "archiveSha256":"...","configRevision":3,"configDigest":"...","requestedToolchainDigest":"...",
 "planDigest":"...","toolchainSetDigest":"<sha256>","environment":"development",
 "activeToolchainImagesUsed":0,"toolchains":[...],"imageCount":1,
 "activationRequired":true,"containersChanged":false,
 "buildsCreated":0,"previewsCreated":0,"deploymentsCreated":0,"secretValuesIncluded":false}
```

`activeToolchainImages` não vazio ⇒ 409 `active_toolchain_reuse_deferred`
(item `deferred` do schema: reuso autoritativo fica no BuildBroker até a
migração de estado para PostgreSQL).

### 3.8 Aditivos (fora do contrato legado, exigidos pelo README do workspace)

- `GET /healthz` ⇒ 200 `{"ok":true,"service":"artifact-executor"}`.
- `GET /readyz` ⇒ 200/503 com `{"ok":bool,"service":"artifact-executor","checks":{"state_writable":bool,"token_configured":bool}}`.
- `GET /metrics` ⇒ texto Prometheus (`cloudiff_artifact_executor_*`).

## 4. Pipeline clássico `static-v1`

Invariantes (todas verificadas em teste):

1. `project_slug` precisa estar em `SITES` (default: os 3 slugs legados);
   fora disso ⇒ 400 `{"ok":false,"error":"project_not_allowed"}`.
2. `build_id` precisa casar `^[0-9a-f-]{36}$`; senão 400
   `{"ok":false,"error":"invalid_build_id"}`.
3. Idempotência: registro `succeeded` ⇒ devolve o resultado persistido com
   `idempotent:true` (sem executar docker).
4. Contexto: `<artifact_root>/<slug>/<build_id>/context/{site,nginx.conf,Dockerfile}`;
   `nginx.conf` é a constante do contrato; `Dockerfile`:

```dockerfile
FROM cgr.dev/chainguard/nginx@sha256:e4ff957080737c90a9ecfeaa40e3d19ea9d687e9cacda2f2a031c75ffcdd72b7
COPY --chown=65532:65532 site/ /usr/share/nginx/html/
COPY --chown=65532:65532 nginx.conf /etc/nginx/nginx.conf
EXPOSE 8080
```

5. Tag: `cloudif-static/<slug>:build-<build_id[:12]>`.
6. Comandos, nesta ordem (argv exato):
   - `docker build --pull=false --network=none -t <tag> <context>` (900 s)
   - `docker image inspect <tag> --format {{.Id}}` (30 s)
   - `docker rm -f cloudiff-artifact-proof-<build_id[:8]>` (ignora erro)
   - `docker run -d --name <proof> --network none --read-only --user 65532:65532 --tmpfs /tmp:rw,noexec,nosuid,size=16m,mode=1777 --memory 128m --pids-limit 128 --cap-drop ALL --security-opt no-new-privileges <tag>` (120 s)
   - espera 2 s, `docker inspect -f {{.State.Running}} <proof>` (30 s)
   - `docker rm -f <proof>` (30 s)
   - Syft: `docker run --rm --network none --read-only --tmpfs /tmp:rw,noexec,nosuid,size=256m,mode=1777 --tmpfs /.cache:rw,noexec,nosuid,size=64m,mode=1777 --cap-drop ALL --security-opt no-new-privileges --memory 768m --pids-limit 256 -e SYFT_CHECK_FOR_APP_UPDATE=false -v /var/run/docker.sock:/var/run/docker.sock:ro -v <out>:/out $SYFT_IMAGE <tag> -o cyclonedx-json=/out/sbom.cdx.json` (900 s)
   - Trivy: `docker run --rm --network none --tmpfs /tmp:rw,noexec,nosuid,size=256m,mode=1777 --cap-drop ALL --security-opt no-new-privileges --memory 1g --pids-limit 256 -v /var/run/docker.sock:/var/run/docker.sock:ro -v <trivy-cache>:/root/.cache/trivy -v <out>:/out $TRIVY_IMAGE image --skip-db-update --format json --output /out/trivy.json <tag>` (900 s)
7. Bloqueio: qualquer vulnerabilidade `HIGH` ou `CRITICAL` ⇒ `scanner_blocked`,
   `production_ready:false`, `ok:false`, status persistido `blocked`.
8. Resultado (chaves exatas, nesta forma):

```json
{"ok":true,
 "build_id":"01234567-89ab-cdef-0123-456789abcdef",
 "project_slug":"atalhos-cloudif-iff1860746",
 "artifact_tag":"cloudif-static/atalhos-cloudif-iff1860746:build-01234567-89a",
 "artifact_image_id":"sha256:...",
 "base_image":"cgr.dev/chainguard/nginx@sha256:e4ff95...",
 "sbom_ready":true,"sbom_format":"CycloneDX","sbom_spec_version":"1.5",
 "sbom_components":123,"sbom_sha256":"<sha256 do arquivo>",
 "scanner_ready":true,"scanner_policy":"block HIGH/CRITICAL",
 "scanner_counts":{"HIGH":0,"LOW":3},"scanner_sha256":"<sha256 do arquivo>",
 "scanner_blocked":false,
 "runtime_proof":{"user":"65532:65532","read_only":true,"cap_drop":["ALL"],
                  "published_ports":[],"listen_port":8080},
 "production_ready":true,"secrets_exposed":false,"idempotent":false}
```

9. Falha de comando/pipeline: status persistido `failed`, `result_json`
   `{"ok":false,"error":"artifact_pipeline_failed","secrets_exposed":false}`,
   log sanitizado terminando no nome da classe do erro (`RuntimeError` para
   comando falho, `AssertionError` para prova de runtime), resposta 500
   `{"ok":false,"error":"artifact_pipeline_failed","secrets_exposed":false}`.
10. Log: cada comando acrescenta `"$ <4 primeiros argv> ...\n"` + stdout
    sanitizado + stderr sanitizado; limite de 20 000 caracteres por entrada e
    no total; regex de redação
    `(?i)(token|password|secret|authorization|api[_-]?key)\s*[:=]\s*\S+` ⇒
    `\1=[redacted]`.

## 5. `classic-static-v2`

Schema `classic_v2` (`POST /v1/build`, token clássico):

- Campos obrigatórios adicionais: `ref` e `archive_sha256`; o site vem de
  `site/` no archive do Forja (`/project/archive`).
- `project_slug` inválido ⇒ 400 `project_not_allowed`; `ref`/`archive_sha256`
  inválidos ⇒ 400 `invalid_archive_source`.
- Archive inexistente em `site/` ⇒ 400 `static_site_missing`.
- Resultado = campos do §4 **mais** `ref`, `archive_sha256`, `source_mode`
  (`forja-archive`). No modo legado `source_mode` não é emitido.
- Idempotência e `GET /v1/artifacts/{id}` iguais ao §4.
- O executor Python continua autoridade para o estado legado
  (`legacySharedStateAuthority`); o resultado do Go é evidência de teste.

## 6. Multiservice / toolchain (estático)

- Request normalizado exige: `job_id`, `project_slug`, `ref`, `archive_sha256`,
  `config_revision`, `config_digest`, `toolchain_digest`, `plan_digest`,
  `services`, `trace_id` (todos presentes; ausência ⇒ 400
  `required_field_missing` com `detail.missing` ordenado).
- `job_id` casa `^(build|toolchain)_[a-f0-9]{24}$`; `trace_id` 1..128 chars.
- `services`: 1..16, nomes `^[a-z][a-z0-9-]{0,31}$`, portas 1024..65535 sem
  duplicata, hooks ≤32 (`preBuild`/`postBuild`), caminhos relativos seguros.
- Política de runtime: `static` aprovado; `node` 24 bloqueado pelo catálogo,
  demais `node`, `php`, `docker`, `compose` e desconhecidos bloqueados ⇒ 422
  `runtime_policy_blocked` com a lista de blockers.
- `effectiveEnvironment` (multiservice): obrigatório e com
  `secretValuesIncluded:false`; digests 64 hex; nomes `^[A-Z_][A-Z0-9_]{0,127}$`;
  referências de segredo opacas `scheme://...`; `secretBuildReferences` não
  vazio ⇒ 422 `build_secret_injection_unavailable`.
- Idempotência por `job_id`: mesmo `plan_digest` ⇒ devolve `result.json` com
  `idempotent:true`; plano diferente ⇒ 409 `job_id_conflict`.
- Resultado: `ok,jobId,projectSlug,configRevision,configDigest,toolchainDigest,
  archiveSha256,planDigest,serviceCount,toolchains,applications,sourceFiles,
  sourceRemoved,networkPolicy:"none",scannerPolicy:"block-high-critical",
  signaturesVerified,secretsIncluded:false,idempotent,completedAt`.
- Por serviço: uma toolchain (`cloudif-toolchain/<slug>-<svc>:<digest[:16]>`) e
  uma aplicação (`cloudif-app/<slug>-<svc>:<digest[:16]>`), ambas com labels
  `org.cloudiff.*`, scan Syft/Trivy e proveniência Ed25519 verificada antes de
  retornar (`signatureVerified:true`, `signatureAlgorithm:"Ed25519"`).
- Runtime estático: `containerPort 8080`, `healthcheck /__cloudif_health` (ou o
  informado), `USER 65532:65532`, sem portas publicadas.
- Runtime não estático em application build ⇒ 422 `runtime_policy_blocked`
  (item `deferred` do schema: runtimes multiservice não estáticos).

## 7. Erros

Formato A (domínio, `ArtifactError`):

```json
{"ok":false,"error":{"code":"...","message":"...","field":"...","documentation":"multiservice-build-v1","detail":...},"secrets_exposed":false}
```

`field` sempre presente (string, pode ser vazia); `detail` só quando existe.

Formato B (validação legada, `ValueError`): 400
`{"ok":false,"error":"<mensagem>"}`.

Formato C (inesperado): 500
`{"ok":false,"error":"artifact_pipeline_failed","secrets_exposed":false}`.

| Código | HTTP | Origem |
|---|---:|---|
| `unauthorized`, `artifact_token_scope`, `classic_token_required` | 401/403 | auth |
| `invalid_json`, `body_too_large`, `method_not_allowed` | 400/413/405 | transporte |
| `not_found`, `artifact_not_found` | 404 | roteamento/estado |
| `invalid_profile` | 422 | `profile` fora de `{static-v1, multiservice-v1}` |
| `project_not_allowed`, `invalid_build_id`, `invalid_archive_source`, `static_site_missing` | 400 | pipeline clássico |
| `invalid_request`, `required_field_missing`, `invalid_project_slug`, `invalid_ref`, `invalid_digest`, `invalid_job_identity`, `invalid_toolchain`, `invalid_environment`, `invalid_active_toolchain_images`, `unknown_active_toolchain_service` | 400 | `validate_request` |
| `configuration_required`, `invalid_services`, `invalid_service`, `invalid_service_name`, `invalid_path`, `unsafe_path`, `protected_path`, `invalid_port`, `duplicate_internal_port`, `invalid_hooks`, `invalid_hook_phase`, `invalid_command`, `secret_value_not_allowed`, `invalid_exclude_paths` | 422 | normalização |
| `runtime_policy_blocked`, `toolchain_policy_blocked` | 422 | política |
| `forja_token_missing`, `scanner_images_not_pinned`, `signing_key_missing` | 503 | dependências não configuradas |
| `archive_fetch_failed`, `sbom_failed`, `scanner_failed` | 502 | rede/scanners |
| `archive_digest_mismatch`, `container_build_failed`, `dependency_proxy_required`, `job_id_conflict`, `immutable_image_conflict`, `application_user_policy_failed`, `active_toolchain_reuse_deferred` | 409 | conflito/efeito |
| `archive_too_large`, `invalid_archive`, `unsafe_archive_entry`, `archive_file_limit`, `archive_unpacked_limit`, `archive_read_failed` | 422 | archive |
| `effective_environment_*`, `invalid_environment_name`, `invalid_secret_reference`, `invalid_public_environment_value`, `build_secret_injection_unavailable` | 422 | ambiente efetivo |
| `base_image_identity_mismatch`, `hook_script_not_found`, `invalid_hook_script`, `static_hook_runtime_required`, `toolchain_scanner_blocked`, `application_scanner_blocked`, `toolchain_runtime_proof_failed`, `publish_directory_missing`, `service_path_not_found`, `service_context_limit` | 422/409 | pipeline multiservice |
| `request_timeout` | 504 | prazo da requisição (aditivo) |
| `artifact_busy` | 429 | limite de concorrência configurado (aditivo) |

## 8. Limites

| Limite | Valor |
|---|---:|
| corpo da requisição | 1 MiB (413 acima) |
| archive comprimido | 64 MiB |
| archive descompactado | 256 MiB |
| entradas no archive | 25 000 |
| serviços por plano | 16 |
| hooks por serviço | 32 |
| argv por hook | 32 itens, 512 chars cada |
| script de provisionamento | 256 KiB |
| log persistido | 20 000 chars |
| timeout de requisição | 1800 s |
| build clássico | 900 s |
| build de aplicação | 1200 s |
| scan Syft / Trivy (multiservice) | 300 s / 420 s |

## 9. Idempotência

- Clássico: chave `build_id`; `succeeded` ⇒ replay com `idempotent:true`.
  `blocked`/`failed` são reprocessáveis.
- Multiservice/toolchain: chave `job_id` + `plan_digest`; mesmo plano ⇒ replay,
  plano diferente ⇒ 409.
- Concorrência no mesmo `build_id` é serializada por mutex de processo (o
  original permitia corrida; ver D-8). Réplicas múltiplas exigem um lock
  externo — não há estado compartilhado nesta fase.

## 10. Canonicalização e digests

- `canonical = JSON compacto, chaves ordenadas, sem escape HTML, UTF-8`.
- `toolchainDigest = sha256(canonical(toolchainMaterial))`.
- `toolchainSetDigest = sha256(canonical({projectSlug, ref, archiveSha256,
  configRevision, configDigest, requestedToolchainDigest, services[]}))`.
- `applicationDigest` e `effectiveToolchainDigest` seguem o mesmo algoritmo.

### Equivalência comprovada contra o Python

`internal/artifact/testdata/golden.json` foi gerado executando os módulos
Python originais (`cloudif_multiservice_artifact.py`,
`cloudif_toolchain_policy.py`, Python 3.11) sobre fixtures idênticas. Os testes
`TestValidateRequestMatchesPythonGolden`, `TestValidateToolchainMatchesPythonGolden`
e `TestValidateToolchainArchiveSetDigest` comparam o JSON normalizado **campo a
campo**, incluindo os digests:

| Fixture | `toolchainDigest` | `toolchainSetDigest` |
|---|---|---|
| `request-static.json` | `f6937ca1026f9273d0595945c95fcabcfe778aa3629477b4090a01bb8b561cfb` | `df59839578f6ed317c669d154be2f2c55a327f5dc7c23f2a98697883321fb60a` |
| `request-multiservice.json` | `f6937ca1026f9273d0595945c95fcabcfe778aa3629477b4090a01bb8b561cfb` | `064c9c0eaf5d52fc8d3ebc727bc6359899233d0a7d3a585d3a41b27efbd73813` |

Casos de política cobertos: `static-empty`, `static-base`, `static-wrong-image`,
`node24`, `amd32`, `unknown-tool` (mapa completo, não só o digest).

## 11. Diferenças documentadas

| ID | Original (Python) | Go | Motivo / impacto |
|---|---|---|---|
| D-1 | `artifacts.sqlite3` (WAL) como estado | JSON imutável `state/results/<build_id>.json` (0600, escrita atômica) | ADR + schema `sqlite_allowed=false`: proibido SQLite novo. `GET`/idempotência preservados; evidência não é autoridade |
| D-2 | `safe_rel(".")` lança `IndexError` ⇒ 500 (qualquer serviço com `path`/`publish` default `.`) | `.` é aceito e normalizado para `.` | defeito comprovado do original; nenhuma requisição bem-sucedida antiga regride |
| D-3 | `runtime_policy` reporta `node` 24 pronto; bloqueio só vem do catálogo v1 | catálogo v2 `blockedRuntimes` bloqueia `node` 24 (`security_scan_failed`) | schema `runtimeStatus.node24 = blocked-security-scan`; o resultado externo continua 422 `runtime_policy_blocked` |
| D-4 | apenas `/health` | `/healthz`, `/readyz`, `/metrics` aditivos | exigência do README do workspace; nenhuma rota existente muda |
| D-5 | comparação `==` do header | comparação em tempo constante | schema `authentication.comparison=constant-time`; status/corpo idênticos |
| D-6 | token único | dois tokens com escopo (`classic-static-v2`) | schema `classic_ingress_auth`; caminho legado inalterado |
| D-7 | sem limite de corpo | 1 MiB ⇒ 413 `body_too_large` | proteção de memória; payloads reais são KB |
| D-8 | corrida possível no mesmo `build_id` | mutex por `build_id`/`job_id` | evita build duplicado; respostas sequenciais idênticas |
| D-9 | `cp -a`/`rm -rf`/`mkdir -p` via subprocess | cópia em Go (symlink rejeitado) | remove dependência de coreutils; conteúdo idêntico |
| D-10 | 1 tentativa de archive | 2 tentativas (rede/5xx apenas) | resiliência; nunca repete 4xx nem mismatch de digest |
| D-11 | `tarfile r:*` (gz/bz2/xz) | gzip/bzip2/tar puro | stdlib Go não tem xz; Forja serve `.tar.gz` |
| D-12 | ordem de chaves preservada | chaves ordenadas | `encoding/json` ordena; equivalência semântica comprovada por golden |
| D-13 | `excludePaths` não-lista é iterado como string | 422 `invalid_exclude_paths` | falha explícita em vez de comportamento indefinido |
| D-14 | timeout de comando não anexa saída ao log | anexa a saída capturada antes de falhar | diagnóstico; status/resposta iguais |
| D-15 | reuso de `activeToolchainImages` implementado | 409 `active_toolchain_reuse_deferred` | item `deferred` do schema (autoridade no BuildBroker/PostgreSQL) |
| D-16 | `profile=classic-static-v2` inexistente | implementado (§5) | schema `routes.v16_implemented` |
| D-17 | métodos ≠ GET/POST ⇒ 501 HTML | 405 JSON `method_not_allowed` | consistência; não há cliente legado para outros métodos |
| D-18 | `shutil.copytree`/`cp -a` seguem symlinks de arquivo | symlink no site/contexto é rejeitado | evita fuga do snapshot; sites publicados não usam symlink |
| D-19 | estado legado só no SQLite do Python | `state-migrate` importa `sqlite3 -json` → evidência JSON `0600` e exporta evidência → SQL/JSON (`sqlite3 -json` shape) | operacional, fora do contrato HTTP: preserva `status`, `result_json` e log verbatim; `DELETE`+`INSERT` só no rollback explícito; nenhum SQLite novo (D-1) |
| D-20 | `python3 -c`/`sqlite3` manuais para migrar estado | comando dedicado `state-migrate` com `-dry-run`, `-force`, verificação pós-import e recusa de export vazio | evita limpar banco por acidente; nenhuma rota ou corpo HTTP muda |

Notas de operação (não mudam o contrato de rede):

- `state-migrate` é **aditivo** e não é chamado pelo servidor; ele só grava
  `state/results/<build_id>.json`, o mesmo formato do `FileStore`.
- A importação preserva `running` como `running` (o Python não reconcilia) e
  `result_json` NULL como `artifact:null` em `GET /v1/artifacts/{id}`.
- `-export-sql` recusa estado vazio; o SQL gerado contém `DELETE FROM artifacts`
  e deve ser aplicado apenas com o Python parado (rollback).

## 12. Fora de escopo nesta fase (declarado no schema)

- runtime `node24` e demais runtimes multiservice não estáticos;
- reuso autoritativo de `activeToolchainImages` (PostgreSQL/BuildBroker);
- qualquer escrita em produção, SSH, NATS ou container de produção.

Nenhum desses itens é necessário para o cutover do porto 18216 no perfil
`static-v1`/`multiservice-v1` estático.

## 13. Matriz de testes de contrato

| Teste | O que congela |
|---|---|
| `TestHealthContract` | corpo, headers e ausência de auth do `/health` |
| `TestUnauthorizedIsUniform` | 401 uniforme e health público |
| `TestLegacyArtifactRoutes` | POST/GET, status, replay e 404s |
| `TestProjectNotAllowedAndInvalidProfile` | erros string vs objeto e `invalid_profile` |
| `TestBuildProfileRouting` | roteamento de `profile` em `/v1/build` e `/v1/multiservice/build` |
| `TestBodyTooLarge` | 413 |
| `TestClassicTokenScoping` | 403 `classic_token_required` / `artifact_token_scope` |
| `TestObservabilityEndpoints` | healthz/readyz/metrics |
| `TestMethodNotAllowed` | 405 |
| `TestBuildStaticPipeline` | argv exato, contexto, resultado, idempotência, store |
| `TestBuildStaticBlockedByScanner` | bloqueio HIGH/CRITICAL |
| `TestBuildStaticFailureSanitizesLog` | redação e nome de classe no log |
| `TestBuildStaticRejectsInvalidIdentity` | `project_not_allowed`/`invalid_build_id` |
| `TestBuildClassicV2FromArchive` | `source_mode`, `ref`, `archive_sha256` |
| `TestSafeExtract*` | raiz única, privados, traversal, links, vazio |
| `TestHTTPFetcher*` | query, headers, digest, 502/503, retry, limite |
| `TestFileStore*`/`TestMemoryStore*` | ciclo running→succeeded/blocked |
| `TestBuildMultiserviceStatic` | toolchain+aplicação, assinatura, idempotência, 409 |
| `TestBuildToolchainBundle*` | bundle estático e deferimento de imagens ativas |
| `TestGetArtifactRunningAndBlocked` | estados `running`/`blocked` do `GET` |
| `TestSafeRelRules`/`TestNormalizeCommandRules`/`TestSanitize*` | caminhos, argv, redação e corte de 20k |
| `TestValidateRequestErrorCodes` | códigos/status de validação |
| `TestServiceEffectiveEnvironment` | contrato de ambiente efetivo |
| `TestFileStoreImportRecordAndList` / `TestFileStoreImportRejectsInvalidRecords` | import verbatim, ordenação, 0600, rejeição de id/status/result inválidos |
| `internal/legacy` (7 testes) | validação do snapshot, compactação de `result_json`, SQL com escape, JSON `sqlite3 -json`, sumário, round-trip |
| `cmd/state-migrate` (7 testes) | import, idempotência sem `-force`, drift, `-dry-run`, snapshot inválido, export vazio, round-trip SQL/JSON |
| `TestDockerIntegration*` (opt-in) | pipeline real: Docker, prova, Syft, Trivy, proveniência, reuso, archive, replay |
| golden (3 testes) | normalização, política e digests contra o Python |
