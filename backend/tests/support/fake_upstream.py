"""Local fake upstream HTTP server for cross-language (Python & Go) contract tests.

Implements OpenAI-compatible image generation/edit, Responses API (JSON & SSE),
Chat Completions (JSON & SSE), async provider submit/poll/result/cancel, and
image download endpoints, with request recording and scriptable fault/response
queues.
"""

from __future__ import annotations

import base64
from collections import defaultdict, deque
from dataclasses import dataclass, field
from email.parser import BytesParser
from email.policy import default as default_email_policy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading
import time
from typing import Any
from urllib.parse import parse_qs, urlsplit
import uuid

PNG_1X1_BYTES = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="
)
PNG_1X1_B64 = base64.b64encode(PNG_1X1_BYTES).decode("ascii")


@dataclass(frozen=True)
class RecordedRequest:
    method: str
    path: str
    query: dict[str, list[str]]
    headers: dict[str, str]
    raw_body: bytes
    json_body: Any = None
    form_fields: dict[str, Any] = field(default_factory=dict)


def _parse_multipart_fields(content_type: str, raw_body: bytes) -> dict[str, Any]:
    if "multipart/form-data" not in content_type.lower() or not raw_body:
        return {}
    msg = BytesParser(policy=default_email_policy).parsebytes(
        f"Content-Type: {content_type}\r\n\r\n".encode("utf-8") + raw_body
    )
    if not msg.is_multipart():
        return {}
    fields: dict[str, Any] = {}
    for part in msg.iter_parts():
        name = part.get_param("name", header="content-disposition")
        if not name:
            continue
        payload = part.get_payload(decode=True) or b""
        filename = part.get_filename()
        value: Any = payload if filename is not None else payload.decode("utf-8", errors="replace")
        if name in fields:
            existing = fields[name]
            if isinstance(existing, list):
                existing.append(value)
            else:
                fields[name] = [existing, value]
        else:
            fields[name] = value
    return fields


@dataclass
class ScriptedResponse:
    status: int = 200
    json_body: Any = None
    raw_body: bytes | None = None
    headers: dict[str, str] = field(default_factory=dict)
    sse_events: list[tuple[str | None, Any]] | None = None
    delay_seconds: float = 0.0
    content_type: str = "application/json"


