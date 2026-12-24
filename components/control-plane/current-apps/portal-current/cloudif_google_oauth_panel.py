"""Subpainel Google OAuth por projeto do CloudIFF Portal.

Grava GOOGLE_CLIENT_ID (valor publico) e GOOGLE_CLIENT_SECRET (referencia de
segredo no cofre do controlador) no ambiente escolhido do projeto. O caminho
preview/ensure le esse ambiente ao materializar os slots de branch, portanto
configurar aqui vale para todas as previews do projeto.

Nunca devolve o segredo: o status informa apenas "configurado" e a data.
"""
from __future__ import annotations

import html as _html
import json
import sqlite3
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

PORTAL_DB = Path("/var/lib/cloudif/portal/cloudif-portal.db")
CONFIG_ENV = Path("/etc/cloudif/project-config-controller.env")
CONFIG_URL = "http://127.0.0.1:18219"
CLIENT_ID_NAME = "GOOGLE_CLIENT_ID"
CLIENT_SECRET_NAME = "GOOGLE_CLIENT_SECRET"
ENVIRONMENTS = ("preview", "homologation", "production")
DEFAULT_ENVIRONMENT = "preview"


class GooglePanelError(RuntimeError):
    pass


def _env_file(path):
    values = {}
    try:
        for line in Path(path).read_text(encoding="utf-8", errors="ignore").splitlines():
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            values[key.strip()] = value.strip().strip('"\'')
    except OSError:
        pass
    return values


def _token():
    token = _env_file(CONFIG_ENV).get("CLOUDIF_PROJECT_CONFIG_TOKEN", "")
    if not token:
        raise GooglePanelError("project_config_token_missing")
    return token


