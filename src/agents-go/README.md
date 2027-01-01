# Agentes CloudIFF — implementação Go

Módulos Go dos agentes/executores CloudIFF migrados do runtime Python/C++ para Go, mantidos como módulos independentes com contrato e testes próprios.

| Módulo | Origem |
|---|---|
| `access-telemetry-go` | `pgh-work` — migração Go |
| `artifact-executor` | `pgh-work` — migração Go |
| `forja-agent` | `pgh-work` — migração Go |
| `komodo-agent` | `pgh-work` — migração Go |
| `mcp-shell-go` | `pgh-work` — migração Go |
| `multiservice-deployment-executor` | `pgh-work` — migração Go |
| `multiservice-preview-executor` | `pgh-work` — migração Go |
| `preview-executor` | `pgh-work` — migração Go |
| `production-canary-executor` | `pgh-work` — migração Go |
| `production-homologation-executor` | `pgh-work` — migração Go |
| `production-public-executor` | `pgh-work` — migração Go |
| `production-sealed-target` | `pgh-work` — migração Go |
| `taiga-reconciler-go` | `pgh-work` — migração Go |
| `remote-gateway-sync-go` | `pgh-work` — migração Go |

## Regras

- `go test ./...` e `go vet ./...` por módulo antes do cutover;
- sem segredos, binários, evidências ou dados de runtime no repositório;
- cada módulo mantém porta, rotas, health/ready, métricas, timeouts, retry e shutdown gracioso equivalentes ao original;
- substituição em produção somente após contrato congelado, paridade e aprovação humana.