class FakeUpstreamServer:
    """Thread-safe local HTTP server mocking all upstream provider protocols."""

    def __init__(self, host: str = "127.0.0.1", port: int = 0) -> None:
        self._host = host
        self._port = port
        self._lock = threading.Lock()
        self._recorded: list[RecordedRequest] = []
        self._scripted: dict[tuple[str, str], deque[ScriptedResponse]] = defaultdict(deque)
        self._async_poll_counts: dict[str, int] = defaultdict(int)
        self._async_tasks: dict[str, dict[str, Any]] = {}
        self._httpd: ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    @property
    def base_url(self) -> str:
        if self._httpd is None:
            raise RuntimeError("FakeUpstreamServer is not started")
        host, port = self._httpd.server_address[:2]
        return f"http://{host}:{port}"

    @property
    def port(self) -> int:
        if self._httpd is None:
            raise RuntimeError("FakeUpstreamServer is not started")
        return int(self._httpd.server_address[1])

    @property
    def recorded_requests(self) -> list[RecordedRequest]:
        with self._lock:
            return list(self._recorded)

    def reset(self) -> None:
        with self._lock:
            self._recorded.clear()
            self._scripted.clear()
            self._async_poll_counts.clear()
            self._async_tasks.clear()

    def enqueue_response(
        self,
        method: str,
        path: str,
        response: ScriptedResponse,
    ) -> None:
        with self._lock:
            self._scripted[(method.upper(), path)].append(response)

    def start(self) -> "FakeUpstreamServer":
        if self._httpd is not None:
            return self
        server = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
                return

            def _read_body(self) -> bytes:
                te = (self.headers.get("Transfer-Encoding") or "").lower()
                if "chunked" in te:
                    chunks: list[bytes] = []
                    while True:
                        line = self.rfile.readline()
                        if not line:
                            break
                        size_hex = line.strip().split(b";", 1)[0]
                        if not size_hex:
                            continue
                        size = int(size_hex, 16)
                        if size == 0:
                            while True:
                                trailer = self.rfile.readline()
                                if not trailer or trailer in (b"\r\n", b"\n"):
                                    break
                            break
                        chunks.append(self.rfile.read(size))
                        self.rfile.read(2)  # CRLF after chunk
                    return b"".join(chunks)
                length = int(self.headers.get("Content-Length", "0") or "0")
                return self.rfile.read(length) if length > 0 else b""

            def _handle(self, method: str) -> None:
                parsed = urlsplit(self.path)
                raw_body = self._read_body()
                headers_dict = {k.lower(): v for k, v in self.headers.items()}
                json_body: Any = None
                form_fields: dict[str, Any] = {}
                ctype = headers_dict.get("content-type", "")
                if raw_body and "application/json" in ctype:
                    try:
                        json_body = json.loads(raw_body.decode("utf-8"))
                    except ValueError:
                        json_body = None
                elif raw_body and "multipart/form-data" in ctype.lower():
                    form_fields = _parse_multipart_fields(ctype, raw_body)

                rec = RecordedRequest(
                    method=method,
                    path=parsed.path,
                    query=parse_qs(parsed.query),
                    headers=headers_dict,
                    raw_body=raw_body,
                    json_body=json_body,
                    form_fields=form_fields,
                )
                with server._lock:
                    server._recorded.append(rec)
                    queue = server._scripted.get((method.upper(), parsed.path))
                    scripted = queue.popleft() if queue else None

                if scripted is not None:
                    server._write_scripted(self, scripted)
                    return

                server._write_default(self, rec)

            def do_GET(self) -> None:
                self._handle("GET")

            def do_POST(self) -> None:
                self._handle("POST")

            def do_PUT(self) -> None:
                self._handle("PUT")

            def do_DELETE(self) -> None:
                self._handle("DELETE")

        class _ReuseThreadingHTTPServer(ThreadingHTTPServer):
            allow_reuse_address = True
            daemon_threads = True

        self._httpd = _ReuseThreadingHTTPServer((self._host, self._port), Handler)
        self._thread = threading.Thread(
            target=self._httpd.serve_forever,
            name="fake-upstream-http",
            daemon=True,
        )
        self._thread.start()
        return self

    def stop(self) -> None:
        if self._httpd is not None:
            self._httpd.shutdown()
            self._httpd.server_close()
            self._httpd = None
        if self._thread is not None:
            self._thread.join(timeout=2.0)
            self._thread = None

    def __enter__(self) -> "FakeUpstreamServer":
        return self.start()

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        self.stop()

    def _send_json(self, handler: BaseHTTPRequestHandler, status: int, payload: Any, extra_headers: dict[str, str] | None = None) -> None:
        body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        handler.send_response(status)
        handler.send_header("Content-Type", "application/json")
        handler.send_header("Content-Length", str(len(body)))
        if extra_headers:
            for k, v in extra_headers.items():
                handler.send_header(k, v)
        handler.end_headers()
        handler.wfile.write(body)

    def _send_bytes(self, handler: BaseHTTPRequestHandler, status: int, body: bytes, content_type: str, extra_headers: dict[str, str] | None = None) -> None:
        handler.send_response(status)
        handler.send_header("Content-Type", content_type)
        handler.send_header("Content-Length", str(len(body)))
        if extra_headers:
            for k, v in extra_headers.items():
                handler.send_header(k, v)
        handler.end_headers()
        handler.wfile.write(body)

    def _send_sse(self, handler: BaseHTTPRequestHandler, status: int, events: list[tuple[str | None, Any]], extra_headers: dict[str, str] | None = None) -> None:
        chunks: list[bytes] = []
        for event_name, data in events:
            lines: list[str] = []
            if event_name:
                lines.append(f"event: {event_name}")
            if isinstance(data, str):
                lines.append(f"data: {data}")
            else:
                lines.append(f"data: {json.dumps(data, separators=(',', ':'))}")
            chunks.append(("\n".join(lines) + "\n\n").encode("utf-8"))
        body = b"".join(chunks)
        handler.send_response(status)
        handler.send_header("Content-Type", "text/event-stream; charset=utf-8")
        handler.send_header("Cache-Control", "no-cache")
        handler.send_header("Content-Length", str(len(body)))
        if extra_headers:
            for k, v in extra_headers.items():
                handler.send_header(k, v)
        handler.end_headers()
        handler.wfile.write(body)

    def _write_scripted(self, handler: BaseHTTPRequestHandler, scripted: ScriptedResponse) -> None:
        if scripted.delay_seconds > 0:
            time.sleep(scripted.delay_seconds)
        if scripted.sse_events is not None:
            self._send_sse(handler, scripted.status, scripted.sse_events, scripted.headers)
            return
        if scripted.raw_body is not None:
            self._send_bytes(handler, scripted.status, scripted.raw_body, scripted.content_type, scripted.headers)
            return
        self._send_json(handler, scripted.status, scripted.json_body, scripted.headers)

    def _write_default(self, handler: BaseHTTPRequestHandler, rec: RecordedRequest) -> None:
        path = rec.path
        body = rec.json_body if isinstance(rec.json_body, dict) else {}

        if rec.method == "GET" and path.startswith("/files/"):
            self._send_bytes(handler, 200, PNG_1X1_BYTES, "image/png")
            return

        if rec.method == "POST" and path.endswith("/images/generations"):
            n = max(1, int(body.get("n") or 1))
            if body.get("stream"):
                events: list[tuple[str | None, Any]] = [
                    (
                        "image_generation.partial_image",
                        {"type": "image_generation.partial_image", "partial_image_index": 0, "b64_json": PNG_1X1_B64},
                    ),
                    (
                        "image_generation.completed",
                        {"type": "image_generation.completed", "b64_json": PNG_1X1_B64, "usage": {"input_tokens": 10, "output_tokens": 20, "total_tokens": 30}},
                    ),
                ]
                self._send_sse(handler, 200, events)
                return
            use_url = body.get("response_format") == "url"
            items = [
                {"url": f"{self.base_url}/files/gen-{i}.png"} if use_url else {"b64_json": PNG_1X1_B64}
                for i in range(n)
            ]
            self._send_json(
                handler,
                200,
                {
                    "created": 1700000000,
                    "data": items,
                    "usage": {"input_tokens": 12, "output_tokens": 24, "total_tokens": 36},
                },
            )
            return

        if rec.method == "POST" and path.endswith("/images/edits"):
            if body.get("stream"):
                events = [
                    (
                        "image_edit.partial_image",
                        {"type": "image_edit.partial_image", "partial_image_index": 0, "b64_json": PNG_1X1_B64},
                    ),
                    (
                        "image_edit.completed",
                        {"type": "image_edit.completed", "b64_json": PNG_1X1_B64, "usage": {"input_tokens": 15, "output_tokens": 25, "total_tokens": 40}},
                    ),
                ]
                self._send_sse(handler, 200, events)
                return
            self._send_json(
                handler,
                200,
                {
                    "created": 1700000000,
                    "data": [{"b64_json": PNG_1X1_B64}],
                    "usage": {"input_tokens": 15, "output_tokens": 25, "total_tokens": 40},
                },
            )
            return

        if rec.method == "POST" and path.endswith("/responses"):
            if body.get("stream"):
                events = [
                    (
                        "response.image_generation_call.partial_image",
                        {"type": "response.image_generation_call.partial_image", "partial_image_index": 0, "partial_image_b64": PNG_1X1_B64},
                    ),
                    (
                        "response.completed",
                        {
                            "type": "response.completed",
                            "response": {
                                "id": "resp_fake_1",
                                "status": "completed",
                                "output": [
                                    {"type": "image_generation_call", "status": "completed", "result": PNG_1X1_B64}
                                ],
                                "usage": {"input_tokens": 10, "output_tokens": 30, "total_tokens": 40},
                            },
                        },
                    ),
                ]
                self._send_sse(handler, 200, events)
                return
            self._send_json(
                handler,
                200,
                {
                    "id": "resp_fake_1",
                    "status": "completed",
                    "output": [
                        {"type": "image_generation_call", "status": "completed", "result": PNG_1X1_B64},
                        {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Fake response OK"}]},
                    ],
                    "usage": {"input_tokens": 10, "output_tokens": 30, "total_tokens": 40},
                },
            )
            return

        if rec.method == "POST" and path.endswith("/chat/completions"):
            if body.get("stream"):
                events = [
                    (None, {"id": "chatcmpl_1", "choices": [{"index": 0, "delta": {"role": "assistant", "content": "Hello "}, "finish_reason": None}]}),
                    (None, {"id": "chatcmpl_1", "choices": [{"index": 0, "delta": {"content": "from fake"}, "finish_reason": "stop"}]}),
                    (None, "[DONE]"),
                ]
                self._send_sse(handler, 200, events)
                return
            self._send_json(
                handler,
                200,
                {
                    "id": "chatcmpl_1",
                    "object": "chat.completion",
                    "choices": [
                        {"index": 0, "message": {"role": "assistant", "content": "Fake chat completion"}, "finish_reason": "stop"}
                    ],
                    "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
                },
            )
            return

        if rec.method == "POST" and path.endswith("/async/submit"):
            task_id = f"task-{uuid.uuid4().hex[:12]}"
            with self._lock:
                self._async_tasks[task_id] = {"status": "queued"}
            self._send_json(handler, 202, {"task_id": task_id, "status": "queued"})
            return

        if rec.method == "GET" and "/async/status/" in path:
            task_id = path.rsplit("/", 1)[-1]
            with self._lock:
                count = self._async_poll_counts[task_id]
                self._async_poll_counts[task_id] = count + 1
                task = self._async_tasks.get(task_id)
                if task is not None and task.get("status") == "cancelled":
                    status_val = "cancelled"
                elif count == 0:
                    status_val = "running"
                else:
                    status_val = "succeeded"
            self._send_json(
                handler,
                200,
                {
                    "task_id": task_id,
                    "status": status_val,
                    "result_url": f"{self.base_url}/async/result/{task_id}",
                },
            )
            return

        if rec.method == "GET" and "/async/result/" in path:
            task_id = path.rsplit("/", 1)[-1]
            self._send_json(
                handler,
                200,
                {"task_id": task_id, "images": [{"b64_json": PNG_1X1_B64}]},
            )
            return

        if rec.method == "POST" and "/async/cancel/" in path:
            task_id = path.rsplit("/", 1)[-1]
            with self._lock:
                self._async_tasks[task_id] = {"status": "cancelled"}
            self._send_json(handler, 200, {"task_id": task_id, "status": "cancelled"})
            return

        self._send_json(handler, 404, {"error": f"Unhandled fake upstream route: {rec.method} {path}"})
