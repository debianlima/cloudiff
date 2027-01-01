"""P2 — executor real de schedules em sandbox systemd (sem rede, sem host).

O timer ``cloudiff-p2-schedules`` roda como root; para que um schedule criado
por um maintainer do projeto não vire execução livre no host, cada comando é
executado num unit transiente ``systemd-run`` com:

* ``PrivateNetwork=yes`` (só loopback), ``PrivateDevices=yes``;
* ``ProtectSystem=strict`` + ``ProtectHome=yes``;
* ``InaccessiblePaths`` para ``/etc/cloudif``, ``/var/lib/cloudif``,
  ``/srv/cloudif``, ``/etc/cloudiff-v2``, ``/root``, ``/home``;
* usuário ``nobody`` (65534), diretório de trabalho próprio do projeto
  (``$CLOUDIF_P2_SCHEDULER_ROOT/<slug>``), único caminho gravável;
* limites de memória/CPU/tarefas e timeout curto.

Nada do ambiente do portal é repassado ao filho. Falha do sandbox é registrada
como execução ``failed`` (nunca cai para shell no host).
"""
from __future__ import annotations

import os
import re
import shutil
import subprocess
import uuid
from pathlib import Path
from typing import Any

SCHEDULER_ROOT = os.environ.get("CLOUDIF_P2_SCHEDULER_ROOT", "/var/lib/cloudiff-p2/scheduler")
SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,62}$")
INACCESSIBLE = (
    "/etc/cloudif",
    "/var/lib/cloudif",
    "/srv/cloudif",
    "/etc/cloudiff-v2",
)
NORMAL_TIMEOUT = 60
MAX_OUTPUT = 4000


def _workdir(schedule: dict[str, Any]) -> Path:
    slug = str(schedule.get("project_slug") or "").strip()
    if not SLUG_RE.match(slug) or ".." in slug:
        slug = "_invalid"
    root = Path(SCHEDULER_ROOT)
    target = root / slug
    root.mkdir(parents=True, exist_ok=True, mode=0o755)
    target.mkdir(parents=True, exist_ok=True)
    try:
        os.chown(target, 65534, 65534)
        os.chmod(target, 0o700)
    except (PermissionError, OSError):
        # quando não é root (testes locais), mantém o diretório utilizável
        pass
    return target


def _command_property(name: str, value: str) -> list[str]:
    # systemd-run aceita --property=Chave=valor; valores com vírgula/espaço são
    # passados como um único argv (sem shell), então não há injeção.
    return [f"--property={name}={value}"]


def sandbox_executor(schedule: dict[str, Any]) -> dict[str, Any]:
    """Run one schedule command inside a transient systemd sandbox unit."""
    shell = str(schedule.get("shell") or "sh").strip().lower()
    if shell not in ("sh", "bash"):
        return {"exit_code": 126, "output": "invalid_shell"}
    command = str(schedule.get("command") or "").strip()
    if not command or len(command) > 4000:
        return {"exit_code": 126, "output": "invalid_command"}
    runner = shutil.which("systemd-run")
    if not runner:
        return {"exit_code": 127, "output": "executor_unavailable:systemd-run"}
    workdir = _workdir(schedule)
    unit = "cloudiff-p2-sched-" + uuid.uuid4().hex[:16]
    argv: list[str] = [
        runner, "--quiet", "--wait", "--pipe", "--collect", f"--unit={unit}",
        "--property=Type=oneshot",
        "--property=PrivateNetwork=yes",
        "--property=PrivateDevices=yes",
        "--property=ProtectSystem=strict",
        "--property=ProtectHome=yes",
        "--property=NoNewPrivileges=yes",
        "--property=ProtectKernelTunables=yes",
        "--property=ProtectKernelModules=yes",
        "--property=ProtectControlGroups=yes",
        "--property=RestrictSUIDSGID=yes",
        "--property=LockPersonality=yes",
        "--property=MemoryMax=256M",
        "--property=CPUQuota=50%",
        "--property=TasksMax=64",
        f"--property=TimeoutStartSec={NORMAL_TIMEOUT}",
        f"--property=WorkingDirectory={workdir}",
        f"--property=ReadWritePaths={workdir}",
        "--property=InaccessiblePaths=" + " ".join(INACCESSIBLE),
        "--uid=nobody",
        "/bin/" + shell, "-c", command,
    ]
    try:
        proc = subprocess.run(
            argv, capture_output=True, text=True, timeout=NORMAL_TIMEOUT + 15,
            env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LANG": "C.UTF-8"},
        )
        output = ((proc.stdout or "") + (proc.stderr or ""))[-MAX_OUTPUT:]
        return {"exit_code": int(proc.returncode), "output": output}
    except subprocess.TimeoutExpired:
        try:
            subprocess.run(["systemctl", "stop", unit], capture_output=True, timeout=10)
        except Exception:
            pass
        return {"exit_code": 124, "output": "executor_timeout"}
    except Exception as exc:  # never fall back to host shell
        return {"exit_code": 125, "output": f"executor_error:{type(exc).__name__}"}


def build_executor(name: str = "sandbox"):
    """Return an executor callable for schedules.run_due (None keeps dry-run)."""
    choice = str(name or "sandbox").strip().lower()
    if choice in ("", "none", "off"):
        return None
    if choice == "sandbox":
        return sandbox_executor
    raise ValueError(f"executor inválido: {name!r}")
