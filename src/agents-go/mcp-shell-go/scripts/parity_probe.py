"""Parity probe: Python mcp-shell vs Go mcp-shell-go (HTTP, local, fake IdP).

Runs both services against the same config and a fake Authentik IdP, executes
57 probes covering /health, OAuth metadata, DCR, authorize/callback/token with
PKCE, refresh, userinfo, MCP initialize/tools/list/tools/call, SSE, policy and
group gating, and compares status, headers and parsed JSON.

Known, documented differences (expected) are counted separately:
  - head_health: 501 body content-type (Python HTML error page vs text/plain)
  - call_read_missing / call_list_missing: OS error text after the prefix
Everything else must match; the script exits 2 on any unexpected difference.

Example:
  python scripts/parity_probe.py \
    --python-dir ../mcp-shell-bench \
    --go-bin bin/mcp-shell-go.exe
"""
import argparse, base64, hashlib, hmac, http.client, json, os, socket, subprocess, sys, tempfile, threading, time, urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
GO_BIN = ""
SECRET = "probe-secret"
BASH = ""


def find_bash():
    if os.name == "nt":
        for c in (r"C:/Program Files/Git/bin/bash.exe", r"C:/Program Files/Git/usr/bin/bash.exe"):
            if os.path.exists(c):
                return c
    for c in ("/bin/bash", "/usr/bin/bash"):
        if os.path.exists(c):
            return c
    return "bash"
IDP_STATE = {"token_forms": [], "userinfo_auth": []}
PORTS = {}


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def b64(b):
    return base64.urlsafe_b64encode(b).decode().rstrip("=")


def make_jwt(claims):
    header = b64(json.dumps({"alg": "HS256", "typ": "JWT"}, separators=(",", ":")).encode())
    body = b64(json.dumps(claims, separators=(",", ":")).encode())
    sig = b64(hmac.new(b"idp-secret", (header + "." + body).encode(), hashlib.sha256).digest())
    return header + "." + body + "." + sig


def sign(sub="alice", aud=None, policies=("mcp-shell", "mcp-shell-root"), groups=(), exp_delta=3600, secret=SECRET):
    base = aud.rsplit("/mcp", 1)[0] if aud else ""
    header = b64(json.dumps({"alg": "HS256", "typ": "JWT"}, separators=(",", ":")).encode())
    claims = {"iss": base, "aud": aud, "sub": sub, "email": sub + "@example.test",
              "iat": int(time.time()), "exp": int(time.time()) + exp_delta,
              "policies": list(policies), "groups": list(groups)}
    body = b64(json.dumps(claims, separators=(",", ":")).encode())
    sig = b64(hmac.new(secret.encode(), (header + "." + body).encode(), hashlib.sha256).digest())
    return header + "." + body + "." + sig


