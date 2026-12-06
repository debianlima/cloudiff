# Arquitetura resumida

## Control plane

Responsável por Portal, autorização, tenants, onboarding, MCP, monitoramento, reconciliação, publicação e auditoria.

## MCPs de shell

Os MCPs de shell por projeto (`/ad2/mcp` e `/pelego/mcp`) rodam no serviço `mcp-shell` e usam autorização por grupos do Authentik. O gateway MCP do control plane (`/cloudiff/mcp`) é um contrato separado. Ver [Autorização por grupos dos MCPs de shell](manual-tecnico/14-AUTORIZACAO-MCP-POR-GRUPOS.md).

## Runtime

Responsável por Komodo, agentes, stacks, containers, builds e execução dos projetos.

## Proxy

Responsável por entrada HTTPS, roteamento público, certificados e encaminhamento para serviços internos.

## Tenants

Cada tenant Supabase utiliza templates versionáveis. Dados e credenciais do tenant não fazem parte deste repositório.

## Estado operacional vigente

Os fluxos implementados de provisionamento, ACL, entrega **W → H → P**, terminal do Preview e exclusão derivada estão consolidados em [Arquitetura operacional atual](manual-tecnico/12-ARQUITETURA-OPERACIONAL-ATUAL.md). O contrato de publicação está detalhado em [Fluxo W → H → P](FLUXO-WHP-PUBLICACAO.md).
