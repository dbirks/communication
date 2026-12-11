#!/usr/bin/env python3
"""OpenAI-compatible LLM stub for the kind chat-turn proof (ADR-0092, TODO Dogfood D2).

Stdlib only, so the kind job needs nothing beyond a python:3.13-alpine image.
It answers exactly what the pi harness needs to complete a turn:

  GET  /v1/models             lists the model "stub"
  POST /v1/chat/completions   three answers, decided from the request's `messages`:
                              - the last message is a tool result and an earlier
                                user message carries the marker `KIND-ORCH`:
                                the assistant text `kind-orch-ok <tool result>`
                                collapsed to one line (finish_reason "stop");
                              - the last user message carries `KIND-ORCH`: ONE
                                `bash` tool call running `communication sessions
                                list --json` (finish_reason "tool_calls");
                              - otherwise: the assistant text `kind-chat-ok <n>`
                                where n counts requests.
                              SSE `data:` chunks then `data: [DONE]` when the
                              request says "stream": true, a plain JSON
                              completion otherwise.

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
KIND_ORCH_MARKER = "KIND-ORCH"
TOOL_CALL_ID = "call_kind_orch_1"
TOOL_CALL_NAME = "bash"
TOOL_CALL_COMMAND = "communication sessions --json list 2>&1; echo exit=$?"
TOOL_CALL_ARGUMENTS = json.dumps({"command": TOOL_CALL_COMMAND})
TOOL_RESULT_CHAR_LIMIT = 400
_counter = 0
_counter_lock = threading.Lock()


def next_request_number():
    global _counter
    with _counter_lock:
        _counter += 1
        return _counter


def completion_text():
    return f"kind-chat-ok {next_request_number()}"


def message_text(message):
    """Message content may be a string or a list of content parts."""
    content = message.get("content")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        parts = []
        for part in content:
            if isinstance(part, str):
                parts.append(part)
            elif isinstance(part, dict) and part.get("type") == "text":
                text = part.get("text")
                if isinstance(text, str):
                    parts.append(text)
        return "\n".join(parts)
    return ""


def collapse_one_line(text):
    return " ".join(text.split())[:TOOL_RESULT_CHAR_LIMIT]


def classify(messages):
    """One of "tool_result", "tool_call" or "chat", from the request messages."""
    if not isinstance(messages, list) or not messages:
        return "chat"
    last = messages[-1]
    if not isinstance(last, dict):
        return "chat"
    if last.get("role") == "tool":
        for earlier in messages[:-1]:
            if isinstance(earlier, dict) and earlier.get("role") == "user" and KIND_ORCH_MARKER in message_text(earlier):
                return "tool_result"
        return "chat"
    if last.get("role") == "user" and KIND_ORCH_MARKER in message_text(last):
        return "tool_call"
    return "chat"


def orchestrator_answer(messages):
    """The assistant text answering a `KIND-ORCH` tool result."""
    return "kind-orch-ok " + collapse_one_line(message_text(messages[-1]))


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


def _plain_tool_call_payload():
    return {
        "id": "chatcmpl-stub",
        "object": "chat.completion",
        "created": 0,
        "model": STUB_MODEL,
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": None,
                    "tool_calls": [
                        {
                            "id": TOOL_CALL_ID,
                            "type": "function",
                            "function": {"name": TOOL_CALL_NAME, "arguments": TOOL_CALL_ARGUMENTS},
                        }
                    ],
                },
                "finish_reason": "tool_calls",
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


def _tool_call_chunks():
    """OpenAI streaming deltas for one function call: the call header first,
    then the full arguments, then the finish reason."""
    return [
        _chunk_payload(
            {
                "role": "assistant",
                "tool_calls": [
                    {
                        "index": 0,
                        "id": TOOL_CALL_ID,
                        "type": "function",
                        "function": {"name": TOOL_CALL_NAME, "arguments": ""},
                    }
                ],
            }
        ),
        _chunk_payload({"tool_calls": [{"index": 0, "function": {"arguments": TOOL_CALL_ARGUMENTS}}]}),
        _chunk_payload({}, finish_reason="tool_calls"),
    ]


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

    def _send_sse(self, chunks):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "close")
        self.end_headers()
        for chunk in chunks:
            self.wfile.write(b"data: " + json.dumps(chunk).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()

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
        streaming = request.get("stream") is True
        mode = classify(request.get("messages"))
        if mode == "tool_result":
            # The orchestrator ran the command: report what it printed back.
            text = orchestrator_answer(request.get("messages"))
            if streaming:
                self._send_sse(_text_chunks(text))
            else:
                self._send_json(200, _plain_completion_payload(text))
        elif mode == "tool_call":
            # Ask the orchestrator to run the command through pi's `bash` tool.
            if streaming:
                self._send_sse(_tool_call_chunks())
            else:
                self._send_json(200, _plain_tool_call_payload())
        else:
            text = completion_text()
            if streaming:
                self._send_sse(_text_chunks(text))
            else:
                self._send_json(200, _plain_completion_payload(text))


def _text_chunks(text):
    # The harness reads SSE `data:` lines until `data: [DONE]`. The text is
    # split in two chunks so the streaming path is not a single-event
    # shortcut around the accumulation code.
    head, _, tail = text.partition(" ")
    return [
        _chunk_payload({"role": "assistant", "content": head}),
        _chunk_payload({"content": (" " + tail) if tail else ""}),
        _chunk_payload({}, finish_reason="stop"),
    ]


def _sse_events(body):
    """Parse SSE `data:` chunks; the [DONE] sentinel becomes {"done": True}."""
    events = []
    for line in body.splitlines():
        if not line.startswith("data: "):
            continue
        payload = line[len("data: "):]
        events.append({"done": True} if payload == "[DONE]" else json.loads(payload))
    return events


def _post(base, payload):
    req = urllib.request.Request(
        base + "/v1/chat/completions",
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer anything"},
    )
    with urllib.request.urlopen(req, timeout=10) as res:
        if res.headers.get("Content-Type", "").startswith("text/event-stream"):
            return _sse_events(res.read().decode())
        return json.load(res)


def _assert_tool_call_choice(choice, streamed):
    message = choice["delta" if streamed else "message"]
    call = message["tool_calls"][0]
    assert call["id"] == TOOL_CALL_ID, f"tool call id is {call['id']!r}"
    assert call["function"]["name"] == TOOL_CALL_NAME, f"tool name is {call['function']['name']!r}"
    args = json.loads(call["function"]["arguments"])
    assert args == {"command": TOOL_CALL_COMMAND}, f"tool arguments are {args!r}"
    assert choice.get("finish_reason") == "tool_calls", f"finish_reason is {choice.get('finish_reason')!r}"
    if not streamed:
        assert message.get("content") is None, f"tool call message has text {message['content']!r}"


def self_test():
    """Loopback contract checks the harness depends on, proved before a cluster
    exists: the plain chat answer, the orchestrator tool call and the tool
    result answer, each streaming and plain."""
    server = ThreadingHTTPServer(("127.0.0.1", 0), StubHandler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        base = f"http://127.0.0.1:{server.server_address[1]}"
        with urllib.request.urlopen(base + "/v1/models", timeout=10) as res:
            models = json.load(res)
        assert any(m.get("id") == STUB_MODEL for m in models.get("data", [])), "models list lacks the stub model"

        plain = _post(base, {"model": STUB_MODEL, "messages": [{"role": "user", "content": "hi"}]})
        plain_text = plain["choices"][0]["message"]["content"]
        assert plain_text.startswith("kind-chat-ok "), f"plain completion text is {plain_text!r}"

        events = _post(base, {"model": STUB_MODEL, "stream": True, "messages": [{"role": "user", "content": "hi"}]})
        assert events and events[-1] == {"done": True}, f"stream lacks the [DONE] sentinel: {events[-1]!r}"
        streamed = "".join(_delta_content(event) for event in events)
        assert streamed == plain_text or streamed.startswith("kind-chat-ok "), f"streamed text is {streamed!r}"

        # KIND-ORCH: the last user message asks for the tool call (content given
        # both as a string and as content parts).
        orch_user = "please run KIND-ORCH sessions"
        parts_user = [{"type": "text", "text": orch_user}]
        for content in (orch_user, parts_user):
            messages = [{"role": "user", "content": content}]
            choice = _post(base, {"model": STUB_MODEL, "messages": messages})["choices"][0]
            _assert_tool_call_choice(choice, streamed=False)
            events = _post(base, {"model": STUB_MODEL, "stream": True, "messages": messages})
            assert events[-1] == {"done": True}, f"stream lacks the [DONE] sentinel: {events[-1]!r}"
            chunks = [event for event in events if "choices" in event]
            assert chunks[-1]["choices"][0].get("finish_reason") == "tool_calls", f"stream lacks a tool_calls finish: {chunks[-1]!r}"
            first = chunks[0]["choices"][0]["delta"]
            assert first.get("role") == "assistant", f"first chunk has no role: {first!r}"
            assert first["tool_calls"][0]["function"]["arguments"] == "", "first chunk pre-fills arguments"
            _assert_tool_call_choice({"delta": _merged_stream_delta(events), "finish_reason": "tool_calls"}, streamed=True)
        # A user message without the marker still gets the chat answer.
        other = _post(base, {"model": STUB_MODEL, "messages": [{"role": "user", "content": "hello"}]})
        assert "tool_calls" not in other["choices"][0]["message"], "non-marker request got a tool call"

        # The tool result answer, one line, truncated.
        result = "sessions:\n  id=1\tstate=  running\n" + ("x" * 500)
        for content in (result, [{"type": "text", "text": result}]):
            messages = [
                {"role": "user", "content": orch_user},
                {
                    "role": "assistant",
                    "content": None,
                    "tool_calls": [{"id": TOOL_CALL_ID, "type": "function", "function": {"name": TOOL_CALL_NAME, "arguments": TOOL_CALL_ARGUMENTS}}],
                },
                {"role": "tool", "tool_call_id": TOOL_CALL_ID, "content": content},
            ]
            choice = _post(base, {"model": STUB_MODEL, "messages": messages})["choices"][0]
            text = choice["message"]["content"]
            assert text.startswith("kind-orch-ok "), f"tool result answer is {text!r}"
            assert text == "kind-orch-ok " + collapse_one_line(result), f"tool result answer is {text[:80]!r}"
            assert choice["finish_reason"] == "stop", f"tool result finish_reason is {choice['finish_reason']!r}"
            events = _post(base, {"model": STUB_MODEL, "stream": True, "messages": messages})
            streamed_text = "".join(_delta_content(event) for event in events)
            assert streamed_text == text, f"streamed tool result is {streamed_text[:80]!r}"
            assert events[-1] == {"done": True}, f"stream lacks the [DONE] sentinel: {events[-1]!r}"
    finally:
        server.shutdown()
    print("llm-stub self-test ok")


def _delta_content(event):
    delta = event.get("choices", [{}])[0].get("delta", {})
    return delta.get("content") or ""


def _merged_stream_delta(events):
    """Reassemble the streamed tool call into one message-like delta."""
    merged = {"role": "assistant", "content": None, "tool_calls": [{"id": "", "function": {"name": "", "arguments": ""}}]}
    for event in events:
        delta = event.get("choices", [{}])[0].get("delta", {})
        for call in delta.get("tool_calls") or []:
            if call.get("id"):
                merged["tool_calls"][0]["id"] = call["id"]
            name = (call.get("function") or {}).get("name")
            if name:
                merged["tool_calls"][0]["function"]["name"] = name
            merged["tool_calls"][0]["function"]["arguments"] += (call.get("function") or {}).get("arguments") or ""
    return merged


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
