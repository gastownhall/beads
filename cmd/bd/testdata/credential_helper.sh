#!/bin/bash
set -euo pipefail
umask 077
fixture="$(cd "$(dirname "$0")" && pwd)"
bd=${1:?pass an absolute path to bd}
[[ "$bd" = /* && -x "$bd" ]]
root=$(mktemp -d /tmp/remote408.XXXXXXXX)
pids=()
cleanup() {
  for pid in "${pids[@]:-}"; do kill "$pid" 2>/dev/null || true; done
  wait || true
  cd /
  sleep 2
  rm -rf "$root"
}
trap cleanup EXIT
export DO_NOT_TRACK=1 BD_NO_UPDATE=1 HOME=$root XDG_CONFIG_HOME=$root/config XDG_CACHE_HOME=$root/cache
cd "$root"
for n in blue; do
  mkdir "$n"
  openssl rand -hex 32 > "$root/$n.token"
  port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
  mkdir "$n.sql"
  (cd "$n.sql" && exec dolt sql-server --host 127.0.0.1 --port "$port" --socket "$root/$n.sock") > "$n.sql.log" 2>&1 &
  pids+=($!)
  for i in {1..100}; do [[ -S "$n.sock" ]] && break; sleep .1; done
  [[ -S "$n.sock" ]] || { cat "$n.sql.log"; exit 1; }
  (cd "$n" && git init -q && "$bd" init --non-interactive --server --external --server-host 127.0.0.1 --server-port "$port" -q -p "$n" --skip-hooks --skip-agents) > "$n.init.log" 2>&1 || { tail -15 "$n.init.log"; exit 1; }
  (cd "$n" && exec "$bd" serve --addr 127.0.0.1:0 --protocol both --auth-token-file "$root/$n.token") > "$n.log" 2>&1 &
  pids+=($!)
  for i in {1..150}; do
    url=$(grep -Eo 'http://127.0.0.1:[0-9]+' "$n.log" | head -1 || true)
    if [[ -n "$url" ]]; then break; fi
    kill -0 $! || break
    sleep .1
  done
  [[ -n "$url" ]] || { cat "$n.log"; exit 1; }
done
python3 "$fixture/credential_helper.py" "$bd" "$url"
