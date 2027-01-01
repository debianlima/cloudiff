# BLOCKED-HOST — what this workstation cannot prove

Data: **2026-12-14** (BRT). Host: Windows 11, Docker Desktop 4.101 (engine
`docker-vmm`, Linux/amd64 29.10.1), Go 1.26.3. Nada aqui foi contornado com
simulação: cada item lista o requisito exato e onde ele é fechado no cutover.

## 1. Borda W1 / 307 (NPM + Cloudflare)

**Bloqueado.** A borda pública `N1.cloudiff.duckdns.org`/`W1` vive no host NPM
(`10.62.92.7`) atrás de Cloudflare; esta estação não tem rota, credencial nem
permissão para ela. O cenário 8 (`TestScenario08PreviewRuntimeSnapshot`) valida
o lado do executor — captura do app `cloudif-p31-w1-preview-app`, manifesto,
private spec, remoção — mas **não** o redirect 307 do NPM nem o certificado
público.

Fechamento: `CUTOVER.md` G8 rodado no host de homologação com a stack W1 real;
checar `curl -sI https://<w1>/` → `307` para o host de preview e o alias
`cloudif-p<N>-w<G>-preview-web` resolvendo dentro de `cloudif-publications`.

## 2. Acesso a produção (forja / `10.62.91.2`)

**Bloqueado por escopo.** Sem SSH, sem token de produção e sem o
`deployments.db` real. Portanto:

| Item | Onde fecha |
|---|---|
| Export SQLite→JSON (`MIGRATION.md §5`) | gate G5 do `CUTOVER.md`, na janela; ferramenta e teste de paridade já locais (`tools/export_state.py`, `TestLegacySQLiteExportParity`), falta o banco real |
| `systemctl` / unit endurecida | gates G7/G9, na janela |
| Paridade de leitura contra o Python vivo | §4 do `CUTOVER.md` |
| Rehearsal de rollback com o binário real | gate G9, em homologação |

## 3. Raízes absolutas do Preview (`/etc/komodo`, `/srv/cloudif`)

**Parcialmente bloqueado.** O código só aceita checkout em
`/etc/komodo/stacks/cloudif-<slug>` ou `/srv/cloudif/<slug>/preview/source`.
No Windows essas raízes viram `C:\etc\...` / `C:\srv\...`. O teste cria a árvore
(com `git init` + commit) e **remove só o que criou**; se já existir, ele falha
em vez de reaproveitar. Consequência: o cenário 8 roda aqui, mas a árvore é
artificial — em homologação ele deve rodar contra o checkout real do Forgejo.

## 4. Bind mounts do Docker Desktop (VMM)

**Não bloqueado, mas lento e sensível ao host.** O primeiro bind de um diretório
novo levou ~11 min (setup do compartilhamento virtiofs); depois disso o mesmo
diretório monta em ~18 s. Além disso, **cada invocação do CLI `docker` neste
host custa ~13–15 s** (mesmo `docker ps`), o que domina o tempo da suíte de
integração. Por isso os testes que dependem de bind
(`TestPublicationBridgeLifecycle`, `TestPublicationBridgeActivation`) exigem:

```bash
export CLOUDIFF_INTEGRATION_BIND_MOUNTS=1
export CLOUDIFF_INTEGRATION_BIND_ROOT='C:\Users\aluno\pgh-work\tmpbind'
```

`BIND_ROOT` precisa ser um diretório já compartilhado; usar `t.TempDir()` faz o
Docker Desktop reabrir o compartilhamento a cada teste. Em Linux (forja ou
homologação) o problema não existe e as variáveis podem ser omitidas.

## 5. Imagens pinadas

`cgr.dev/chainguard/mongodb@sha256:2ef5…` e
`nginx@sha256:6564…` estavam presentes no host e são as mesmas do release, então
MongoDB gerenciado e bridges foram exercitados contra os digests reais. Em um
host sem essas imagens o pull é obrigatório: o executor **não** baixa imagens
sozinho (`docker image inspect` falha fechado com `dependency_image_validation_failed`
ou `publication_bridge_image_mismatch`).

## 6. O que **não** está bloqueado

- Contrato HTTP completo (rota, status, headers, corpo) — suíte unitária.
- Deploy clássico real, idempotência, concorrência, falha de daemon, timeout de
  prontidão, restart/recuperação, rollback por label — Docker real.
- MongoDB gerenciado real (imagem pinada, volume, usuários, auth, reuso,
  credencial inválida) — Docker real.
- Postgres (paridade com o backend JSON, end-to-end com deploy real, schema
  ausente falhando fechado, `sslmode=require` recusado em servidor sem TLS) —
  container `postgres:16-alpine` real.
- TLS do listener, boot e shutdown gracioso — `cmd/.../main_test.go`.
- Boot recovery de captura interrompida e de reconfigure — suíte + cenário 5.
