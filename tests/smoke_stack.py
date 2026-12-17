#!/usr/bin/env python3
"""WSL/Linux smoke test for wb-connect.

Requires: python3, nginx in PATH, built Go binaries in connect/bin/.
Starts one mock application upstream, loads a sample hooks file + routes.d
snippet, starts the real stack on high ports with a temp config, and asserts
control-plane, auth, header injection, Service Worker neutralisation and
application routing.
"""

import base64
import hashlib
import http.client
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
PUBLIC_PORT = 39000
WBEXEC_PORT = 39101
EDGE_PORT = 39102
APP_PORT = 39080
SANDBOX_HOST = "test.example"


class MockHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _handle(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        body = self.rfile.read(length) if length else b""
        payload = {
            "service": "app",
            "method": self.command,
            "path": self.path,
            "headers": {k.lower(): v for k, v in self.headers.items()},
            "body": body.decode("utf-8", "replace"),
        }
        raw = json.dumps(payload).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(raw)

    do_GET = _handle
    do_POST = _handle
    do_PUT = _handle
    do_DELETE = _handle
    do_HEAD = _handle


def request(path, method="GET", headers=None, body=None):
    conn = http.client.HTTPConnection("127.0.0.1", PUBLIC_PORT, timeout=15)
    conn.request(method, path, body=body, headers=headers or {})
    resp = conn.getresponse()
    data = resp.read()
    result = (resp.status, dict(resp.getheaders()), data)
    conn.close()
    return result


def expect(condition, message):
    if not condition:
        raise AssertionError(message)


def main():
    if not shutil.which("nginx"):
        print("SKIP: nginx not installed", file=sys.stderr)
        return 77
    for name in ("wbexec", "edge-helper"):
        if not (REPO / "connect" / "bin" / name).exists():
            print("SKIP: missing Go binary %s (run bash scripts/build-go.sh)" % name, file=sys.stderr)
            return 77
    tmp = Path(tempfile.mkdtemp(prefix="wbconnect-smoke-"))
    app_srv = ThreadingHTTPServer(("127.0.0.1", APP_PORT), MockHandler)
    threading.Thread(target=app_srv.serve_forever, daemon=True).start()
    env = {k: v for k, v in os.environ.items() if not k.startswith(("WB_", "EDGE_"))}

    routes = tmp / "routes.d"
    routes.mkdir()
    (routes / "app.conf").write_text("""
location = /_internal/login {
    internal;
    proxy_pass http://edge_helper_upstream/_internal/login;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    proxy_set_header Host $host;
    proxy_set_header X-Original-URI $request_uri;
}
location = /_internal/key {
    internal;
    proxy_pass http://edge_helper_upstream/_internal/key;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    proxy_set_header Host $host;
}
location = /app {
    return 302 /app/;
}
location @app_login {
    add_header Cache-Control "no-store" always;
    return 302 $app_login_location;
}
location /app/ {
    auth_request /_internal/login;
    auth_request_set $app_login_location $upstream_http_x_login_location;
    error_page 401 = @app_login;
    proxy_pass http://127.0.0.1:39080/;
    proxy_http_version 1.1;
    proxy_set_header Host test.example;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
}
location = /api {
    auth_request /_internal/key;
    auth_request_set $app_key $upstream_http_x_app_key;
    proxy_pass http://127.0.0.1:39080;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host test.example;
    proxy_set_header Authorization "Bearer $app_key";
}
location /api/ {
    auth_request /_internal/key;
    auth_request_set $app_key $upstream_http_x_app_key;
    proxy_pass http://127.0.0.1:39080;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host test.example;
    proxy_set_header Authorization "Bearer $app_key";
}
""", encoding="utf-8")

    token_file = tmp / "web.token"
    token_file.write_text("tok-123\n", encoding="utf-8")
    source_file = tmp / "config.json"
    source_file.write_text(json.dumps({"api_key": "secret-key"}), encoding="utf-8")
    hooks_file = tmp / "hooks.json"
    hooks_file.write_text(json.dumps({
        "hooks": {
            "/_internal/login": {
                "type": "cookie-login",
                "token_file": str(token_file),
                "cookie_host": SANDBOX_HOST,
                "cookie_prefix": "app-auth-",
                "login_path": "/app/",
            },
            "/_internal/key": {
                "type": "json-header",
                "source_file": str(source_file),
                "json_field": "api_key",
                "override_env": "APP_API_KEY",
                "header": "X-App-Key",
            },
        }
    }), encoding="utf-8")

    cfg = tmp / "wb.env"
    cfg.write_text(
        "\n".join([
            "WB_BIND=127.0.0.1",
            "WB_PORT=%d" % PUBLIC_PORT,
            "WB_CONTROL_BIND=127.0.0.1",
            "WB_CONTROL_PORT=%d" % WBEXEC_PORT,
            "EDGE_BIND=127.0.0.1",
            "EDGE_PORT=%d" % EDGE_PORT,
            "EDGE_HOOKS_FILE=%s" % hooks_file,
            "ROUTES_DIR=%s" % routes,
            "SANDBOX_HOST=%s" % SANDBOX_HOST,
            "PUBLIC_SCHEME=https",
            "WB_STATE_DIR=%s" % (tmp / "state"),
            "WB_WORKDIR=%s" % tmp,
        ]) + "\n",
        encoding="utf-8",
    )

    def stack(*args, check=True):
        result = subprocess.run(
            [sys.executable, str(REPO / "bin" / "wbstack"), "--config", str(cfg), *args],
            env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        )
        if check and result.returncode != 0:
            print(result.stdout)
        return result

    try:
        stack("start")

        # health + control plane through nginx
        status, _, data = request("/healthz")
        expect(status == 200 and json.loads(data)["ok"] is True, "healthz failed")
        status, _, data = request("/")
        expect(status == 200 and json.loads(data)["service"] == "workbuddy-exec", "root status failed")
        status, _, data = request("/__exec", "POST",
                                  {"Content-Type": "application/json"},
                                  json.dumps({"cmd": "printf smoke-ok"}).encode())
        payload = json.loads(data)
        expect(payload["ok"] and payload["stdout"] == "smoke-ok", "exec failed: %s" % payload)
        up = tmp / "uploaded.txt"
        status, _, data = request("/__upload?path=%s" % up, "POST",
                                  {"Content-Type": "application/octet-stream"}, b"hello-upload")
        expect(status == 200 and json.loads(data)["size"] == 12, "upload failed")
        expect(up.read_bytes() == b"hello-upload", "upload content mismatch")
        status, _, data = request("/__download?path=%s" % up)
        expect(status == 200 and data == b"hello-upload", "download failed")

        # root Scope Service Worker neutraliser
        status, headers, data = request("/sw.js")
        expect(status == 200 and b"unregister" in data, "sw.js neutraliser failed")

        # cookie-login flow + websocket headers
        status, headers, _ = request("/app")
        expect(status == 302 and headers.get("Location") == "/app/", "app slash redirect failed")
        status, headers, _ = request("/app/")
        expect(status == 302, "app should redirect without cookie")
        expect(headers.get("Location") == "/app/?token=tok-123", "login location wrong: %s" % headers.get("Location"))
        status, _, data = request("/app/?token=tok-123")
        payload = json.loads(data)
        expect(status == 200 and payload["path"] == "/?token=tok-123", "app proxy path wrong")
        expect(payload["headers"].get("host") == SANDBOX_HOST, "Host not rewritten")

        cookie_name = "app-auth-" + base64.urlsafe_b64encode(
            hashlib.sha256(SANDBOX_HOST.encode("utf-8")).digest()
        ).decode("ascii").rstrip("=")
        status, _, data = request("/app/assets/app.js?x=1", headers={"Cookie": "%s=abc" % cookie_name})
        payload = json.loads(data)
        expect(status == 200 and payload["path"] == "/assets/app.js?x=1", "prefix strip failed")
        status, _, data = request("/app/ws", headers={
            "Cookie": "%s=abc" % cookie_name,
            "Upgrade": "websocket",
            "Connection": "Upgrade",
        })
        payload = json.loads(data)
        expect(payload["headers"].get("upgrade") == "websocket", "ws Upgrade not forwarded")
        expect(payload["headers"].get("connection", "").lower() == "upgrade", "ws Connection not forwarded")

        time.sleep(0.02)
        token_file.write_text("tok-456\n", encoding="utf-8")
        status, headers, _ = request("/app/")
        expect(status == 302 and headers.get("Location") == "/app/?token=tok-456", "token rotation not picked up")

        # json-header injection and rotation
        status, _, data = request("/api/models", headers={"Authorization": "Bearer client-wrong"})
        payload = json.loads(data)
        expect(status == 200 and payload["service"] == "app", "api proxy failed")
        expect(payload["headers"].get("authorization") == "Bearer secret-key", "key not injected")
        status, _, data = request("/api", "POST", {"Content-Type": "application/json"}, b'{"a":1}')
        payload = json.loads(data)
        expect(status == 200 and payload["path"] == "/api" and payload["body"] == '{"a":1}', "exact api proxy failed")
        time.sleep(0.02)
        source_file.write_text(json.dumps({"api_key": "new-key"}), encoding="utf-8")
        status, _, data = request("/api/models")
        payload = json.loads(data)
        expect(payload["headers"].get("authorization") == "Bearer new-key", "key rotation not picked up")

        status, _, data = request("/does-not-exist")
        expect(status == 404 and json.loads(data)["ok"] is False, "unknown path should 404")

        print("SMOKE OK")
        return 0
    finally:
        stack("stop", check=False)
        app_srv.shutdown()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
