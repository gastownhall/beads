# Fake Jira: searches return no issues; creating an issue fails with 400.
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        sys.stderr.write("fake-jira: %s %s\n" % (self.command, self.path))
    def _send(self, code, obj):
        b = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)
    def do_GET(self):
        self._send(200, {"issues": [], "total": 0, "startAt": 0, "maxResults": 50, "isLast": True})
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(n)
        if self.path.rstrip("/").endswith("/issue"):
            self._send(400, {"errorMessages": [], "errors": {"priority": "Specify the Priority (id) in the string format"}})
        else:
            self._send(200, {"issues": [], "total": 0, "isLast": True})
    do_PUT = do_POST

srv = HTTPServer(("127.0.0.1", 0), H)
with open(sys.argv[1], "w") as f:
    f.write(str(srv.server_address[1]))
srv.serve_forever()