class IdPHandler(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _json(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        base = "http://127.0.0.1:%d" % self.server.server_address[1]
        if self.path.startswith("/.well-known/openid-configuration"):
            self._json(200, {
                "issuer": base,
                "authorization_endpoint": base + "/authorize",
                "token_endpoint": base + "/token",
                "userinfo_endpoint": base + "/userinfo",
                "jwks_uri": base + "/jwks",
            })
        elif self.path == "/userinfo":
            auth = self.headers.get("Authorization") or ""
            IDP_STATE["userinfo_auth"].append(auth)
            if auth == "Bearer upstream-good":
                self._json(200, {"sub": "up-user", "email": "up@example.test", "preferred_username": "up"})
            else:
                self._json(401, {"error": "invalid_token"})
        elif self.path == "/jwks":
            self._json(200, {"keys": []})
        else:
            self._json(404, {"error": "not_found"})

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n).decode()
        form = {k: v[0] for k, v in urllib.parse.parse_qs(raw).items()}
        IDP_STATE["token_forms"].append({"path": self.path, "form": form, "ct": self.headers.get("Content-Type")})
        if self.path == "/token":
            if form.get("grant_type") in ("authorization_code", "refresh_token"):
                idt = make_jwt({"sub": "alice", "email": "alice@example.test", "groups": ["admins"],
                                "aud": form.get("client_id", "mcp-app"), "exp": int(time.time()) + 600})
                self._json(200, {
                    "access_token": "upstream-at", "token_type": "Bearer", "expires_in": 600,
                    "refresh_token": "fake-refresh", "id_token": idt, "scope": form.get("scope", ""),
                })
            else:
                self._json(400, {"error": "unsupported_grant_type"})
        else:
            self._json(404, {"error": "not_found"})


def wait_health(port, timeout=15):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
            c.request("GET", "/health")
            r = c.getresponse()
            r.read()
            c.close()
            if r.status == 200:
                return True
        except Exception:
            time.sleep(0.2)
    return False


def req(port, method, path, body=None, headers=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
    c.request(method, path, body=body, headers=headers or {})
    r = c.getresponse()
    data = r.read()
    hdrs = {k.lower(): v for k, v in r.getheaders()}
    c.close()
    return {"status": r.status, "hdrs": hdrs, "data": data}


def reqx(port, method, path, body=None, headers=None):
    r = req(port, method, path, body, headers)
    return r["status"], r["hdrs"], r["data"]


def norm(res):
    if not isinstance(res, dict):
        return res
    status, hdrs, data = res["status"], res["hdrs"], res["data"]
    ct = hdrs.get("content-type", "")
    out = {"status": status}
    for k in ("content-type", "cache-control", "www-authenticate"):
        if k in hdrs:
            out[k] = hdrs[k]
    if "location" in hdrs:
        u = urllib.parse.urlsplit(hdrs["location"])
        out["location"] = {"scheme": u.scheme, "netloc": u.netloc, "path": u.path,
                           "query_keys": sorted(urllib.parse.parse_qs(u.query).keys())}
    if "mcp-session-id" in hdrs:
        out["has-session-id"] = len(hdrs["mcp-session-id"]) == 32
    if "text/event-stream" in ct:
        text = data.decode("utf-8", "replace")
        prefix = "event: message\ndata: "
        assert text.startswith(prefix) and text.endswith("\n\n"), text[:80]
        out["sse_json"] = json.loads(text[len(prefix):-2])
        return out
    if "json" in ct:
        try:
            doc = json.loads(data)
        except Exception:
            out["raw"] = data.decode("utf-8", "replace")
            return out
        # Normalise embedded JSON tool text (run_shell result / list_files) and
        # drop the volatile duration_ms.
        if isinstance(doc, dict):
            result = doc.get("result")
            if isinstance(result, dict):
                content = result.get("content")
                if isinstance(content, list) and content and isinstance(content[0], dict):
                    text = content[0].get("text")
                    if isinstance(text, str):
                        try:
                            inner = json.loads(text)
                        except Exception:
                            inner = None
                        if isinstance(inner, dict):
                            inner.pop("duration_ms", None)
                            content[0]["text"] = inner
        out["json"] = doc
    else:
        body = data.decode("utf-8", "replace")
        if len(body) > 200:
            body = body[:200] + "...[len=%d]" % len(data)
        out["body"] = body
    return out


def run_lang(lang, cmd, tmp, dirp, big, idp_base):
    port = free_port()
    PORTS[lang] = port
    cfg = {
        "bind": "127.0.0.1", "port": port,
        "openbao_addr": "http://127.0.0.1:9",
        "local_jwt_secret": SECRET,
        "public_base": "http://127.0.0.1:%d" % port,
        "oauth_scopes": ["openid", "profile", "email", "mcp", "offline_access"],
        "required_policy": "mcp-shell", "root_policy": "mcp-shell-root",
        "shell": BASH if os.name == "nt" else "/bin/bash",
        "timeout": 10, "max_output": 65536,
        "access_groups": [], "root_users": ["root@example.test"],
        "admin_group": "admins",
        "idp_issuer": idp_base, "idp_client_id": "mcp-public-client",
        "tls_cert": "", "tls_key": "",
    }
    cfg_path = os.path.join(tmp, lang + ".json")
    with open(cfg_path, "w") as fh:
        json.dump(cfg, fh)
    logp = open(os.path.join(tmp, lang + ".log"), "wb")
    p = subprocess.Popen(cmd + ["--config", cfg_path], cwd=HERE, stdout=logp, stderr=subprocess.STDOUT)
    try:
        if not wait_health(port):
            print("FAILED TO START", lang)
            print(open(os.path.join(tmp, lang + ".log"), "rb").read().decode("utf-8", "replace")[:3000])
            raise SystemExit(1)
        base = "http://127.0.0.1:%d" % port
        tok = sign(aud=base + "/mcp")
        tok_user = sign(sub="bob", aud=base + "/mcp", policies=("mcp-shell",), groups=("admins",))
        tok_no_root = sign(sub="carol", aud=base + "/mcp", policies=("mcp-shell",))
        tok_bad_aud = sign(aud="http://other/mcp")
        tok_unknown_user = sign(sub="dave", aud=base + "/mcp", policies=("mcp-shell",), groups=("other",))
        h = {"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "application/json"}
        hs = {"Authorization": "Bearer " + tok, "Content-Type": "application/json",
              "Accept": "application/json, text/event-stream"}
        sse = {"Authorization": "Bearer " + tok, "Content-Type": "application/json",
               "Accept": "text/event-stream"}
        r = {}
        r["health"] = req(port, "GET", "/health")
        r["protected_resource"] = req(port, "GET", "/.well-known/oauth-protected-resource")
        r["as_metadata"] = req(port, "GET", "/.well-known/oauth-authorization-server")
        r["as_metadata_mcp"] = req(port, "GET", "/.well-known/oauth-authorization-server/mcp")
        r["pedantic_unknown_oauth_metadata"] = req(port, "GET", "/.well-known/openid-configuration")
        r["get_root"] = req(port, "GET", "/nope")
        r["post_root"] = req(port, "POST", "/nope", b"{}", {})
        r["post_mcp_empty"] = req(port, "POST", "/mcp", b"", {})
        r["head_health"] = req(port, "HEAD", "/health")
        r["parse_error"] = req(port, "POST", "/mcp", b"{bad", {})
        r["init_noauth"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 1, "method": "initialize"}).encode(),
                               {"Content-Type": "application/json"})
        body_init = json.dumps({"jsonrpc": "2.0", "id": 7, "method": "initialize",
                                "params": {"protocolVersion": "2025-03-26", "capabilities": {},
                                           "clientInfo": {"name": "probe", "version": "1"}}}).encode()
        r["init_query_string"] = req(port, "POST", "/mcp?x=1", body_init, h)
        r["init_ok"] = req(port, "POST", "/mcp", body_init, h)
        r["init_sse_accept"] = req(port, "POST", "/mcp", body_init, hs)
        r["init_sse_only"] = req(port, "POST", "/mcp", body_init, sse)
        r["init_bad_aud"] = req(port, "POST", "/mcp", body_init,
                                {"Authorization": "Bearer " + tok_bad_aud, "Content-Type": "application/json"})
        r["init_bad_token"] = req(port, "POST", "/mcp", body_init,
                                  {"Authorization": "Bearer nope", "Content-Type": "application/json"})
        r["init_no_bearer"] = req(port, "POST", "/mcp", body_init,
                                  {"Authorization": "Basic xyz", "Content-Type": "application/json"})
        r["init_empty_bearer"] = req(port, "POST", "/mcp", body_init,
                                     {"Authorization": "Bearer ", "Content-Type": "application/json"})
        r["notif"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized"}).encode(), {})
        r["tools_list"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/list"}).encode(), h)
        r["method_unknown"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": "abc", "method": "foo/bar"}).encode(), h)
        r["call_list"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 3, "method": "tools/call",
                                                                "params": {"name": "list_files", "arguments": {"path": dirp}}}).encode(), h)
        r["call_list_default_path"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 30, "method": "tools/call",
                                                                            "params": {"name": "list_files", "arguments": {}}}).encode(), h)
        r["call_read"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 4, "method": "tools/call",
                                                               "params": {"name": "read_file", "arguments": {"path": os.path.join(dirp, "c.bin")}}}).encode(), h)
        r["call_read_big"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 5, "method": "tools/call",
                                                                   "params": {"name": "read_file", "arguments": {"path": big}}}).encode(), h)
        r["call_read_missing"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 6, "method": "tools/call",
                                                                       "params": {"name": "read_file", "arguments": {"path": os.path.join(tmp, "nope")}}}).encode(), h)
        r["call_list_missing"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 8, "method": "tools/call",
                                                                       "params": {"name": "list_files", "arguments": {"path": os.path.join(tmp, "nope")}}}).encode(), h)
        r["call_unknown_tool"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 9, "method": "tools/call",
                                                                       "params": {"name": "nope", "arguments": {}}}).encode(), h)
        r["call_shell_no_root"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 10, "method": "tools/call",
                                                                        "params": {"name": "run_shell", "arguments": {"command": "echo hi"}}}).encode(),
                                      {"Authorization": "Bearer " + tok_no_root, "Content-Type": "application/json"})
        r["call_shell_group_admin"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 11, "method": "tools/call",
                                                                            "params": {"name": "run_shell", "arguments": {"command": "echo hi"}}}).encode(),
                                          {"Authorization": "Bearer " + tok_user, "Content-Type": "application/json"})
        r["call_shell_root"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 12, "method": "tools/call",
                                                                      "params": {"name": "run_shell", "arguments": {"command": "echo hi; echo err >&2; exit 3"}}}).encode(), h)
        r["call_shell_root_missing_cmd"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 13, "method": "tools/call",
                                                                                 "params": {"name": "run_shell", "arguments": {}}}).encode(), h)
        r["userinfo_local"] = req(port, "GET", "/userinfo", None, {"Authorization": "Bearer " + tok})
        r["userinfo_bad"] = req(port, "GET", "/userinfo", None, {"Authorization": "Bearer nope"})
        r["userinfo_forward_ok"] = req(port, "GET", "/userinfo", None, {"Authorization": "Bearer upstream-good"})
        r["userinfo_forward_401"] = req(port, "GET", "/userinfo", None, {"Authorization": "Bearer upstream-bad"})
        r["register_bad_json"] = req(port, "POST", "/register", b"{bad", {"Content-Type": "application/json"})
        r["register_bad_redirect"] = req(port, "POST", "/register", json.dumps({"redirect_uris": []}).encode(), {"Content-Type": "application/json"})
        st, hd, body = reqx(port, "POST", "/register", json.dumps({"redirect_uris": ["https://chatgpt.com/cb"], "client_name": "Probe"}).encode(),
                           {"Content-Type": "application/json"})
        reg = json.loads(body)
        r["register_ok_shape"] = (st, sorted(reg.keys()), reg.get("client_name"), reg.get("redirect_uris"),
                                  reg.get("grant_types"), reg.get("response_types"),
                                  reg.get("token_endpoint_auth_method"), reg.get("scope"),
                                  str(reg.get("client_id", "")).startswith("dcr-"), len(str(reg.get("client_id", ""))))
        r["authorize_unknown_client"] = req(port, "GET", "/authorize?client_id=x&redirect_uri=" +
                                            urllib.parse.quote("https://evil.example/cb", safe=""), {}, {})
        r["authorize_registered_bad_redirect"] = req(
            port, "GET", "/authorize?client_id=" + urllib.parse.quote(reg["client_id"], safe="") +
            "&redirect_uri=" + urllib.parse.quote("https://evil.example/cb", safe=""), {}, {})
        client_verifier = b64(os.urandom(48))
        client_challenge = b64(hashlib.sha256(client_verifier.encode()).digest())
        st, hd, body = reqx(port, "GET", "/authorize?client_id=" + urllib.parse.quote(reg["client_id"], safe="") +
                           "&redirect_uri=" + urllib.parse.quote("https://chatgpt.com/cb", safe="") +
                           "&state=client-state-1&code_challenge=" + client_challenge + "&scope=openid%20mcp", {}, {})
        r["authorize_ok_status"] = st
        loc = urllib.parse.urlsplit(hd.get("location", ""))
        q = {k: v[0] for k, v in urllib.parse.parse_qs(loc.query).items()}
        r["authorize_ok_location"] = (loc.scheme, loc.netloc, loc.path, sorted(q.keys()),
                                      q.get("response_type"), q.get("client_id"),
                                      q.get("redirect_uri"), q.get("scope"),
                                      q.get("code_challenge_method"),
                                      len(q.get("state", "")), len(q.get("code_challenge", "")))
        our_state = q.get("state", "")
        IDP_STATE["token_forms"].clear()
        r["callback_bad_state"] = req(port, "GET", "/callback", {}, {})
        st, hd, body = reqx(port, "GET", "/auth/callback?code=idp-code-1&state=" + urllib.parse.quote(our_state, safe=""), {}, {})
        r["callback_ok_status"] = st
        loc2 = urllib.parse.urlsplit(hd.get("location", ""))
        q2 = {k: v[0] for k, v in urllib.parse.parse_qs(loc2.query).items()}
        r["callback_ok_location"] = (loc2.scheme, loc2.netloc, loc2.path, sorted(q2.keys()),
                                     q2.get("state"), q2.get("iss"), len(q2.get("code", "")))
        verifier = IDP_STATE["token_forms"][-1]["form"].get("code_verifier") if IDP_STATE["token_forms"] else None
        r["callback_idp_form"] = (IDP_STATE["token_forms"][-1]["path"], sorted(IDP_STATE["token_forms"][-1]["form"].keys()),
                                  IDP_STATE["token_forms"][-1]["form"].get("grant_type"),
                                  IDP_STATE["token_forms"][-1]["form"].get("redirect_uri"),
                                  IDP_STATE["token_forms"][-1]["form"].get("client_id"),
                                  IDP_STATE["token_forms"][-1]["ct"], len(verifier or ""))
        our_code = q2.get("code", "")
        r["callback_replay_bad_state"] = req(port, "GET", "/auth/callback?code=idp-code-1&state=" + urllib.parse.quote(our_state, safe=""), {}, {})
        r["token_bad_pkce"] = req(port, "POST", "/token",
                                  urllib.parse.urlencode({"grant_type": "authorization_code", "code": our_code,
                                                          "code_verifier": "wrong", "redirect_uri": "https://chatgpt.com/cb"}).encode(),
                                  {"Content-Type": "application/x-www-form-urlencoded"})
        # callback again to get a fresh code because the previous token attempt consumed it
        st, hd, _ = reqx(port, "GET", "/authorize?client_id=" + urllib.parse.quote(reg["client_id"], safe="") +
                        "&redirect_uri=" + urllib.parse.quote("https://chatgpt.com/cb", safe="") +
                        "&state=client-state-2&code_challenge=" + client_challenge + "&scope=openid%20mcp", {}, {})
        our_state2 = urllib.parse.parse_qs(urllib.parse.urlsplit(hd["location"]).query).get("state", [""])[0]
        st, hd, _ = reqx(port, "GET", "/auth/callback?code=idp-code-2&state=" + urllib.parse.quote(our_state2, safe=""), {}, {})
        q3 = {k: v[0] for k, v in urllib.parse.parse_qs(urllib.parse.urlsplit(hd["location"]).query).items()}
        code2 = q3.get("code", "")
        verifier2 = IDP_STATE["token_forms"][-1]["form"].get("code_verifier")
        st, hd, body = reqx(port, "POST", "/token",
                           urllib.parse.urlencode({"grant_type": "authorization_code", "code": code2,
                                                   "code_verifier": client_verifier,
                                                   "redirect_uri": "https://chatgpt.com/cb"}).encode(),
                           {"Content-Type": "application/x-www-form-urlencoded"})
        tok_resp = json.loads(body) if st == 200 else {}
        opaque = tok_resp.get("access_token", "")
        r["token_ok_shape"] = (st, sorted(tok_resp.keys()), str(opaque).startswith("mcp_"), len(opaque),
                               tok_resp.get("token_type"), tok_resp.get("expires_in"),
                               tok_resp.get("scope"), tok_resp.get("refresh_token"))
        r["token_code_replay"] = req(port, "POST", "/token",
                                     urllib.parse.urlencode({"grant_type": "authorization_code", "code": code2,
                                                             "code_verifier": verifier2 or ""}).encode(),
                                     {"Content-Type": "application/x-www-form-urlencoded"})
        h_op = {"Authorization": "Bearer " + opaque, "Content-Type": "application/json"}
        r["tools_list_opaque"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 20, "method": "tools/list"}).encode(), h_op)
        r["userinfo_opaque"] = req(port, "GET", "/userinfo", None, {"Authorization": "Bearer " + opaque})
        r["call_shell_opaque_admin"] = req(port, "POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 21, "method": "tools/call",
                                                                              "params": {"name": "run_shell", "arguments": {"command": "echo opaque"}}}).encode(), h_op)
        st, hd, body = reqx(port, "POST", "/token", urllib.parse.urlencode(
            {"grant_type": "refresh_token", "refresh_token": "fake-refresh"}).encode(),
            {"Content-Type": "application/x-www-form-urlencoded"})
        ref = json.loads(body) if st == 200 else {}
        r["token_refresh_shape"] = (st, sorted(ref.keys()), str(ref.get("access_token", "")).startswith("mcp_"),
                                    ref.get("token_type"), ref.get("expires_in"), ref.get("refresh_token"))
        r["token_unknown_grant"] = req(port, "POST", "/token", b"grant_type=weird&code=x", {"Content-Type": "application/x-www-form-urlencoded"})
        return r
    finally:
        p.terminate()
        try:
            p.wait(timeout=5)
        except Exception:
            p.kill()
        logp.close()


