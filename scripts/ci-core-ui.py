#!/usr/bin/env python3
"""Run a disposable real Core Host and local typed TLS registry in a loopback netns."""
import hashlib
import http.cookies
import http.server
import json
import os
from pathlib import Path
import socket
import ssl
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
import uuid


def require(condition):
    if not condition:
        raise RuntimeError("fixture check failed")


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def main():
    stage = Path(sys.argv[1])
    require(stage.parent == Path("/tmp") and stage.name.startswith("ir-core-ui."))
    require(os.getuid() == 10001 and os.getgid() == 10001 and socket.if_nameindex() == [(1, "lo")])
    require(all(os.environ.get(k) for k in (
        "IR_NFS_SERVER", "IR_NFS_KDC", "IR_NFS_PRINCIPAL", "IR_NFS_PASSWORD_FILE", "IR_NFS_STRICT_EXPORT")))
    binary = stage / "bin/provider"
    version = subprocess.check_output([binary, "--version"], text=True).strip()
    digest = hashlib.sha256(binary.read_bytes()).hexdigest()
    size = binary.stat().st_size
    registry = http.server.ThreadingHTTPServer(("127.0.0.1", 0), http.server.BaseHTTPRequestHandler)
    registry_url = f"https://127.0.0.1:{registry.server_port}"

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/registry.json":
                body = json.dumps({"schema_version": 2, "plugins": [{
                    "id": "nfs", "type": "storage", "name": "NFS",
                    "repository": "https://github.com/integrated-recorder/storage.nfs",
                    "channels": {"stable": version}, "releases": [{
                        "version": version, "protocol": {"name": "storage", "version": 1},
                        "source_commit": "0123456789abcdef",
                        "artifacts": [{"os": "linux", "arch": "amd64", "url": registry_url + "/provider",
                                       "filename": "integrated-recorder-storage-nfs", "size": size, "sha256": digest}],
                    }],
                }]}).encode()
                content_type = "application/json"
            elif self.path == "/provider":
                body = binary.read_bytes()
                content_type = "application/octet-stream"
            else:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *_):
            pass

    # Replace the initial socket's handler before accepting any requests.
    registry.RequestHandlerClass = Handler
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(stage / "registry.crt", stage / "registry.key")
    registry.socket = tls.wrap_socket(registry.socket, server_side=True)
    thread = threading.Thread(target=registry.serve_forever, daemon=True)
    thread.start()
    port, https_port = free_port(), free_port()
    while https_port == port:
        https_port = free_port()
    origin = f"http://127.0.0.1:{port}"
    state = stage / "state"
    env = {
        "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        "HOME": str(state), "DATA_DIR": str(state), "ADDR": f"127.0.0.1:{port}",
        "IR_HTTP_PUBLIC_PORT": str(port), "IR_HTTPS_LISTEN_ADDR": f"127.0.0.1:{https_port}",
        "IR_HTTPS_PUBLIC_PORT": str(https_port), "COOKIE_SECURE": "0",
        "ADAPTER_DIR": str(state / "external-adapters"),
        "IR_STORAGE_LOCAL_PLUGIN": str(stage / "bin/storage-local"),
        "IR_PLUGIN_REGISTRY_URL": registry_url + "/registry.json",
        "IR_RUNTIME_E2E_PLUGIN_REGISTRY_CA_FILE": str(stage / "registry.crt"),
        "IR_APPLICATION_AUTO_UPDATE": "0",
    }
    # Host and child logs can contain operational metadata. Keep them out of CI output.
    with (state / "startup.log").open("wb") as log:
        host = subprocess.Popen([stage / "bin/runtime-host"], env=env, stdout=subprocess.DEVNULL, stderr=log)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    cookie = ""

    def request(path, method="GET", body=None):
        headers = {"Origin": origin}
        if cookie:
            headers["Cookie"] = cookie
        if body is not None:
            headers["Content-Type"] = "application/json"
            if cookie:
                jar = http.cookies.SimpleCookie(cookie)
                headers["X-CSRF-Token"] = jar["ir_csrf"].value
        req = urllib.request.Request(origin + path, method=method, headers=headers,
                                     data=None if body is None else json.dumps(body).encode())
        if path != "/api/setup/status":
            print("Core fixture", method, path, flush=True)
        return opener.open(req, timeout=90)

    try:
        for _ in range(120):
            if host.poll() is not None:
                # Only fixed categories, never raw messages or file contents.
                output = (state / "startup.log").read_bytes().lower()
                for term in ("invalid startup", "unsafe", "permission", "ipc", "generation", "adapter", "engine",
                             "registry", "executable", "release", "bundle", "socket", "storage", "https"):
                    if term.encode() in output:
                        print("Boot diagnostic:", term, flush=True)
                raise RuntimeError("host exited before setup")
            try:
                with request("/api/setup/status") as response:
                    status = json.load(response)
                break
            except (OSError, urllib.error.URLError):
                time.sleep(1)
        else:
            raise RuntimeError("host did not start")
        require(status.get("state") in ("uninitialized", "setup_in_progress"))
        with request("/api/auth/bootstrap", "POST", {"login": "ui-test-owner", "password": uuid.uuid4().hex}) as response:
            require(json.load(response).get("authenticated") is True)
            jar = http.cookies.SimpleCookie()
            for header in response.headers.get_all("Set-Cookie", []):
                jar.load(header)
        cookie = f"ir_session={jar['ir_session'].value}; ir_csrf={jar['ir_csrf'].value}"
        with request("/api/setup/begin", "POST", {}) as response:
            response.read()
        with request("/api/setup/storage-test", "POST", {}) as response:
            result = json.load(response)
            require(result.get("write_test") == "passed" and result.get("durability_test") == "passed")
        with request("/api/setup/complete", "POST", {}) as response:
            require(json.load(response).get("state") == "ready")
        with request("/api/runtime/plugins/refresh", "POST", {}) as response:
            require(any(p.get("id") == "nfs" for p in json.load(response)["plugins"]))
        with request("/api/runtime/plugins/nfs/install", "POST", {}) as response:
            require(any(p.get("id") == "nfs" and p.get("installed") for p in json.load(response)["plugins"]))
        browser_env = dict(os.environ, IR_TEST_ORIGIN=origin, IR_TEST_COOKIE=cookie,
                           IR_TEST_CORE_DIR=str(stage / "core"), HOME=str(state),
                           PLAYWRIGHT_BROWSERS_PATH=str(stage / "bin/browsers"))
        node = (stage / "bin/node-path").read_text().strip()
        subprocess.run([node, stage / "scripts/test-nfs-v4-ui.mjs"], env=browser_env, check=True, timeout=600)
        print("Core NFSv4 Kerberos browser acceptance PASS", flush=True)
    finally:
        host.terminate()
        try:
            host.wait(timeout=30)
        except subprocess.TimeoutExpired:
            host.kill()
            host.wait()
        registry.shutdown()
        registry.server_close()
        thread.join(timeout=5)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        # Exceptions from HTTP and Playwright can contain sensitive material.
        print("Disposable Core NFSv4 browser fixture failed", type(exc).__name__,
              getattr(exc, "code", ""), "at line", exc.__traceback__.tb_next.tb_lineno, file=sys.stderr)
        sys.exit(1)
