#!/usr/bin/env bash
# 带宽对比测试：同一请求在「客户端响应压缩开/关」下的出网字节、吞吐与延迟。
# 用法：./scripts/bandwidth-test.sh [-n 50] [-c 10] [-s]  # -s 用 SSE 流式响应
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
N=50; C=10; STREAM=0
while getopts "n:c:s" opt; do case "$opt" in n) N=$OPTARG;; c) C=$OPTARG;; s) STREAM=1;; *) exit 2;; esac; done
WORK="$(mktemp -d "${TMPDIR:-/tmp}/cc-bw.XXXXXX")"
PIDS=""; LAST_PID=""
add_pid() { PIDS="$PIDS $1"; LAST_PID="$1"; }
cleanup() { for p in $PIDS; do kill "$p" 2>/dev/null || true; done; rm -rf "$WORK"; }
trap cleanup EXIT

free_port() { python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()'; }
MOCK_PORT="$(free_port)"; PORT_A="$(free_port)"; PORT_B="$(free_port)"

echo "== 准备 mock 上游（大响应，约 40KB）=="
python3 - "$MOCK_PORT" <<'PY' >"$WORK/mock.log" 2>&1 &
import json, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
port = int(sys.argv[1])
TEXT = ("带宽测试响应正文。" * 4000)[:60000]
class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b"{}"
        try:
            req = json.loads(raw)
        except Exception:
            req = {}
        if req.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("Connection", "close")
            self.end_headers()
            payload = "带宽测试流式事件 " + "abcdefghij" * 4
            for i in range(400):
                ev = {"type": "content_block_delta", "index": 0,
                      "delta": {"type": "text_delta", "text": payload}}
                self.wfile.write(("event: content_block_delta\ndata: %s\n\n" % json.dumps(ev, ensure_ascii=False)).encode())
                self.wfile.flush()
            self.wfile.write(b'data: {"type":"message_delta","usage":{"output_tokens":400}}\n\n')
            self.wfile.write(b'data: [DONE]\n\n')
            self.wfile.flush()
            return
        body = json.dumps({"id":"msg_mock","type":"message","role":"assistant","model":"big",
            "content":[{"type":"text","text":TEXT}],
            "usage":{"input_tokens":1000,"output_tokens":8000}}).encode()
        self.send_response(200)
        self.send_header("Content-Type","application/json")
        self.send_header("Content-Length",str(len(body)))
        self.end_headers(); self.wfile.write(body)
    def log_message(self, *a): pass
ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
PY
add_pid $!
sleep 0.5

write_cfg() { # $1 port $2 gzip(true/false) $3 file
  cat >"$3" <<YAML
port: $1
listen: "127.0.0.1:$1"
server:
  listen: "127.0.0.1:$1"
dashboardPassword: ""
database:
  driver: sqlite
  dsn: "file:$WORK/data-$1.db"
  autoMigrate: true
proxy:
  responseGzip: $2
  maxConcurrentPerUser: 1000
  rateLimitPerMinute: 100000
  ipRateLimitPerMinute: 100000
defaultProfileGroup: [bench]
profiles:
  bench:
    name: bench
    suffix: bench
    protocol: anthropic
    upstream: "http://127.0.0.1:$MOCK_PORT"
    allowedModels: [big]
    users:
      jx-bench:
        key: sk-bench
users:
  jx-bench:
    username: bench
YAML
}

start_server() { # $1 port $2 cfg
  "$ROOT/bin/cc-team" -config "$2" >"$WORK/server-$1.log" 2>&1 &
  add_pid $!
  for _ in $(seq 1 100); do
    curl -sf "http://127.0.0.1:$1/readyz" >/dev/null 2>&1 && return 0
    sleep 0.1
  done
  echo "server on $1 not ready"; cat "$WORK/server-$1.log"; return 1
}

measure() { # $1 port $2 gzip
  write_cfg "$1" "$2" "$WORK/cfg-$1.yaml"
  start_server "$1" "$WORK/cfg-$1.yaml"
  local before after wire decoded out rps
  before=$(curl -s "http://127.0.0.1:$1/metrics" | awk '$1=="cc_team_http_response_bytes_total"{print $2}')
  local stream_flag=""
  [ "$STREAM" = 1 ] && stream_flag="-stream"
  out=$("$ROOT/bin/cc-load" -url "http://127.0.0.1:$1/bench/v1/messages" -key jx-bench -model big -n "${N}" -c "${C}" -max-tokens 8 $stream_flag)
  after=$(curl -s "http://127.0.0.1:$1/metrics" | awk '$1=="cc_team_http_response_bytes_total"{print $2}')
  wire=$((after - before))
  decoded=$(echo "$out" | awk -F= '/body_bytes_total=/{print $2+0}')
  rps=$(echo "$out" | sed -n 's/.*throughput=\([0-9.]*\) rps.*/\1/p')
  fails=$(echo "$out" | sed -n 's/.*failures=\([0-9]*\).*/\1/p')
  kill "$LAST_PID" 2>/dev/null || true; LAST_PID=""
  echo "gzip=$2 decode_bytes=$decoded wire_bytes=$wire rps=$rps failures=$fails"
  [ "${fails:-1}" = "0" ] || { echo "   ! gzip=$2 有失败请求 (failures=$fails)" >&2; return 1; }
}

echo "== 压测（n=${N} c=${C}）=="
GZIP_LINE=$(measure "$PORT_A" true)
NOGZIP_LINE=$(measure "$PORT_B" false)
echo "$GZIP_LINE"
echo "$NOGZIP_LINE"
python3 - "$GZIP_LINE" "$NOGZIP_LINE" <<'PY'
import re, sys
def parse(line):
    return {k: float(v) for k, v in re.findall(r'(\w+)=([0-9.]+)', line)}
g, n = parse(sys.argv[1]), parse(sys.argv[2])
if n['wire_bytes'] > 0:
    reqs = max(1, int(g.get('rps') or 0) and 1)  # placeholder, requests counted below
    print(f"\n出网节省：{(1 - g['wire_bytes']/n['wire_bytes'])*100:.1f}% "
          f"（{int(n['wire_bytes'])} → {int(g['wire_bytes'])} 字节）")
    print(f"解码后字节：{int(g['decode_bytes'])}（与不压缩一致：{int(n['decode_bytes'])}）")
PY
