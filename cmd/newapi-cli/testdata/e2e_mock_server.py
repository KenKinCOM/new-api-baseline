#!/usr/bin/env python3
"""记录型 mock 服务器：供 newapi-cli 测试用，不连真实实例。

每个请求追加到 REQ_LOG（jsonl），按路径返回预设响应。
"""
import json, sys, time, threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

REQ_LOG = "/tmp/cli_test/reqs.jsonl"
PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 18888

def log_req(method, path, body, headers):
    rec = {"ts": time.time(), "method": method, "path": path,
           "body": body, "auth": headers.get("Authorization", "")}
    with open(REQ_LOG, "a", encoding="utf-8") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")

class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _read_body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(n).decode() if n else ""

    def _send(self, code, payload, ctype="application/json"):
        raw = payload if isinstance(payload, (bytes, str)) else json.dumps(payload, ensure_ascii=False)
        if isinstance(raw, str):
            raw = raw.encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _handle(self, method):
        path = self.path
        body = self._read_body()
        log_req(method, path, body, self.headers)
        base = path.split("?")[0]

        if base == "/api/error500":
            return self._send(500, {"success": False, "code": "INTERNAL", "message": "<div>服务器炸了</div>"})
        if base == "/api/plain":
            return self._send(200, "OK", ctype="text/plain")
        if base == "/api/objmsg":
            return self._send(403, {"success": False, "code": "ACCESS_TOKEN_SCOPE_DENIED",
                                    "message": {"key": "scope", "default_message": "The token lacks {{.scope}}",
                                                "params": {"scope": "log:read"}}})
        if base == "/api/empty":
            return self._send(200, {"success": True, "data": {"items": [], "total": 0}})
        if base == "/api/wide":
            row = {f"f{i}": ("x" * 200) for i in range(12)}
            row.update({"id": 1, "name": "名字", "quota": 500000, "created_at": 1795662994})
            return self._send(200, {"success": True, "data": {"items": [row, row], "total": 2}})
        if base == "/api/slow":
            time.sleep(4)
            return self._send(200, {"success": True, "data": {"items": []}})
        if base == "/api/log/":
            item = {"id": 60, "username": "mock", "type": 2, "model_name": "deepseek-v4.1-flash",
                    "channel_name": "mock-ch", "quota": 500000, "created_at": 1795662994}
            return self._send(200, {"success": True, "data": {"items": [item], "total": 1}})
        if base == "/api/user/manage":
            return self._send(200, {"success": True, "data": {"adjusted": True}})
        if base in ("/api/channel/", "/api/channel"):
            if method == "POST":
                return self._send(200, {"success": True, "data": {"updated": True}})
            return self._send(200, {"success": True, "data": {"items": [{"id": 1, "name": "mock"}], "total": 1}})
        if base == "/api/user/self":
            return self._send(200, {"success": True, "data": {"id": 1, "username": "mock", "role": 100, "quota": 500000}})
        return self._send(404, {"success": False, "code": "NOT_FOUND", "message": "no route " + base})

    def do_GET(self):
        self._handle("GET")

    def do_POST(self):
        self._handle("POST")

    def do_PUT(self):
        self._handle("PUT")


if __name__ == "__main__":
    srv = ThreadingHTTPServer(("127.0.0.1", PORT), H)
    print(f"mock listening on {PORT}, log={REQ_LOG}", flush=True)
    srv.serve_forever()
