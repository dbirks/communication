#!/usr/bin/env python3
"""OpenAI-compatible LLM stub for the kind chat-turn proof (ADR-0092, TODO Dogfood D2).

Stdlib only, so the kind job needs nothing beyond a python:3.13-alpine image.
It answers exactly what the pi harness needs to complete a turn:

  GET  /v1/models             lists the model "stub"
  POST /v1/chat/completions   the assistant text `kind-chat-ok <n>` where n
                              counts requests; SSE `data:` chunks then
                              `data: [DONE]` when the request says
                              "stream": true, a plain JSON completion
                              otherwise.

Any bearer token is accepted (the stub proves wiring, not authentication), and
no credential is ever logged. scripts/kind/llm-stub.yaml embeds this exact
source in its ConfigMap; the kind script checks the two stay identical.

    python3 -I scripts/kind/llm_stub.py --self-test
"""

import argparse
import json
import sys
import threading
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STUB_MODEL = "stub"
_counter = 0
_counter_lock = threading.Lock()


def next_request_number():
    global _counter
    with _counter_lock:
        _counter += 1
        return _counter


def completion_text():
    return f"kind-chat-ok {next_request_number()}"


def _models_payload():
    return {
        "object": "list",
        "data": [
            {
                "id": STUB_MODEL,
                "object": "model",
                "created": 0,
                "owned_by": "communication-kind-stub",
            }
        ],
    }


def _plain_completion_payload(text):
    return {
        "id": "chatcmpl-stub",
        "object": "chat.completion",
        "created": 0,
        "model": STUB_MODEL,
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": text},
                "finish_reason": "stop",
            }
        ],
        "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
    }


def _chunk_payload(delta, finish_reason=None):
    return {
        "id": "chatcmpl-stub",
        "object": "chat.completion.chunk",
        "created": 0,
        "model": STUB_MODEL,
        "choices": [{"index": 0, "delta": delta, "finish_reason": finish_reason}],
    }


class StubHandler(BaseHTTPRequestHandler):
    server_version = "communication-llm-stub/1.0"

    def log_message(self, fmt, *args):  # no request logging: never a token in a log
        pass

    def _send_json(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path == "/v1/models":
            self._send_json(200, _models_payload())
        elif path == "/healthz":
            self._send_json(200, {"ok": True})
        else:
            self._send_json(404, {"error": {"message": "not found", "type": "invalid_request_error"}})

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        if path != "/v1/chat/completions":
            self._send_json(404, {"error": {"message": "not found", "type": "invalid_request_error"}})
            return
        try:
            length = int(self.headers.get("Content-Length") or 0)
            request = json.loads(self.rfile.read(length) or b"{}")
        except (ValueError, json.JSONDecodeError):
            self._send_json(400, {"error": {"message": "body must be a JSON object", "type": "invalid_request_error"}})
            return
        text = completion_text()
        if request.get("stream") is True:
            self._send_stream(text)
        else:
            self._send_json(200, _plain_completion_payload(text))

    def _send_stream(self, text):
        # The harness reads SSE `data:` lines until `data: [DONE]`. The text is
        # split in two chunks so the streaming path is not a single-event
        # shortcut around the accumulation code.
        head, _, tail = text.partition(" ")
        chunks = [
            _chunk_payload({"role": "assistant", "content": head}),
            _chunk_payload({"content": (" " + tail) if tail else ""}),
            _chunk_payload({}, finish_reason="stop"),
        ]
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "close")
        self.end_headers()
        for chunk in chunks:
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()


def self_test():
    """One streaming and one plain request against a loopback server: the
    contract the harness depends on, proved before a cluster exists."""
    server = ThreadingHTTPServer(("127.0.0.1", 0), StubHandler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        base = f"http://127.0.0.1:{server.server_address[1]}"
        with urllib.request.urlopen(base + "/v1/models", timeout=10) as res:
            models = json.load(res)
        assert any(m.get("id") == STUB_MODEL for m in models.get("data", [])), "models list lacks the stub model"

        plain_req = urllib.request.Request(
            base + "/v1/chat/completions",
            data=json.dumps({"model": STUB_MODEL, "messages": [{"role": "user", "content": "hi"}]}).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer anything"},
        )
        with urllib.request.urlopen(plain_req, timeout=10) as res:
            plain = json.load(res)
        plain_text = plain["choices"][0]["message"]["content"]
        assert plain_text.startswith("kind-chat-ok "), f"plain completion text is {plain_text!r}"

        stream_req = urllib.request.Request(
            base + "/v1/chat/completions",
            data=json.dumps({"model": STUB_MODEL, "stream": True, "messages": [{"role": "user", "content": "hi"}]}).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer anything"},
        )
        with urllib.request.urlopen(stream_req, timeout=10) as res:
            assert res.headers.get("Content-Type", "").startswith("text/event-stream"), "stream is not SSE"
            body = res.read().decode()
        assert "data: [DONE]" in body, f"stream lacks the [DONE] sentinel: {body!r}"
        streamed = "".join(
            json.loads(line[len("data: "):])["choices"][0]["delta"].get("content", "")
            for line in body.splitlines()
            if line.startswith("data: ") and line != "data: [DONE]"
        )
        assert streamed == plain_text or streamed.startswith("kind-chat-ok "), f"streamed text is {streamed!r}"
    finally:
        server.shutdown()
    print("llm-stub self-test ok")


def main():
    parser = argparse.ArgumentParser(description="OpenAI-compatible LLM stub for the kind chat proof")
    parser.add_argument("--port", type=int, default=8099)
    parser.add_argument("--self-test", action="store_true", help="run the loopback contract check and exit")
    args = parser.parse_args()
    if args.self_test:
        self_test()
        return 0
    server = ThreadingHTTPServer(("0.0.0.0", args.port), StubHandler)
    print(f"llm-stub listening on :{args.port}", flush=True)
    server.serve_forever()
    return 0


if __name__ == "__main__":
    sys.exit(main())