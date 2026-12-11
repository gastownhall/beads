#!/usr/bin/env python3
"""answer-listener.py: receives answers the owner sends from the status page .

Listens on 127.0.0.1:PORT (answers_common.PORT) only. GET /ping -> {"ok": true}. POST /answer with JSON
{id, option, words}: the id must be an open question in the questions file (BL_QUESTIONS_FILE); one JSON file is written to
inbox/answers/. It never executes anything and never writes anywhere else. apply-answers.py (run by sync.sh) applies it.
Run: python answer-listener.py   (sync.sh starts it when its pid file names no live process)
"""
import json, os, re, sys, time
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import answers_common as C

MAXBODY = 8000

class Server(ThreadingHTTPServer):
    allow_reuse_address = False   # Windows would otherwise let a second listener bind the same port
    def server_bind(self):
        import socket
        if hasattr(socket, "SO_EXCLUSIVEADDRUSE"): self.socket.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
        super().server_bind()

class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def _send(self, code, obj):
        b = b"" if code == 204 else json.dumps(obj).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Access-Control-Allow-Origin", "*")          # the page may be file:// (origin null) or a https frame
        self.send_header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
        self.send_header("Access-Control-Allow-Headers", "Content-Type")
        self.send_header("Access-Control-Allow-Private-Network", "true")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers(); self.wfile.write(b)
    def _local(self): return self.client_address[0] in ("127.0.0.1", "::1")
    def do_OPTIONS(self):
        if not self._local(): return self._send(403, dict(ok=False, error="only this machine"))
        self._send(204, {})
    def do_GET(self):
        if not self._local(): return self._send(403, dict(ok=False, error="only this machine"))
        if self.path.split("?")[0] == "/ping": return self._send(200, dict(ok=True))
        self._send(404, dict(ok=False, error="not found"))
    def do_POST(self):
        if not self._local(): return self._send(403, dict(ok=False, error="only this machine"))
        if self.path.split("?")[0] == "/reassess": return self._reassess()
        if self.path.split("?")[0] != "/answer": return self._send(404, dict(ok=False, error="not found"))
        try:
            n = int(self.headers.get("Content-Length") or 0)
            if n <= 0 or n > MAXBODY: return self._send(413, dict(ok=False, error="empty or too long"))
            d = json.loads(self.rfile.read(n).decode("utf-8"))
            qid = str(d.get("id", "")); opt = d.get("option"); words = str(d.get("words") or "")[:4000]
        except (ValueError, UnicodeDecodeError, AttributeError):
            return self._send(400, dict(ok=False, error="not a JSON answer"))
        if not re.fullmatch(r"Q\d{1,5}", qid): return self._send(400, dict(ok=False, error="bad question id"))
        f = C.open_question(qid)
        if f is None: return self._send(409, dict(ok=False, error=f"{qid} is not an open question"))
        opts, _ = C.parse_options(f.get("options", ""), f.get("default", ""))
        if opt is not None:
            if not isinstance(opt, int) or not 1 <= opt <= len(opts): return self._send(400, dict(ok=False, error="no such option"))
        elif not words.strip(): return self._send(400, dict(ok=False, error="choose an option or write words"))
        now = datetime.now()
        rec = dict(id=qid, option=opt, option_text=opts[opt - 1] if opt else "", words=words, at=now.strftime("%Y-%m-%d %H:%M"))
        d = C.answers_dir(); os.makedirs(d, exist_ok=True)
        name = f"{now:%Y%m%d-%H%M%S}-{qid}-{int(time.time() * 1000) % 1000:03d}.json"
        tmp = os.path.join(d, name + ".tmp")
        with open(tmp, "w", encoding="utf-8") as fh: json.dump(rec, fh)
        os.replace(tmp, os.path.join(d, name))
        self._send(200, dict(ok=True, recorded=rec, file=name))

    def _reassess(self):
        """POST /reassess {"id": "A140", "words": "..."}: the owner asks for a card to be checked against the latest work.
        Writes inbox/reassess/<stamp>-<id>.json; reassess.py (run by sync.sh) does the work. Nothing is executed here."""
        try:
            n = int(self.headers.get("Content-Length") or 0)
            if n <= 0 or n > MAXBODY: return self._send(413, dict(ok=False, error="empty or too long"))
            d = json.loads(self.rfile.read(n).decode("utf-8")); aid = str(d.get("id", "")); words = str(d.get("words") or "")[:2000]
        except (ValueError, UnicodeDecodeError, AttributeError):
            return self._send(400, dict(ok=False, error="not JSON"))
        if not re.fullmatch(r"A\d{1,5}", aid): return self._send(400, dict(ok=False, error="bad action id"))
        now = datetime.now(); rec = dict(id=aid, words=words, at=now.strftime("%Y-%m-%d %H:%M"))
        d = os.path.join(os.path.dirname(C.answers_dir()), "reassess"); os.makedirs(d, exist_ok=True)
        name = f"{now:%Y%m%d-%H%M%S}-{aid}.json"; tmp = os.path.join(d, name + ".tmp")
        with open(tmp, "w", encoding="utf-8") as fh: json.dump(rec, fh)
        os.replace(tmp, os.path.join(d, name))
        self._send(200, dict(ok=True, recorded=rec))

if __name__ == "__main__":
    port = int(os.environ.get("BL_ANSWER_PORT") or C.PORT)
    try: srv = Server(("127.0.0.1", port), H)
    except OSError as e: print(f"answer listener: port {port} not available: {e}"); sys.exit(2)
    print(f"answer listener on 127.0.0.1:{port}", flush=True)
    srv.serve_forever()