def _call(method, path, body=None, timeout=30):
    data = None if body is None else json.dumps(body, separators=(",", ":")).encode("utf-8")
    headers = {"Authorization": "Bearer " + _token(), "Accept": "application/json"}
    if data is not None:
        headers["Content-Type"] = "application/json"
    request = urllib.request.Request(CONFIG_URL + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, json.loads(response.read().decode("utf-8") or "{}")
    except urllib.error.HTTPError as exc:
        try:
            return exc.code, json.loads(exc.read().decode("utf-8") or "{}")
        except Exception:
            return exc.code, {}
    except Exception as exc:
        raise GooglePanelError("config_controller_unreachable") from exc


def _quote(slug):
    return urllib.parse.quote(str(slug), safe="")


def _error_code(data):
    error = data.get("error") if isinstance(data, dict) else None
    if isinstance(error, dict):
        return str(error.get("code") or error.get("message") or "")
    return str(error or "")


def _environment_url(slug, environment):
    return (
        "/v1/projects/" + _quote(slug) + "/environment?"
        + urllib.parse.urlencode({"environment": environment, "includeValues": "false"})
    )


def _read_environment(slug, environment):
    code, data = _call("GET", _environment_url(slug, environment))
    if code // 100 != 2 or data.get("ok") is not True:
        raise GooglePanelError(_error_code(data) or "environment_unavailable")
    return data


def _authorize(slug, user):
    import cloudif_portal_publications as publications

    con = sqlite3.connect(str(PORTAL_DB))
    con.row_factory = sqlite3.Row
    try:
        publications._ensure_schema(con)
        project = publications._project_allowed(con, slug, user)
    finally:
        con.close()
    if not project:
        raise PermissionError("Projeto nao encontrado ou sem permissao.")


def project_number(slug):
    try:
        con = sqlite3.connect("file:" + str(PORTAL_DB) + "?mode=ro", uri=True)
        try:
            row = con.execute(
                "select public_number from project_public_ids where project_slug=?", (slug,)
            ).fetchone()
        finally:
            con.close()
        return int(row[0]) if row else 0
    except Exception:
        return 0


def redirect_uris(slug):
    number = project_number(slug)
    if not number:
        return []
    uris = []
    for index in range(1, 8):
        uris.append(
            "https://%d-w%d-preview.cloudiff.duckdns.org/api/auth/google/callback" % (number, index)
        )
    return uris


def online_slots(slug):
    try:
        con = sqlite3.connect("file:" + str(PORTAL_DB) + "?mode=ro", uri=True)
        try:
            rows = con.execute(
                "select slot, status, url from project_preview_slots where project_slug=? order by slot",
                (slug,),
            ).fetchall()
        finally:
            con.close()
        return [
            {"slot": "W%s" % row[0], "status": str(row[1] or ""), "url": str(row[2] or "")}
            for row in rows
        ]
    except Exception:
        return []


def status(slug, user=None, environment=DEFAULT_ENVIRONMENT):
    if user is not None:
        _authorize(slug, user)
    data = _read_environment(slug, environment)
    entries = data.get("entries") or []
    by_name = {
        str(entry.get("name") or ""): entry
        for entry in entries
        if isinstance(entry, dict)
    }
    client_id = by_name.get(CLIENT_ID_NAME) or {}
    client_secret = by_name.get(CLIENT_SECRET_NAME) or {}
    return {
        "ok": True,
        "project": slug,
        "environment": data.get("environment") or environment,
        "revision": int(data.get("revision") or 0),
        "clientIdConfigured": bool(client_id.get("configured")),
        "clientIdUpdatedAt": client_id.get("updatedAt"),
        "clientIdUpdatedBy": client_id.get("updatedBy"),
        "clientSecretConfigured": bool(
            client_secret.get("referenceConfigured") or client_secret.get("configured")
        ),
        "clientSecretUpdatedAt": client_secret.get("updatedAt"),
        "clientSecretUpdatedBy": client_secret.get("updatedBy"),
        "redirectUris": redirect_uris(slug),
        "slots": online_slots(slug),
        "secretsExposed": False,
    }


def save(slug, user, client_id="", client_secret="", environment=DEFAULT_ENVIRONMENT):
    _authorize(slug, user)
    environment = str(environment or DEFAULT_ENVIRONMENT).strip().lower()
    if environment not in ENVIRONMENTS:
        raise GooglePanelError("invalid_environment")
    client_id = str(client_id or "").strip()
    client_secret = str(client_secret or "").strip()
    if not client_id and not client_secret:
        raise GooglePanelError("nothing_to_save")
    if client_id and not (10 <= len(client_id) <= 255):
        raise GooglePanelError("invalid_client_id")
    if client_secret and not (8 <= len(client_secret) <= 512):
        raise GooglePanelError("invalid_client_secret")
    actor = str(user.get("username") or "portal")[:128]
    saved = []
    revision = int(_read_environment(slug, environment).get("revision") or 0)
    if client_id:
        changes = [{"operation": "upsert", "name": CLIENT_ID_NAME, "service": "", "value": client_id}]
        code, plan = _call(
            "POST",
            "/v1/projects/" + _quote(slug) + "/environment/change/plan",
            {
                "environment": environment,
                "expectedRevision": revision,
                "changes": changes,
                "actor": actor,
                "ttlSeconds": 900,
            },
        )
        if code // 100 != 2 or plan.get("ok") is not True:
            raise GooglePanelError(_error_code(plan) or "plan_failed")
        code, applied = _call(
            "POST",
            "/v1/projects/" + _quote(slug) + "/environment/change/apply",
            {
                "planDigest": str(plan.get("planDigest") or ""),
                "expectedRevision": revision,
                "approved": True,
                "actor": actor,
            },
        )
        if code // 100 != 2 or applied.get("ok") is not True:
            raise GooglePanelError(_error_code(applied) or "apply_failed")
        saved.append("client_id")
        revision = int(_read_environment(slug, environment).get("revision") or revision + 1)
    if client_secret:
        code, staged = _call(
            "POST",
            "/v1/projects/" + _quote(slug) + "/environment/secrets/stage",
            {
                "environment": environment,
                "service": "",
                "name": CLIENT_SECRET_NAME,
                "secretValue": client_secret,
                "actor": actor,
                "ttlSeconds": 900,
            },
        )
        if code // 100 != 2 or staged.get("ok") is not True:
            raise GooglePanelError(_error_code(staged) or "secret_stage_failed")
        stage_id = str(staged.get("stageId") or "")
        code, plan = _call(
            "POST",
            "/v1/projects/" + _quote(slug) + "/environment/secrets/rotate/plan",
            {
                "stageId": stage_id,
                "expectedRevision": revision,
                "actor": actor,
                "reason": "google-oauth-panel",
                "ttlSeconds": 900,
            },
        )
        if code // 100 != 2 or plan.get("ok") is not True:
            raise GooglePanelError(_error_code(plan) or "secret_plan_failed")
        code, applied = _call(
            "POST",
            "/v1/projects/" + _quote(slug) + "/environment/secrets/rotate/apply",
            {
                "planDigest": str(plan.get("planDigest") or ""),
                "stageId": stage_id,
                "expectedRevision": revision,
                "approved": True,
                "actor": actor,
            },
        )
        if code // 100 != 2 or applied.get("ok") is not True:
            raise GooglePanelError(_error_code(applied) or "secret_apply_failed")
        saved.append("client_secret")
    result = status(slug, None, environment)
    result["saved"] = saved
    result["actor"] = actor
    return result


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def test(slug, user, url=""):
    _authorize(slug, user)
    target = str(url or "").strip()
    if not target:
        slots = online_slots(slug)
        for slot in slots:
            status = str(slot.get("status") or "").lower()
            if slot.get("url") and any(key in status for key in ("online", "running", "ready")):
                target = slot["url"]
                break
        if not target:
            for slot in slots:
                if slot.get("url"):
                    target = slot["url"]
                    break
    if not target:
        raise GooglePanelError("preview_url_missing")
    parsed = urllib.parse.urlparse(target)
    if parsed.scheme != "https" or not parsed.hostname or not parsed.hostname.endswith(
        ".cloudiff.duckdns.org"
    ):
        raise GooglePanelError("invalid_preview_url")
    probe = target.rstrip("/") + "/api/auth/google/start"
    opener = urllib.request.build_opener(_NoRedirect)
    location = ""
    code = 0
    try:
        response = opener.open(urllib.request.Request(probe, headers={"User-Agent": "CloudIFF-Portal"}), timeout=15)
        code = response.status
        location = response.headers.get("Location", "") or ""
    except urllib.error.HTTPError as exc:
        code = exc.code
        try:
            location = exc.headers.get("Location", "") or ""
        except Exception:
            location = ""
    except Exception as exc:
        raise GooglePanelError("preview_unreachable") from exc
    google = "accounts.google.com" in location
    return {
        "ok": bool(code in (301, 302, 303, 307, 308) and google),
        "status": code,
        "googleRedirect": google,
        "url": target,
        "secretsExposed": False,
    }


_CSS = """
<style>
.gop-card{--gop-border:#d5e0d8;border:1px solid var(--gop-border);border-radius:16px;padding:20px;margin:18px 0;background:var(--surface,#fff);color:inherit}
.gop-head{display:flex;gap:12px;align-items:flex-start;justify-content:space-between;flex-wrap:wrap}
.gop-head h2{margin:0;font-size:1.15rem}
.gop-head p{margin:4px 0 0;opacity:.75;font-size:.9rem}
.gop-pill{border-radius:999px;padding:4px 10px;font-size:.78rem;font-weight:600;border:1px solid currentColor}
.gop-pill.ok{color:#14733f}.gop-pill.missing{color:#9a5b00}
.gop-steps{margin:16px 0;padding-left:18px;font-size:.9rem;line-height:1.55}
.gop-steps li{margin-bottom:6px}
.gop-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(260px,1fr));gap:14px;margin-top:12px}
.gop-field{display:flex;flex-direction:column;gap:6px;font-size:.85rem}
.gop-field input,.gop-field select{padding:9px 10px;border-radius:10px;border:1px solid #c7d2cb;background:transparent;color:inherit;font:inherit}
.gop-actions{display:flex;gap:10px;flex-wrap:wrap;margin-top:16px}
.gop-btn{border-radius:10px;padding:9px 16px;border:1px solid #14733f;background:#14733f;color:#fff;font-weight:600;cursor:pointer}
.gop-btn.secondary{background:transparent;color:inherit;border-color:#9db3a5}
.gop-btn:disabled{opacity:.55;cursor:progress}
.gop-note{font-size:.82rem;opacity:.8;margin-top:10px}
.gop-uris{font-family:ui-monospace,monospace;font-size:.8rem;margin:8px 0 0;padding-left:18px;word-break:break-all}
.gop-msg{margin-top:12px;font-size:.88rem;padding:10px 12px;border-radius:10px;display:none}
.gop-msg.ok{display:block;background:#e7f5ec;color:#14532d}
.gop-msg.err{display:block;background:#fdecec;color:#7f1d1d}
</style>
"""


def _esc(value):
    return _html.escape("" if value is None else str(value), quote=True)


def card(slug, tenant, actor, csrf):
    slug = str(slug or "")
    if not slug:
        return ""
    base = "/cloudiff/portal/api/projects/" + urllib.parse.quote(slug, safe="") + "/google-oauth"
    config = json.dumps(
        {"slug": slug, "csrf": str(csrf or ""), "base": base}, ensure_ascii=False
    )
    uris = redirect_uris(slug)
    uris_html = "".join("<li><code>%s</code></li>" % _esc(uri) for uri in uris) or (
        "<li>Projeto sem numero publico; abra a aba Publicacao para provisionar.</li>"
    )
    return (
        _CSS
        + '<section class="gop-card" data-google-oauth-panel>'
        + '<div class="gop-head"><div><h2>Google (login OAuth)</h2>'
        + '<p>Uma configuracao por projeto. Vale para todas as previews quando o slot for recriado.</p></div>'
        + '<span class="gop-pill missing" data-gop-pill>Verificando...</span></div>'
        + '<ol class="gop-steps">'
        + '<li>No <strong>Google Cloud Console</strong> &rarr; APIs e servicos &rarr; Credenciais, crie um '
        + '<strong>ID do cliente OAuth</strong> do tipo <strong>Aplicativo da Web</strong>.</li>'
        + '<li>Em <strong>URIs de redirecionamento autorizados</strong>, cadastre exatamente os enderecos abaixo '
        + '(o Google nao aceita curinga; cada slot tem o seu).</li>'
        + '<li>Copie o <strong>Client ID</strong> e o <strong>Client Secret</strong> e cole nos campos. '
        + 'O segredo vai para o cofre do controlador e nunca volta para a tela.</li>'
        + '<li>Salve. Depois use <strong>Publicar &rarr; Previews &rarr; Recriar (mesma URL)</strong> em cada slot '
        + 'para o container nascer com as variaveis.</li>'
        + '</ol>'
        + '<ul class="gop-uris">' + uris_html + '</ul>'
        + '<div class="gop-grid">'
        + '<label class="gop-field"><span>Client ID</span>'
        + '<input type="text" autocomplete="off" spellcheck="false" data-gop-client-id placeholder="000000000000-xxxx.apps.googleusercontent.com"></label>'
        + '<label class="gop-field"><span>Client Secret (novo ou rotacao)</span>'
        + '<input type="password" autocomplete="new-password" data-gop-client-secret placeholder="GOCSPX-..."></label>'
        + '<label class="gop-field"><span>Ambiente</span>'
        + '<select data-gop-environment><option value="preview" selected>Preview (todos os slots)</option>'
        + '<option value="homologation">Homologacao</option>'
        + '<option value="production">Producao</option></select></label>'
        + '</div>'
        + '<div class="gop-actions">'
        + '<button type="button" class="gop-btn" data-gop-save>Salvar e aplicar no ambiente</button>'
        + '<button type="button" class="gop-btn secondary" data-gop-test>Testar /start no Preview</button>'
        + '<button type="button" class="gop-btn secondary" data-gop-refresh>Atualizar status</button>'
        + '</div>'
        + '<p class="gop-note" data-gop-status>Client ID: - &middot; Client Secret: - &middot; revisao -</p>'
        + '<div class="gop-msg" data-gop-msg></div>'
        + '</section>'
        + "<script>(function(){var cfg=" + config + ";var root=document.currentScript.closest('.gop-card');"
        + "if(!root){return}var pill=root.querySelector('[data-gop-pill]'),note=root.querySelector('[data-gop-status]'),msg=root.querySelector('[data-gop-msg]');"
        + "function say(text,kind){msg.textContent=text||'';msg.className='gop-msg'+(kind?' '+kind:'')}"
        + "function headers(){return {'Accept':'application/json','Content-Type':'application/json','X-CSRF-Token':cfg.csrf}}"
        + "function paint(d){var ok=d.clientIdConfigured&&d.clientSecretConfigured;pill.textContent=ok?'Configurado':(d.clientIdConfigured?'Falta o segredo':'Nao configurado');"
        + "pill.className='gop-pill '+(ok?'ok':'missing');"
        + "note.textContent='Client ID: '+(d.clientIdConfigured?'configurado em '+(d.clientIdUpdatedAt||'-'):'nao configurado')+' \\u00b7 Client Secret: '+(d.clientSecretConfigured?'configurado em '+(d.clientSecretUpdatedAt||'-'):'nao configurado')+' \\u00b7 revisao '+d.revision;}"
        + "function load(){say('');var env=root.querySelector('[data-gop-environment]').value;fetch(cfg.base+'/status',{method:'POST',credentials:'same-origin',headers:headers(),body:JSON.stringify({environment:env})}).then(function(r){return r.json()}).then(function(d){if(d&&d.ok){paint(d)}else{say('Falha ao ler o ambiente: '+((d&&d.error&&(d.error.code||d.error))||'erro'),'err')}}).catch(function(){say('Falha de rede ao ler o ambiente.','err')})}"
        + "function setEnv(){var e=root.querySelector('[data-gop-environment]').value;load()}"
        + "root.querySelector('[data-gop-environment]').addEventListener('change',setEnv);"
        + "root.querySelector('[data-gop-refresh]').addEventListener('click',load);"
        + "root.querySelector('[data-gop-save]').addEventListener('click',function(){var b=this;var cid=root.querySelector('[data-gop-client-id]').value.trim();var sec=root.querySelector('[data-gop-client-secret]').value;if(!cid&&!sec){say('Informe o Client ID e/ou o Client Secret.','err');return}"
        + "b.disabled=true;say('Salvando e aplicando...');"
        + "fetch(cfg.base+'/save',{method:'POST',credentials:'same-origin',headers:headers(),body:JSON.stringify({clientId:cid,clientSecret:sec,environment:root.querySelector('[data-gop-environment]').value})}).then(function(r){return r.json()}).then(function(d){if(d&&d.ok){root.querySelector('[data-gop-client-secret]').value='';say('Salvo: '+(d.saved||[]).join(', ')+'. Recrie os slots para aplicar no container.','ok');paint(d)}else{say('Falha: '+((d&&d.error&&(d.error.code||d.error.message))||'erro'),'err')}}).catch(function(){say('Falha de rede ao salvar.','err')}).finally(function(){b.disabled=false})});"
        + "root.querySelector('[data-gop-test]').addEventListener('click',function(){var b=this;b.disabled=true;say('Testando /api/auth/google/start...');"
        + "fetch(cfg.base+'/test',{method:'POST',credentials:'same-origin',headers:headers(),body:JSON.stringify({})}).then(function(r){return r.json()}).then(function(d){if(d&&d.ok){say('OK: o Preview respondeu '+d.status+' e redirecionou ao Google.','ok')}else{say('Ainda indisponivel: HTTP '+((d&&d.status)||'?')+'. Se o status for 503, recrie o slot; se for 400 no Google, confira as URIs de redirecionamento.','err')}}).catch(function(){say('Falha de rede ao testar o Preview.','err')}).finally(function(){b.disabled=false})});"
        + "load();})();</script>"
    )


# ===== Painel em abas (v2) — substitui a versao de coluna unica =====
import hashlib as _hashlib
import time as _time

_TAB_CSS = '<style>\n.gop-card{--gop-border:var(--border,#d7e2da);--gop-control-border:#7b9184;--gop-surface:var(--surface,#fff);--gop-paper:var(--paper,#f7faf8);--gop-text:var(--text,#16211b);--gop-muted:var(--muted,#5c6b62);--gop-accent:var(--accent,#14733f);--gop-accent-soft:rgba(20,115,63,.10);--gop-on-accent:#fff;--gop-ok:#15803d;--gop-warn:#a16207;--gop-err:#b91c1c;display:block;margin:18px 0;padding:20px clamp(14px,2vw,24px) 22px;border:1px solid var(--gop-border);border-radius:16px;background:var(--gop-surface);color:var(--gop-text);font-size:.95rem;line-height:1.5;color-scheme:light}\n.gop-card *,.gop-card *::before,.gop-card *::after{box-sizing:border-box}\n.gop-card .gop-head{display:flex;align-items:flex-start;justify-content:space-between;gap:10px 18px;flex-wrap:wrap}\n.gop-card .gop-head-text{min-width:0;flex:1 1 320px}\n.gop-card .gop-title{margin:0;font-size:1.12rem;line-height:1.3;letter-spacing:-.01em}\n.gop-card .gop-sub{margin:4px 0 0;max-width:64ch;font-size:.85rem;color:var(--gop-muted)}\n.gop-card .gop-head-meta{display:flex;flex-direction:column;align-items:flex-end;gap:5px;margin-left:auto}\n.gop-card .gop-meta{font-size:.75rem;color:var(--gop-muted);white-space:nowrap}\n.gop-card .gop-pill{display:inline-flex;align-items:center;gap:6px;padding:4px 10px;border:1px solid var(--gop-border);border-radius:999px;background:var(--gop-paper);color:var(--gop-muted);font-size:.75rem;font-weight:700;line-height:1.4;white-space:nowrap}\n.gop-card .gop-pill::before{content:"";width:7px;height:7px;border-radius:50%;background:currentColor}\n.gop-card .gop-pill.is-ok{color:var(--gop-ok);border-color:currentColor;background:rgba(21,128,61,.10)}\n.gop-card .gop-pill.is-warn{color:var(--gop-warn);border-color:currentColor;background:rgba(161,98,7,.10)}\n.gop-card .gop-pill.is-off{color:var(--gop-muted)}\n.gop-card .gop-tabs{display:flex;gap:2px;margin:16px 0 0;border-bottom:1px solid var(--gop-border);overflow-x:auto;overscroll-behavior-x:contain;scrollbar-width:none}\n.gop-card .gop-tabs::-webkit-scrollbar{display:none}\n.gop-card .gop-tab{display:inline-flex;align-items:center;gap:8px;flex:0 0 auto;appearance:none;margin:0 0 -1px;padding:10px 12px;border:0;border-bottom:2px solid transparent;border-radius:10px 10px 0 0;background:transparent;color:var(--gop-muted);font:inherit;font-size:.9rem;font-weight:600;line-height:1.2;cursor:pointer;white-space:nowrap;transition:background-color .15s}\n.gop-card .gop-tab:hover{color:var(--gop-text);background:var(--gop-paper)}\n.gop-card .gop-tab[aria-selected="true"]{color:var(--gop-accent);border-bottom-color:var(--gop-accent);background:var(--gop-accent-soft)}\n.gop-card .gop-tab[aria-selected="true"]:hover{color:var(--gop-accent);background:var(--gop-accent-soft)}\n.gop-card .gop-tab:focus-visible{outline:2px solid var(--gop-accent);outline-offset:-2px}\n.gop-card .gop-tab-step{display:inline-flex;align-items:center;justify-content:center;width:18px;height:18px;border:1px solid currentColor;border-radius:50%;font-size:.68rem;font-weight:700;line-height:1;opacity:.8}\n.gop-card .gop-panel{padding:18px 0 0}\n.gop-card .gop-panel[hidden]{display:none!important}\n.gop-card .gop-panel:focus{outline:none}\n.gop-card .gop-lead{margin:0 0 16px;max-width:72ch;font-size:.87rem;color:var(--gop-muted)}\n.gop-card .gop-lead strong{color:var(--gop-text);font-weight:600}\n.gop-card .gop-lead code{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.85em;padding:1px 5px;border-radius:5px;background:var(--gop-paper);overflow-wrap:anywhere}\n.gop-card .gop-form{display:grid;grid-template-columns:minmax(0,1fr);gap:14px;max-width:720px;align-items:start}\n.gop-card .gop-field{display:flex;flex-direction:column;gap:6px;min-width:0}\n.gop-card .gop-field--wide{grid-column:1/-1}\n.gop-card .gop-field-label{font-size:.82rem;font-weight:600;color:var(--gop-text)}\n.gop-card .gop-field input,.gop-card .gop-field select{width:100%;margin:0;padding:9px 11px;border:1px solid var(--gop-control-border);border-radius:10px;background:var(--gop-paper);color:var(--gop-text);font:inherit;font-size:.9rem;line-height:1.4}\n.gop-card .gop-field input::placeholder{color:var(--gop-muted);opacity:1}\n.gop-card .gop-field input:hover,.gop-card .gop-field select:hover{border-color:var(--gop-muted)}\n.gop-card .gop-field input:focus,.gop-card .gop-field select:focus{outline:2px solid var(--gop-accent);outline-offset:1px;border-color:var(--gop-accent)}\n.gop-card .gop-hint{margin:0;font-size:.8rem;line-height:1.45;color:var(--gop-muted)}\n.gop-card .gop-actions{display:flex;align-items:center;gap:10px;flex-wrap:wrap;margin:18px 0 0}\n.gop-card .gop-btn{display:inline-flex;align-items:center;justify-content:center;gap:8px;margin:0;padding:9px 16px;border:1px solid var(--gop-accent);border-radius:10px;background:var(--gop-accent);color:var(--gop-on-accent);font:inherit;font-size:.88rem;font-weight:600;line-height:1.2;cursor:pointer;transition:background-color .15s,color .15s,border-color .15s}\n.gop-card .gop-btn:focus-visible{outline:2px solid var(--gop-accent);outline-offset:2px}\n.gop-card .gop-btn.secondary{background:transparent;border-color:var(--gop-control-border);color:var(--gop-text)}\n.gop-card .gop-btn.secondary:hover{background:var(--gop-paper);border-color:var(--gop-accent);color:var(--gop-accent)}\n.gop-card .gop-btn-sm{padding:6px 11px;font-size:.8rem}\n.gop-card .gop-btn:disabled{opacity:.55;cursor:progress}\n.gop-card .gop-msg{margin:14px 0 0;padding:0;border:1px solid transparent;border-radius:10px;font-size:.85rem;line-height:1.5}\n.gop-card .gop-msg:empty{display:none}\n.gop-card .gop-msg.is-note,.gop-card .gop-msg.is-ok,.gop-card .gop-msg.is-err{padding:10px 12px}\n.gop-card .gop-msg.is-note{background:var(--gop-paper);border-color:var(--gop-border);color:var(--gop-text)}\n.gop-card .gop-msg.is-ok{background:rgba(21,128,61,.10);border-color:rgba(21,128,61,.35);border-left:3px solid var(--gop-ok);color:var(--gop-text)}\n.gop-card .gop-msg.is-err{background:rgba(185,28,28,.09);border-color:rgba(185,28,28,.32);border-left:3px solid var(--gop-err);color:var(--gop-text)}\n.gop-card .gop-details{margin:18px 0 0;border:1px solid var(--gop-border);border-radius:12px;background:var(--gop-paper)}\n.gop-card .gop-details>summary{padding:10px 14px;border-radius:12px;font-size:.83rem;font-weight:600;list-style-position:inside;cursor:pointer}\n.gop-card .gop-details[open]>summary{border-bottom:1px solid var(--gop-border);border-radius:12px 12px 0 0}\n.gop-card .gop-details>summary:hover{color:var(--gop-accent)}\n.gop-card .gop-details>summary:focus-visible{outline:2px solid var(--gop-accent);outline-offset:-2px}\n.gop-card .gop-steps{margin:0;padding:12px 18px 14px 34px;font-size:.83rem;line-height:1.6;color:var(--gop-muted)}\n.gop-card .gop-steps li+li{margin-top:6px}\n.gop-card .gop-steps strong{color:var(--gop-text);font-weight:600}\n.gop-card .gop-toolbar{display:flex;align-items:center;gap:12px;flex-wrap:wrap;margin:0 0 10px}\n.gop-card .gop-uris{list-style:none;margin:0;padding:0;display:grid;gap:8px}\n.gop-card .gop-uri{display:flex;flex-wrap:wrap;align-items:center;gap:6px 10px;padding:8px 10px;border:1px solid var(--gop-border);border-radius:10px;background:var(--gop-paper)}\n.gop-card .gop-uri-slot{flex:0 0 auto;font-size:.72rem;font-weight:700;letter-spacing:.04em;color:var(--gop-muted)}\n.gop-card .gop-uri code{flex:1 1 240px;min-width:0;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.78rem;line-height:1.45;color:var(--gop-text);overflow-wrap:anywhere;word-break:break-word}\n.gop-card .gop-uri.is-empty{display:block;font-size:.82rem;color:var(--gop-muted);border-style:dashed}\n.gop-card .gop-copy{flex:0 0 auto;margin-left:auto;min-height:34px;padding:6px 11px;border:1px solid var(--gop-control-border);border-radius:8px;background:var(--gop-surface);color:var(--gop-text);font:inherit;font-size:.75rem;font-weight:600;line-height:1.3;cursor:pointer}\n.gop-card .gop-copy:hover{border-color:var(--gop-accent);color:var(--gop-accent)}\n.gop-card .gop-copy:focus-visible{outline:2px solid var(--gop-accent);outline-offset:2px}\n.gop-card .gop-kicker{margin:20px 0 8px;font-size:.72rem;font-weight:700;letter-spacing:.07em;text-transform:uppercase;color:var(--gop-muted)}\n.gop-card .gop-slots{list-style:none;margin:0;padding:0;display:grid;gap:6px}\n.gop-card .gop-slot{display:flex;flex-wrap:wrap;align-items:center;gap:6px 10px;padding:7px 10px;border:1px solid var(--gop-border);border-radius:9px;background:var(--gop-paper);font-size:.8rem}\n.gop-card .gop-slot-name{font-weight:700;min-width:2.2em}\n.gop-card .gop-slot code{flex:1 1 220px;min-width:0;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.76rem;color:var(--gop-muted);overflow-wrap:anywhere}\n.gop-card .gop-slot.is-empty{display:block;color:var(--gop-muted);border-style:dashed}\n.gop-card .gop-chip{flex:0 0 auto;padding:2px 7px;border:1px solid currentColor;border-radius:999px;font-size:.66rem;font-weight:700;letter-spacing:.04em;text-transform:uppercase;line-height:1.4}\n.gop-card .gop-chip.is-ok{color:var(--gop-ok)}\n.gop-card .gop-chip.is-off{color:var(--gop-muted)}\n@media (prefers-color-scheme:dark){\n:root:not([data-theme="light"]) .gop-card{--gop-border:var(--border,#2b3a32);--gop-control-border:#6b8a79;--gop-surface:var(--surface,#121a16);--gop-paper:var(--paper,#17211c);--gop-text:var(--text,#e7efe9);--gop-muted:var(--muted,#9fb1a6);--gop-accent:var(--accent,#4ade80);--gop-accent-soft:rgba(74,222,128,.12);--gop-on-accent:#06210f;--gop-ok:#4ade80;--gop-warn:#fbbf24;--gop-err:#f87171;color-scheme:dark}\n}\n:where([data-theme="dark"],.dark,.theme-dark) .gop-card{--gop-border:var(--border,#2b3a32);--gop-control-border:#6b8a79;--gop-surface:var(--surface,#121a16);--gop-paper:var(--paper,#17211c);--gop-text:var(--text,#e7efe9);--gop-muted:var(--muted,#9fb1a6);--gop-accent:var(--accent,#4ade80);--gop-accent-soft:rgba(74,222,128,.12);--gop-on-accent:#06210f;--gop-ok:#4ade80;--gop-warn:#fbbf24;--gop-err:#f87171;color-scheme:dark}\n@media (min-width:820px){\n.gop-card .gop-form{grid-template-columns:minmax(200px,.62fr) minmax(0,1.38fr);max-width:980px}\n}\n@media (max-width:560px){\n.gop-card .gop-head-meta{align-items:flex-start;margin-left:0;width:100%}\n.gop-card .gop-actions .gop-btn{flex:1 1 100%;min-height:42px}\n.gop-card .gop-field input,.gop-card .gop-field select{min-height:42px}\n.gop-card .gop-uri code{flex-basis:100%}\n.gop-card .gop-copy{padding:8px 12px;min-height:38px}\n.gop-card .gop-tab{padding:11px 12px}\n}\n@media (prefers-reduced-motion:reduce){\n.gop-card,.gop-card *{transition:none!important;animation:none!important}\n}\n@media (forced-colors:active){\n.gop-card .gop-tab[aria-selected="true"]{border-bottom-color:Highlight;color:Highlight}\n.gop-card .gop-btn,.gop-card .gop-copy{border:1px solid ButtonText}\n.gop-card .gop-pill,.gop-card .gop-chip{border-color:CanvasText}\n}\n</style>\n'
_TAB_HTML = '<section class="gop-card" data-google-oauth-panel data-gop-uid="__GOP_UID__" data-gop-base="__GOP_BASE__" data-gop-csrf="__GOP_CSRF__" aria-labelledby="gop-title-__GOP_UID__">\n  <div class="gop-head">\n    <div class="gop-head-text">\n      <h2 class="gop-title" id="gop-title-__GOP_UID__">Google (login OAuth)</h2>\n      <p class="gop-sub">Uma credencial por projeto. Aplicada ao ambiente escolhido; vale para todas as previews quando o slot for recriado.</p>\n    </div>\n    <div class="gop-head-meta">\n      <span class="gop-pill is-off" data-gop-pill role="status" aria-live="polite">Verificando...</span>\n      <span class="gop-meta" data-gop-meta>ambiente - &middot; rev. -</span>\n    </div>\n  </div>\n\n  <div class="gop-tabs" role="tablist" aria-label="Secoes do painel Google OAuth" aria-orientation="horizontal">\n    <button type="button" class="gop-tab" id="gop-tab-configure-__GOP_UID__" role="tab" aria-selected="true" aria-controls="gop-panel-configure-__GOP_UID__" tabindex="0" data-gop-tab="configure"><span class="gop-tab-step" aria-hidden="true">1</span><span>Configurar</span></button>\n    <button type="button" class="gop-tab" id="gop-tab-uris-__GOP_UID__" role="tab" aria-selected="false" aria-controls="gop-panel-uris-__GOP_UID__" tabindex="-1" data-gop-tab="uris"><span class="gop-tab-step" aria-hidden="true">2</span><span>URIs</span></button>\n    <button type="button" class="gop-tab" id="gop-tab-test-__GOP_UID__" role="tab" aria-selected="false" aria-controls="gop-panel-test-__GOP_UID__" tabindex="-1" data-gop-tab="test"><span class="gop-tab-step" aria-hidden="true">3</span><span>Testar</span></button>\n  </div>\n\n  <section class="gop-panel" id="gop-panel-configure-__GOP_UID__" role="tabpanel" aria-labelledby="gop-tab-configure-__GOP_UID__" data-gop-panel="configure">\n    <p class="gop-lead">Cole as credenciais criadas no <strong>Google Cloud Console</strong>. O segredo vai para o cofre do controlador e nunca volta para a tela.</p>\n    <div class="gop-form">\n      <div class="gop-field">\n        <label class="gop-field-label" for="gop-env-__GOP_UID__">Ambiente</label>\n        <select id="gop-env-__GOP_UID__" data-gop-environment>\n          <option value="preview" selected>Preview (W1-W7)</option>\n          <option value="homologation">Homologacao</option>\n          <option value="production">Producao</option>\n        </select>\n        <p class="gop-hint">O status e o salvamento usam este ambiente.</p>\n      </div>\n      <div class="gop-field">\n        <label class="gop-field-label" for="gop-client-id-__GOP_UID__">Client ID</label>\n        <input id="gop-client-id-__GOP_UID__" type="text" autocomplete="off" autocapitalize="off" spellcheck="false" placeholder="000000000000-xxxxxxxx.apps.googleusercontent.com" data-gop-client-id aria-describedby="gop-client-id-hint-__GOP_UID__">\n        <p class="gop-hint" id="gop-client-id-hint-__GOP_UID__" data-gop-client-id-hint>Verificando...</p>\n      </div>\n      <div class="gop-field gop-field--wide">\n        <label class="gop-field-label" for="gop-client-secret-__GOP_UID__">Client Secret</label>\n        <input id="gop-client-secret-__GOP_UID__" type="password" autocomplete="new-password" spellcheck="false" placeholder="GOCSPX-..." data-gop-client-secret aria-describedby="gop-client-secret-hint-__GOP_UID__">\n        <p class="gop-hint" id="gop-client-secret-hint-__GOP_UID__" data-gop-client-secret-hint>Verificando...</p>\n      </div>\n    </div>\n    <div class="gop-actions">\n      <button type="button" class="gop-btn" data-gop-save>Salvar e aplicar</button>\n      <button type="button" class="gop-btn secondary" data-gop-refresh>Atualizar status</button>\n    </div>\n    <p class="gop-msg" data-gop-msg="configure" role="status" aria-live="polite"></p>\n    <details class="gop-details">\n      <summary>Passo a passo no Google Cloud</summary>\n      <ol class="gop-steps">\n        <li>No <strong>Google Cloud Console</strong>, em <strong>Credenciais</strong>, crie um <strong>ID do cliente OAuth</strong> do tipo <strong>Aplicativo da Web</strong>.</li>\n        <li>Em <strong>URIs de redirecionamento autorizados</strong>, cadastre as URLs da aba <strong>URIs</strong>. O Google nao aceita curinga.</li>\n        <li>Copie o <strong>Client ID</strong> e o <strong>Client Secret</strong> para os campos acima e salve.</li>\n        <li>Em <strong>Publicar &rarr; Previews &rarr; Recriar (mesma URL)</strong>, recrie cada slot para o container nascer com as variaveis.</li>\n      </ol>\n    </details>\n  </section>\n\n  <section class="gop-panel" id="gop-panel-uris-__GOP_UID__" role="tabpanel" aria-labelledby="gop-tab-uris-__GOP_UID__" data-gop-panel="uris" hidden>\n    <p class="gop-lead">Copie cada URI abaixo para <strong>URIs de redirecionamento autorizados</strong>, no Google Cloud. O Google nao aceita curinga; cada slot tem a sua.</p>\n    <div class="gop-toolbar">\n      <button type="button" class="gop-btn secondary gop-btn-sm" data-gop-copy-all>Copiar todas</button>\n      <span class="gop-hint" data-gop-copy-status role="status" aria-live="polite"></span>\n    </div>\n    <ol class="gop-uris" data-gop-uri-list>__GOP_URIS__</ol>\n    <p class="gop-hint">Recriar um slot mantem a URL, entao esta lista continua valida depois de um redeploy.</p>\n  </section>\n\n  <section class="gop-panel" id="gop-panel-test-__GOP_UID__" role="tabpanel" aria-labelledby="gop-tab-test-__GOP_UID__" data-gop-panel="test" hidden>\n    <p class="gop-lead">O teste chama <code>/api/auth/google/start</code> no primeiro slot online e confere se a resposta redireciona para <code>accounts.google.com</code>. Nada sera gravado.</p>\n    <div class="gop-actions">\n      <button type="button" class="gop-btn" data-gop-test>Testar no preview</button>\n    </div>\n    <p class="gop-msg" data-gop-msg="test" role="status" aria-live="polite"></p>\n    <p class="gop-hint" data-gop-test-target></p>\n    <p class="gop-kicker">Slots de preview</p>\n    <ul class="gop-slots" data-gop-slots><li class="gop-slot is-empty">Carregando...</li></ul>\n    <details class="gop-details">\n      <summary>O teste falhou. E agora?</summary>\n      <ul class="gop-steps">\n        <li><strong>HTTP 503:</strong> o container subiu sem as variaveis. Recrie o slot em Publicar &rarr; Previews &rarr; Recriar (mesma URL).</li>\n        <li><strong>HTTP 400 / redirect_uri_mismatch:</strong> a URI cadastrada no Google nao confere. Copie da aba URIs.</li>\n        <li><strong>HTTP 404:</strong> o build publicado nao tem a rota de login Google.</li>\n      </ul>\n    </details>\n  </section>\n\n  <!-- __GOP_SCRIPT__ -->\n</section>\n'
_TAB_JS = '<script data-gop-for="__GOP_UID__">\n(function () {\n  \'use strict\';\n\n  var script = document.currentScript;\n  var root = null;\n\n  if (script) {\n    root = script.closest ? script.closest(\'.gop-card\') : null;\n    if (!root) {\n      var wanted = script.getAttribute(\'data-gop-for\');\n      if (wanted) {\n        var candidates = document.querySelectorAll(\'.gop-card[data-gop-uid]\');\n        for (var c = 0; c < candidates.length; c++) {\n          if (candidates[c].getAttribute(\'data-gop-uid\') === wanted) { root = candidates[c]; break; }\n        }\n      }\n    }\n    if (!root && script.parentElement) {\n      root = script.parentElement.querySelector(\'.gop-card\');\n    }\n  }\n  if (!root) {\n    var pending = document.querySelectorAll(\'.gop-card[data-google-oauth-panel]:not([data-gop-ready="1"])\');\n    if (pending.length) { root = pending[pending.length - 1]; }\n  }\n  if (!root) { return; }\n  if (root.getAttribute(\'data-gop-ready\') === \'1\') { return; }\n\n  function q(selector) { return root.querySelector(selector); }\n  function qa(selector) { return root.querySelectorAll(selector); }\n  function each(list, fn) { for (var i = 0; i < list.length; i++) { fn(list[i], i); } }\n  function say(box, text, kind) {\n    if (!box) { return; }\n    box.textContent = text || \'\';\n    box.className = \'gop-msg\' + (kind ? \' is-\' + kind : \'\');\n  }\n\n  var cfg = {\n    base: root.getAttribute(\'data-gop-base\') || \'\',\n    csrf: root.getAttribute(\'data-gop-csrf\') || \'\'\n  };\n  var configMsg = q(\'[data-gop-msg="configure"]\');\n\n  if (!cfg.base) {\n    say(configMsg, \'O painel nao recebeu a URL da API. Recarregue a tela; se o erro persistir, avise o suporte.\', \'err\');\n    root.setAttribute(\'data-gop-ready\', \'1\');\n    return;\n  }\n  var csrfMissing = !cfg.csrf || cfg.csrf.slice(0, 6) === \'__GOP_\';\n\n  var pill = q(\'[data-gop-pill]\');\n  var meta = q(\'[data-gop-meta]\');\n  var envSelect = q(\'[data-gop-environment]\');\n  var clientIdInput = q(\'[data-gop-client-id]\');\n  var clientIdHint = q(\'[data-gop-client-id-hint]\');\n  var secretInput = q(\'[data-gop-client-secret]\');\n  var secretHint = q(\'[data-gop-client-secret-hint]\');\n  var saveBtn = q(\'[data-gop-save]\');\n  var refreshBtn = q(\'[data-gop-refresh]\');\n  var testBtn = q(\'[data-gop-test]\');\n  var testTarget = q(\'[data-gop-test-target]\');\n  var testMsg = q(\'[data-gop-msg="test"]\');\n  var slotsList = q(\'[data-gop-slots]\');\n  var copyStatus = q(\'[data-gop-copy-status]\');\n\n  if (csrfMissing) {\n    if (saveBtn) { saveBtn.disabled = true; }\n    if (testBtn) { testBtn.disabled = true; }\n    if (refreshBtn) { refreshBtn.disabled = true; }\n    say(configMsg, \'Sessao sem token CSRF. Recarregue a pagina para o portal injetar o token antes de salvar ou testar.\', \'err\');\n  }\n\n  if (!envSelect || !clientIdInput || !secretInput || !saveBtn) {\n    say(configMsg, \'Estrutura do painel incompleta. Recarregue a tela.\', \'err\');\n    return;\n  }\n\n  var ENV_LABEL = { preview: \'Preview\', homologation: \'Homologacao\', production: \'Producao\' };\n  var KNOWN = {\n    nothing_to_save: \'Informe o Client ID e/ou o Client Secret.\',\n    invalid_client_id: \'O Client ID deve ter entre 10 e 255 caracteres.\',\n    invalid_client_secret: \'O Client Secret deve ter entre 8 e 512 caracteres.\',\n    invalid_environment: \'Ambiente invalido.\',\n    environment_unavailable: \'Nao foi possivel ler o ambiente do projeto.\',\n    preview_url_missing: \'Nenhum slot com URL publica. Publique o projeto antes de testar.\',\n    invalid_preview_url: \'A URL do preview nao e valida.\',\n    preview_unreachable: \'Nao foi possivel alcancar o preview.\',\n    config_controller_unreachable: \'O controlador de configuracao nao respondeu.\',\n    project_config_token_missing: \'O servidor esta sem o token do controlador.\',\n    plan_failed: \'O plano de alteracao do ambiente falhou.\',\n    apply_failed: \'A aplicacao da alteracao do ambiente falhou.\',\n    secret_stage_failed: \'Nao foi possivel preparar o segredo no cofre.\',\n    secret_plan_failed: \'O plano de rotacao do segredo falhou.\',\n    secret_apply_failed: \'A rotacao do segredo falhou.\'\n  };\n\n  function codeOf(data) {\n    if (!data || !data.error) { return \'\'; }\n    if (typeof data.error === \'object\') { return String(data.error.code || \'\'); }\n    return String(data.error);\n  }\n\n  function describe(data) {\n    var status = data && data.__http;\n    if (status === 401) { return \'Login expirado. Recarregue a tela e entre de novo.\'; }\n    if (status === 403) { return \'Acesso negado (HTTP 403). Token CSRF desatualizado ou login expirado; recarregue a tela e tente de novo.\'; }\n    var code = codeOf(data);\n    if (code && Object.prototype.hasOwnProperty.call(KNOWN, code)) { return KNOWN[code]; }\n    if (code) { return \'Erro: \' + code + \'.\'; }\n    if (status) { return \'O servidor respondeu HTTP \' + status + \'.\'; }\n    return \'Nao foi possivel concluir a operacao.\';\n  }\n\n  function isNetwork(error) {\n    var text = String((error && error.message) || error || \'\');\n    return /failed to fetch|networkerror|load failed|network request failed|err_internet/i.test(text);\n  }\n\n  function api(path, body) {\n    return fetch(cfg.base + path, {\n      method: \'POST\',\n      credentials: \'same-origin\',\n      headers: {\n        \'Accept\': \'application/json\',\n        \'Content-Type\': \'application/json\',\n        \'X-CSRF-Token\': cfg.csrf\n      },\n      body: JSON.stringify(body || {})\n    }).then(function (response) {\n      return response.text().then(function (text) {\n        var data = {};\n        if (text) {\n          try { data = JSON.parse(text); } catch (error) { data = {}; }\n        }\n        if (!data || typeof data !== \'object\') { data = {}; }\n        data.__http = response.status;\n        return data;\n      });\n    });\n  }\n\n  function formatDate(value) {\n    if (!value) { return \'\'; }\n    var date = new Date(value);\n    if (isNaN(date.getTime())) { return String(value); }\n    try {\n      return date.toLocaleString(\'pt-BR\', { dateStyle: \'short\', timeStyle: \'short\' });\n    } catch (error) {\n      return date.toLocaleString();\n    }\n  }\n\n  function fieldState(configured, updatedAt, updatedBy, suffix) {\n    if (!configured) { return \'Sem valor neste ambiente.\'; }\n    var text = \'Configurado\';\n    var when = formatDate(updatedAt);\n    if (when) { text += \' em \' + when; }\n    if (updatedBy) { text += \' por \' + updatedBy; }\n    return text + \'.\' + (suffix || \'\');\n  }\n\n  function paint(data) {\n    var hasId = data.clientIdConfigured === true;\n    var hasSecret = data.clientSecretConfigured === true;\n    var complete = hasId && hasSecret;\n\n    if (pill) {\n      pill.textContent = complete ? \'Configurado\' : (hasId ? \'Falta o segredo\' : \'Pendente\');\n      pill.className = \'gop-pill \' + (complete ? \'is-ok\' : (hasId ? \'is-warn\' : \'is-off\'));\n    }\n    if (meta) {\n      var env = ENV_LABEL[data.environment] || data.environment || envSelect.value;\n      meta.textContent = \'ambiente \' + env + \' \\u00b7 rev. \' + (data.revision || 0);\n    }\n    if (clientIdHint) {\n      clientIdHint.textContent = fieldState(hasId, data.clientIdUpdatedAt, data.clientIdUpdatedBy, \'\');\n    }\n    if (clientIdInput) {\n      clientIdInput.placeholder = hasId ? \'Ja configurado - preencha para substituir\' : \'000000000000-xxxxxxxx.apps.googleusercontent.com\';\n    }\n    if (secretHint) {\n      secretHint.textContent = fieldState(\n        hasSecret,\n        data.clientSecretUpdatedAt,\n        data.clientSecretUpdatedBy,\n        hasSecret ? \' Preencha apenas para rotacionar.\' : \'\'\n      );\n    }\n  }\n\n  function paintSlots(slots) {\n    if (!slotsList) { return; }\n    slotsList.textContent = \'\';\n    if (!slots.length) {\n      var empty = document.createElement(\'li\');\n      empty.className = \'gop-slot is-empty\';\n      empty.textContent = \'Nenhum slot de preview registrado. Publique o projeto para criar os slots.\';\n      slotsList.appendChild(empty);\n      return;\n    }\n    each(slots, function (slot) {\n      var item = document.createElement(\'li\');\n      item.className = \'gop-slot\';\n\n      var name = document.createElement(\'span\');\n      name.className = \'gop-slot-name\';\n      name.textContent = slot.slot || \'?\';\n\n      var chip = document.createElement(\'span\');\n      var raw = String(slot.status || \'desconhecido\');\n      chip.className = \'gop-chip \' + (/online|running|ready|active|started/i.test(raw) ? \'is-ok\' : \'is-off\');\n      chip.textContent = raw;\n\n      var url = document.createElement(\'code\');\n      url.textContent = slot.url || \'sem URL\';\n\n      item.appendChild(name);\n      item.appendChild(chip);\n      item.appendChild(url);\n      slotsList.appendChild(item);\n    });\n  }\n\n  var tabs = Array.prototype.slice.call(qa(\'[role="tab"]\'));\n  var panels = Array.prototype.slice.call(qa(\'[data-gop-panel]\'));\n\n  function panelOf(tab) {\n    var id = tab.getAttribute(\'aria-controls\');\n    for (var i = 0; i < panels.length; i++) {\n      if (panels[i].id === id) { return panels[i]; }\n    }\n    return null;\n  }\n\n  function selectTab(tab, moveFocus) {\n    for (var i = 0; i < tabs.length; i++) {\n      var on = tabs[i] === tab;\n      tabs[i].setAttribute(\'aria-selected\', on ? \'true\' : \'false\');\n      tabs[i].tabIndex = on ? 0 : -1;\n      var panel = panelOf(tabs[i]);\n      if (panel) { panel.hidden = !on; }\n    }\n    if (moveFocus && tab && tab.focus) { tab.focus(); }\n  }\n\n  var tablist = q(\'[role="tablist"]\');\n  if (tablist) {\n    tablist.addEventListener(\'keydown\', function (event) {\n      var current = -1;\n      for (var i = 0; i < tabs.length; i++) {\n        if (tabs[i] === document.activeElement) { current = i; }\n      }\n      if (current < 0) { return; }\n      var next = -1;\n      if (event.key === \'ArrowRight\') { next = (current + 1) % tabs.length; }\n      else if (event.key === \'ArrowLeft\') { next = (current - 1 + tabs.length) % tabs.length; }\n      else if (event.key === \'Home\') { next = 0; }\n      else if (event.key === \'End\') { next = tabs.length - 1; }\n      if (next < 0) { return; }\n      event.preventDefault();\n      selectTab(tabs[next], true);\n    });\n  }\n  each(tabs, function (tab) {\n    tab.addEventListener(\'click\', function () { selectTab(tab, false); });\n  });\n\n  function busy(button, isBusy, label) {\n    if (!button) { return; }\n    if (isBusy) {\n      if (!button.hasAttribute(\'data-gop-label\')) {\n        button.setAttribute(\'data-gop-label\', button.textContent);\n      }\n      if (label) { button.textContent = label; }\n      button.disabled = true;\n      button.setAttribute(\'aria-busy\', \'true\');\n      return;\n    }\n    button.disabled = false;\n    button.removeAttribute(\'aria-busy\');\n    var original = button.getAttribute(\'data-gop-label\');\n    if (original) {\n      button.textContent = original;\n      button.removeAttribute(\'data-gop-label\');\n    }\n  }\n\n  var statusSeq = 0;\n\n  function loadStatus(quiet) {\n    var seq = ++statusSeq;\n    if (refreshBtn) { busy(refreshBtn, true, \'Atualizando...\'); }\n    if (!quiet) { say(configMsg, \'\', \'\'); }\n    api(\'/status\', { environment: envSelect.value }).then(function (data) {\n      if (seq !== statusSeq) { return; }\n      if (data && data.ok === true) {\n        paint(data);\n        paintSlots(data.slots || []);\n        return;\n      }\n      throw new Error(describe(data));\n    }).catch(function (error) {\n      if (seq !== statusSeq) { return; }\n      if (pill) {\n        pill.textContent = \'Status indisponivel\';\n        pill.className = \'gop-pill is-warn\';\n      }\n      if (meta) { meta.textContent = \'ambiente - \\u00b7 rev. -\'; }\n      say(\n        configMsg,\n        isNetwork(error) ? \'Falha de rede ao ler o ambiente. Verifique a conexao e tente de novo.\' : String((error && error.message) || error),\n        \'err\'\n      );\n    }).finally(function () {\n      if (seq === statusSeq && refreshBtn) { busy(refreshBtn, false); }\n    });\n  }\n\n  envSelect.addEventListener(\'change\', function () {\n    if (secretInput.value) {\n      secretInput.value = \'\';\n      say(\n        configMsg,\n        \'O Client Secret foi limpo ao trocar de ambiente. Preencha de novo se for salvar em \' + (ENV_LABEL[envSelect.value] || envSelect.value) + \'.\',\n        \'note\'\n      );\n    }\n    loadStatus(true);\n  });\n\n  if (refreshBtn) {\n    refreshBtn.addEventListener(\'click\', function () { loadStatus(false); });\n  }\n\n  saveBtn.addEventListener(\'click\', function () {\n    var clientId = clientIdInput.value.replace(/^\\s+|\\s+$/g, \'\');\n    var clientSecret = secretInput.value;\n    if (!clientId && !clientSecret) {\n      say(configMsg, \'Informe o Client ID e/ou o Client Secret antes de salvar.\', \'err\');\n      clientIdInput.focus();\n      return;\n    }\n    busy(saveBtn, true, \'Salvando...\');\n    api(\'/save\', {\n      clientId: clientId,\n      clientSecret: clientSecret,\n      environment: envSelect.value\n    }).then(function (data) {\n      if (data && data.ok === true) {\n        secretInput.value = \'\';\n        paint(data);\n        paintSlots(data.slots || []);\n        var saved = (data.saved && data.saved.length) ? data.saved.join(\', \') : \'credenciais\';\n        say(\n          configMsg,\n          \'Salvo (\' + saved + \'). Recrie os slots em Publicar \\u2192 Previews \\u2192 Recriar (mesma URL) para o container nascer com as variaveis.\',\n          \'ok\'\n        );\n      } else {\n        say(configMsg, \'Falha ao salvar: \' + describe(data), \'err\');\n      }\n    }).catch(function (error) {\n      say(\n        configMsg,\n        isNetwork(error) ? \'Falha de rede ao salvar. Verifique a conexao e tente de novo.\' : String((error && error.message) || error),\n        \'err\'\n      );\n    }).finally(function () {\n      busy(saveBtn, false);\n    });\n  });\n\n  function testHint(data) {\n    var status = data && data.status;\n    var code = codeOf(data);\n    if (code === \'preview_url_missing\') { return \'Nenhum slot com URL. Publique o projeto antes de testar.\'; }\n    if (code === \'invalid_preview_url\') { return \'A URL do preview nao e valida. Republique o slot.\'; }\n    if (code === \'preview_unreachable\') { return \'Nao foi possivel alcancar o preview. O slot pode estar desligado.\'; }\n    if (status === 503) { return \'HTTP 503: o container subiu sem as variaveis. Recrie o slot em Publicar \\u2192 Previews \\u2192 Recriar (mesma URL).\'; }\n    if (status === 400) { return \'HTTP 400: provavelmente redirect_uri_mismatch. Confira as URIs na aba URIs.\'; }\n    if (status === 404) { return \'HTTP 404: este build nao tem a rota /api/auth/google/start.\'; }\n    if (status) { return \'HTTP \' + status + \' sem redirecionamento ao Google. Veja o detalhe e tente de novo.\'; }\n    return describe(data);\n  }\n\n  if (testBtn) {\n    testBtn.addEventListener(\'click\', function () {\n      busy(testBtn, true, \'Testando...\');\n      if (testTarget) { testTarget.textContent = \'\'; }\n      say(testMsg, \'Chamando /api/auth/google/start no primeiro slot online...\', \'note\');\n      api(\'/test\', {}).then(function (data) {\n        if (data && data.ok === true) {\n          say(testMsg, \'OK: o preview respondeu HTTP \' + data.status + \' e redirecionou para accounts.google.com.\', \'ok\');\n          if (testTarget && data.url) { testTarget.textContent = \'Alvo: \' + data.url; }\n          return;\n        }\n        say(testMsg, testHint(data), \'err\');\n        if (testTarget && data && data.url) { testTarget.textContent = \'Alvo: \' + data.url; }\n      }).catch(function (error) {\n        say(\n          testMsg,\n          isNetwork(error) ? \'Falha de rede ao testar o preview. Verifique a conexao e tente de novo.\' : String((error && error.message) || error),\n          \'err\'\n        );\n      }).finally(function () {\n        busy(testBtn, false);\n      });\n    });\n  }\n\n  function legacyCopy(text) {\n    return new Promise(function (resolve, reject) {\n      var area = document.createElement(\'textarea\');\n      area.value = text;\n      area.setAttribute(\'readonly\', \'readonly\');\n      area.style.position = \'fixed\';\n      area.style.top = \'-1000px\';\n      area.style.opacity = \'0\';\n      document.body.appendChild(area);\n      area.select();\n      var ok = false;\n      try { ok = document.execCommand(\'copy\'); } catch (error) { ok = false; }\n      document.body.removeChild(area);\n      if (ok) { resolve(); } else { reject(new Error(\'copy_failed\')); }\n    });\n  }\n  function copyText(text) {\n    if (navigator.clipboard && navigator.clipboard.writeText) {\n      return navigator.clipboard.writeText(text).catch(function () { return legacyCopy(text); });\n    }\n    return legacyCopy(text);\n  }\n\n  var copyTimer = 0;\n  function announceCopy(text) {\n    if (!copyStatus) { return; }\n    copyStatus.textContent = text;\n    window.clearTimeout(copyTimer);\n    copyTimer = window.setTimeout(function () { copyStatus.textContent = \'\'; }, 2600);\n  }\n\n  each(qa(\'[data-gop-copy]\'), function (button) {\n    button.addEventListener(\'click\', function () {\n      var row = button.closest ? button.closest(\'.gop-uri\') : null;\n      var code = row ? row.querySelector(\'code\') : null;\n      if (!code) { return; }\n      copyText(code.textContent).then(function () {\n        announceCopy(\'URI copiada.\');\n        var original = button.textContent;\n        button.textContent = \'Copiado\';\n        window.setTimeout(function () { button.textContent = original; }, 1600);\n      }).catch(function () {\n        announceCopy(\'Falha ao copiar. Selecione o texto e use Ctrl+C.\');\n      });\n    });\n  });\n\n  var copyAll = q(\'[data-gop-copy-all]\');\n  if (copyAll) {\n    copyAll.addEventListener(\'click\', function () {\n      var codes = qa(\'[data-gop-uri-list] code\');\n      if (!codes.length) {\n        announceCopy(\'Nenhuma URI para copiar.\');\n        return;\n      }\n      var lines = [];\n      each(codes, function (code) { lines.push(code.textContent); });\n      copyText(lines.join(\'\\n\')).then(function () {\n        announceCopy(lines.length + \' URIs copiadas.\');\n      }).catch(function () {\n        announceCopy(\'Falha ao copiar. Selecione o texto e use Ctrl+C.\');\n      });\n    });\n  }\n\n  var initial = tabs.length ? tabs[0] : null;\n  for (var t = 0; t < tabs.length; t++) {\n    if (tabs[t].getAttribute(\'aria-selected\') === \'true\') { initial = tabs[t]; }\n  }\n\n  root.setAttribute(\'data-gop-ready\', \'1\');\n  if (initial) { selectTab(initial, false); }\n  if (!csrfMissing) { loadStatus(true); }\n})();\n</script>\n'


def card(slug, tenant, actor, csrf=""):
    """Card em abas: Configurar / URIs / Testar."""
    slug = str(slug or "")
    if not slug:
        return ""
    uid = "gop" + _hashlib.sha1((slug + str(csrf) + str(_time.time())).encode("utf-8")).hexdigest()[:8]
    base_path = "/cloudiff/portal/api/projects/" + urllib.parse.quote(slug, safe="") + "/release-flow/google-oauth"
    uris = redirect_uris(slug)
    if uris:
        rows = []
        for index, uri in enumerate(uris, 1):
            rows.append(
                '<li class="gop-uri"><span class="gop-uri-slot">W%d</span><code>%s</code>'
                '<button type="button" class="gop-btn secondary gop-btn-sm gop-copy" data-gop-copy '
                'aria-label="Copiar URI do slot W%d" title="Copiar URI do slot W%d">Copiar</button></li>'
                % (index, _esc(uri), index, index)
            )
        uris_html = "".join(rows)
    else:
        uris_html = '<li class="gop-uri is-empty">Projeto sem numero publico; abra Publicacao para provisionar.</li>'
    token = _esc(str(csrf or "__GOP_CSRF__"))
    body = (
        _TAB_HTML.replace("__GOP_UID__", uid)
        .replace("__GOP_BASE__", _esc(base_path))
        .replace("__GOP_CSRF__", token)
        .replace("__GOP_URIS__", uris_html)
        .replace("<!-- __GOP_SCRIPT__ -->", _TAB_JS.replace("__GOP_UID__", uid))
    )
    return _TAB_CSS + body
