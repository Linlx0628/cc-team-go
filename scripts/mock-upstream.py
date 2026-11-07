#!/usr/bin/env python3
"""Mock upstream for the CC Team Go end-to-end HTTP smoke test.

Serves both upstream wire protocols used by the gateway:

  POST /mock/anth/v1/messages    Anthropic Messages (JSON + SSE)
  POST /mock/quota/v1/messages   same as /mock/anth (quota/429 scenario)
  POST /mock/resp/v1/responses   OpenAI Responses (JSON + SSE)
  POST /mock/bad/v1/messages     always 401 (upstream failure mapping)

Control endpoints (not proxied by the gateway):

  GET  /_health -> {"ok": true}
  GET  /_stats  -> {"counters": {"<path>": n}}   request counter per path
  POST /_reset  -> clears counters

The usage numbers mirror testdata/golden/*.ndjson so accounting assertions can
use fixed expectations. Standard library only; the script is meant to run on a
developer laptop or in CI next to bin/cc-team.
"""

import argparse
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOCK = threading.Lock()
COUNTERS = {}
LOG_PATH = ""


def log(line):
    if not LOG_PATH:
        return
    try:
        with open(LOG_PATH, "a", encoding="utf-8") as fh:
            fh.write(line + "\n")
    except OSError:
        pass


ANTHROPIC_USAGE = {
    "input_tokens": 1200,
    "output_tokens": 180,
    "cache_creation_input_tokens": 50,
    "cache_read_input_tokens": 300,
}

RESPONSES_USAGE = {
    "input_tokens": 800,
    "output_tokens": 120,
    "input_tokens_details": {"cached_tokens": 150},
    "output_tokens_details": {"reasoning_tokens": 0},
}


def anthropic_json(model):
    return {
        "id": "msg_e2e",
        "type": "message",
        "role": "assistant",
        "model": model,
        "content": [{"type": "text", "text": "hello from mock"}],
        "stop_reason": "end_turn",
        "stop_sequence": None,
        "usage": dict(ANTHROPIC_USAGE),
    }


def anthropic_stream(model):
    events = [
        (
            "message_start",
            {
                "type": "message_start",
                "message": {
                    "id": "msg_e2e",
                    "type": "message",
                    "role": "assistant",
                    "model": model,
                    "content": [],
                    "stop_reason": None,
                    "stop_sequence": None,
                    "usage": {
                        "input_tokens": 900,
                        "output_tokens": 0,
                        "cache_creation_input_tokens": 0,
                        "cache_read_input_tokens": 200,
                    },
                },
            },
        ),
        (
            "content_block_start",
            {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
        ),
        (
            "content_block_delta",
            {
                "type": "content_block_delta",
                "index": 0,
                "delta": {"type": "text_delta", "text": "hello from mock"},
            },
        ),
        ("content_block_stop", {"type": "content_block_stop", "index": 0}),
        (
            "message_delta",
            {
                "type": "message_delta",
                "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                "usage": {"output_tokens": 42},
            },
        ),
        ("message_stop", {"type": "message_stop"}),
    ]
    out = []
    for name, data in events:
        out.append("event: %s\ndata: %s\n\n" % (name, json.dumps(data, ensure_ascii=False)))
    return "".join(out)


def responses_json(model):
    return {
        "id": "resp_e2e",
        "object": "response",
        "created_at": 1736640000,
        "status": "completed",
        "model": model,
        "output": [
            {
                "type": "message",
                "id": "msg_e2e",
                "role": "assistant",
                "content": [{"type": "output_text", "text": "hello from mock"}],
            }
        ],
        "usage": dict(RESPONSES_USAGE),
    }


def responses_stream(model):
    created = {
        "type": "response.created",
        "response": {
            "id": "resp_e2e",
            "object": "response",
            "created_at": 1736640000,
            "status": "in_progress",
            "model": model,
        },
    }
    delta = {
        "type": "response.output_text.delta",
        "item_id": "msg_e2e",
        "output_index": 0,
        "content_index": 0,
        "delta": "hello from mock",
    }
    completed = {
        "type": "response.completed",
        "response": responses_json(model),
    }
    out = []
    for data in (created, delta, completed):
        out.append("event: %s\ndata: %s\n\n" % (data["type"], json.dumps(data, ensure_ascii=False)))
    return "".join(out)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):  # silence default stderr logging
        log("http %s %s" % (self.command, self.path))

    def _send(self, status, payload, content_type):
        data = payload.encode("utf-8") if isinstance(payload, str) else payload
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def _json(self, status, obj):
        self._send(status, json.dumps(obj, ensure_ascii=False), "application/json")

    def _sse(self, body):
        self._send(200, body, "text/event-stream")

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/_health":
            return self._json(200, {"ok": True})
        if path == "/_stats":
            with LOCK:
                return self._json(200, {"counters": dict(COUNTERS)})
        return self._json(404, {"error": "not found"})

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b""
        path = self.path.split("?", 1)[0]
        with LOCK:
            COUNTERS[path] = COUNTERS.get(path, 0) + 1
        try:
            payload = json.loads(raw or b"{}")
        except (ValueError, TypeError):
            payload = {}
        model = payload.get("model") or "e2e-model"

        if path == "/_reset":
            with LOCK:
                COUNTERS.clear()
            return self._json(200, {"ok": True})

        if path.startswith("/mock/bad/"):
            return self._json(
                401,
                {"type": "error", "error": {"type": "authentication_error", "message": "mock invalid key"}},
            )

        if path.endswith("/v1/messages"):
            if payload.get("stream"):
                return self._sse(anthropic_stream(model))
            return self._json(200, anthropic_json(model))

        if path.endswith("/v1/responses"):
            if payload.get("stream"):
                return self._sse(responses_stream(model))
            return self._json(200, responses_json(model))

        return self._json(404, {"error": "not found"})


def main():
    parser = argparse.ArgumentParser(description="CC Team e2e mock upstream")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--log", default="")
    args = parser.parse_args()

    global LOG_PATH
    LOG_PATH = args.log

    server = ThreadingHTTPServer((args.host, args.port), Handler)
    server.daemon_threads = True
    print("mock upstream listening on http://%s:%d" % (args.host, args.port), flush=True)
    log("start port=%d" % args.port)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
        log("stop")


if __name__ == "__main__":
    main()
