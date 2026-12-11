#!/usr/bin/env python3
"""page-server.py: the status page on the local network, read only, so it opens on a phone.
Serves GET / and /actions-map.html to this PC and to private-network addresses only (loopback, 10.x,
172.16-31.x); anything else gets 403. POST /answer is forwarded to the answer listener on this PC when one runs
(BL_ANSWER_PORT, default 8765); otherwise 502. Nothing else is served.
The page is BL_DATA/actions-map.html (BL_ACTIONS_MAP_OUT overrides). Run: python page-server.py [port]
(default BL_PAGE_PORT or 8780). Open http://<this PC's address>:8780/ on the phone."""
import ipaddress, os, sys, json, urllib.request, urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import blconfig as C
PAGE = os.environ.get("BL_ACTIONS_MAP_OUT") or os.path.join(C.DATA, "actions-map.html")
ANSWER_PORT = int(os.environ.get("BL_ANSWER_PORT") or 8765)

class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def _ok(self):
        try: ip = ipaddress.ip_address(self.client_address[0])
        except ValueError: return False
        return ip.is_loopback or ip.is_private
    def _send(self, code, body, ctype="application/json"):
        b = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(code); self.send_header("Content-Type", ctype); self.send_header("Content-Length", str(len(b)))
        self.send_header("Cache-Control", "no-store"); self.end_headers(); self.wfile.write(b)
    def do_GET(self):
        if not self._ok(): return self._send(403, dict(ok=False, error="local network only"))
        if self.path.split("?")[0] not in ("/", "/actions-map.html"): return self._send(404, dict(ok=False, error="not found"))
        try:
            with open(PAGE, "rb") as f: self._send(200, f.read(), "text/html; charset=utf-8")
        except OSError: self._send(404, dict(ok=False, error="the page has not been generated yet"))
    def do_POST(self):
        if not self._ok(): return self._send(403, dict(ok=False, error="local network only"))
        ep = self.path.split("?")[0]
        if ep not in ("/answer", "/reassess"): return self._send(404, dict(ok=False, error="not found"))
        n = int(self.headers.get("Content-Length") or 0)
        if n <= 0 or n > 8000: return self._send(413, dict(ok=False, error="empty or too long"))
        body = self.rfile.read(n)
        try:
            r = urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{ANSWER_PORT}{ep}", data=body, headers={"Content-Type": "text/plain"}), timeout=5)
            self._send(r.status, r.read())
        except urllib.error.HTTPError as e: self._send(e.code, e.read())
        except OSError: self._send(502, dict(ok=False, error="the answer listener on the PC is not running"))

if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else int(os.environ.get("BL_PAGE_PORT") or 8780)
    srv = ThreadingHTTPServer(("0.0.0.0", port), H)
    print(f"status page on the local network: http://<this PC>:{port}/", flush=True); srv.serve_forever()