def main():
    global HERE, GO_BIN, BASH
    ap = argparse.ArgumentParser(description="Python vs Go mcp-shell parity probe")
    ap.add_argument("--python-dir", required=True, help="directory with server.py + oauth_provider.py")
    ap.add_argument("--go-bin", required=True, help="path to mcp-shell-go binary")
    ap.add_argument("--bash", default="")
    args = ap.parse_args()
    HERE = os.path.abspath(args.python_dir)
    GO_BIN = os.path.abspath(args.go_bin)
    BASH = args.bash or find_bash()

    tmp = tempfile.mkdtemp(prefix="mcp-probe-")
    dirp = os.path.join(tmp, "files")
    os.makedirs(dirp)
    for name in ("b.txt", "a.txt", "c.bin"):
        with open(os.path.join(dirp, name), "wb") as fh:
            fh.write(b"ok\xff\xfe\x00end" if name == "c.bin" else b"hello " + name.encode())
    big = os.path.join(tmp, "big.txt")
    with open(big, "wb") as fh:
        fh.write(b"x" * 70000)

    idp_port = free_port()
    idp = ThreadingHTTPServer(("127.0.0.1", idp_port), IdPHandler)
    t = threading.Thread(target=idp.serve_forever, daemon=True)
    t.start()
    idp_base = "http://127.0.0.1:%d" % idp_port
    py_r = run_lang("py", [sys.executable, os.path.join(HERE, "server.py")], tmp, dirp, big, idp_base)
    go_r = run_lang("go", [GO_BIN], tmp, dirp, big, idp_base)
    idp.shutdown()

    KNOWN_DIFFS = {"head_health", "call_read_missing", "call_list_missing"}
    diffs = 0
    known = 0
    py_port, go_port = PORTS["py"], PORTS["go"]
    for name in py_r:
        a, b = py_r[name], go_r.get(name)
        if isinstance(a, tuple) or isinstance(b, tuple) or isinstance(a, int) or isinstance(b, int):
            ta = str(a).replace("127.0.0.1:%d" % PORTS["py"], "127.0.0.1:PORT")
            tb = str(b).replace("127.0.0.1:%d" % PORTS["go"], "127.0.0.1:PORT")
            if ta != tb:
                diffs += 1
                if name in KNOWN_DIFFS:
                    known += 1
                    print("=== KNOWN DIFF", name)
                else:
                    print("=== DIFF", name)
                print("PY:", ta[:1500])
                print("GO:", tb[:800])
            continue
        na = norm(a)
        nb = norm(b)
        sa = json.dumps(na, ensure_ascii=False, sort_keys=True).replace("127.0.0.1:%d" % py_port, "127.0.0.1:PORT")
        sb = json.dumps(nb, ensure_ascii=False, sort_keys=True).replace("127.0.0.1:%d" % go_port, "127.0.0.1:PORT")
        if sa != sb:
            diffs += 1
            if name in KNOWN_DIFFS:
                known += 1
                print("=== KNOWN DIFF", name)
            else:
                print("=== DIFF", name)
            print("PY:", sa[:1500])
            print("GO:", sb[:1500])
    print("total probes:", len(py_r), "diffs:", diffs, "known:", known, "unexpected:", diffs - known)
    print("logs:", os.path.join(tmp, "py.log"), os.path.join(tmp, "go.log"))
    return 0 if diffs == known else 2


if __name__ == "__main__":
    sys.exit(main())
