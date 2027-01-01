# MIGRATION — mcp-shell-go (plano; nada foi implantado)

Status: **port concluído e testado localmente; cutover não executado.**
O `mcp-shell` Python em `/opt/mcp-shell` na edge-19 permanece intocado e é o
rollback. Nenhum segredo está no repositório; o config real fica no host.

## Fases

1. **Congelar contrato** (feito): rotas, status, headers, payloads, tools,
   auth e logs mapeados em `CONTRACT.md`/`README.md`; 57 probes Python×Go com
   0 diferenças inesperadas (`evidence/parity-probe.txt`).
2. **Build reprodutível** (feito): Go 1.26.3 stdlib, binário estático Linux
   `bin/mcp-shell-go-linux-amd64` (`CGO_ENABLED=0 GOOS=linux GOARCH=amd64
   -trimpath -ldflags "-s -w"`), `go vet`/`go test ./...` verdes.
3. **Homologação em host de teste** (pendente): subir em porta separada (ex.:
   `:19443`) com cópia do config (mesmo `openbao_addr`, `jwt_*`, `idp_*`,
   `public_base` apontando para URL de homologação) e repetir:
   - `--check`;
   - `/health`;
   - fluxo MCP com token local/OpenBao;
   - fluxo OAuth ChatGPT web completo (DCR → authorize → callback → token →
     refresh → userinfo);
   - tools `list_files`/`read_file`/`run_shell` (timeout, truncamento,
     `root_policy`, `access_groups`);
   - TLS com o certificado real (`openssl s_client -connect host:porta`).
4. **Shadow/paridade em tráfego real** (pendente, opcional): proxy reverso ou
   cliente de teste enviando as mesmas chamadas ao Python e ao Go e comparando
   status/campos (sem `Server` header e sem texto de erro de SO).
5. **Cutover** (não autorizado nesta tarefa): revisão do pai, janela de
   manutenção, troca do unit systemd do Python pelo binário Go, `ExecStart` com
   `--config /etc/mcp-shell/config.json`, verificação de `/health` e do fluxo
   OAuth. Manter o Python instalado como rollback imediato (mesma porta exige
   parar um e subir o outro; rollback = inverter o unit).
6. **Pós-cutover**: observar logs JSON (stderr/stdout), erros 401/502, latência
   e memória; comparar com baseline registrado em `VALIDATION.md`.

## systemd hardening sugerido (para a fase de cutover)

```ini
[Service]
User=mcp-shell
Group=mcp-shell
ExecStartPre=/usr/local/bin/mcp-shell-go --config /etc/mcp-shell/config.json --check
ExecStart=/usr/local/bin/mcp-shell-go --config /etc/mcp-shell/config.json
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
MemoryDenyWriteExecute=true
CapabilityBoundingSet=
AmbientCapabilities=
# run_shell precisa de /bin/bash e leitura do filesystem conforme política;
# o Python original rodava como root no DC. O hardening acima é o alvo a
# validar em homologação; não aplicar sem testar as ferramentas.
```

Observações de compatibilidade operacional:

- Estado OAuth (`clients`, `pending`, `codes`, `tokens`, `refresh`) é em
  memória, igual ao Python: reinício exige novo DCR/login no ChatGPT.
- Logs vão para stderr (server) e stdout (oauth); o unit deve capturar ambos
  (`StandardOutput=journal`, `StandardError=journal`).
- TLS é terminado pelo próprio binário quando `tls_cert`/`tls_key` estão no
  config (como no Python); não requer proxy.
- Porta, rotas, health e formato de mensagem são os do original; não há
  endpoint novo.
- Nenhum arquivo do Python foi modificado ou removido; nenhum segredo foi
  copiado para o repositório.

## Rollback

- Manter `/opt/mcp-shell` (Python) e o unit original intactos até a aprovação
  final; se o cutover for feito com substituição do `ExecStart`, o rollback é
  restaurar o unit antigo e reiniciar (o estado OAuth é volátil nos dois).
- Guardar `evidence/bench-run*.json` e `evidence/parity-probe.txt` como
  baseline de comparação para a homologação.
