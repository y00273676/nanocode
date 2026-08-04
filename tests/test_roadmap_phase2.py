from __future__ import annotations

import io
import json
import os
import sys
import tempfile
import unittest
import urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from unittest import mock

from agent_loop import run_agent_turn
from config.normalize import NormalizedMCPServer
from errors import RetryableError
from mcp_client import HTTPTransport, MCPClient, StdioTransport
from metrics import Metrics
from model_provider import MessagesAPIProvider
from nanocode_version import __version__
from registry import make_registry
from session import SessionStore
from snapshots import SnapshotStore
from trace_logger import TraceLogger


class PagingTransport:
    def __init__(self):
        self.calls = []

    def request(self, method, params):
        self.calls.append((method, params))
        if params.get("cursor") == "next":
            return {"tools": [{"name": "second"}]}
        return {"tools": [{"name": "first"}], "nextCursor": "next"}

    def notify(self, method, params):
        pass

    def shutdown(self):
        pass


class CapturingTransport:
    def __init__(self):
        self.requests = []

    def start(self):
        pass

    def request(self, method, params):
        self.requests.append((method, params))
        if method == "initialize":
            return {"protocolVersion": "2025-06-18"}
        if method == "tools/list":
            return {"tools": []}
        raise AssertionError(f"unexpected MCP method: {method}")

    def notify(self, method, params):
        pass

    def shutdown(self):
        pass


class RichTransport:
    def request(self, method, params):
        return {
            "content": [
                {"type": "text", "text": "hello"},
                {"type": "image", "data": "abc", "mimeType": "image/png"},
            ]
        }

    def notify(self, method, params):
        pass

    def shutdown(self):
        pass


class TestMCPReliability(unittest.TestCase):
    def test_stdio_and_http_initialize_use_same_current_client_version(self):
        stdio_transport = CapturingTransport()
        http_transport = CapturingTransport()
        stdio_client = MCPClient(
            NormalizedMCPServer(name="stdio", command=sys.executable)
        )
        http_client = MCPClient(
            NormalizedMCPServer(name="http", url="https://example.test/mcp")
        )

        with (
            mock.patch("mcp_client.StdioTransport", return_value=stdio_transport),
            mock.patch("mcp_client.HTTPTransport", return_value=http_transport),
        ):
            stdio_client.start()
            http_client.start()

        stdio_client.shutdown()
        http_client.shutdown()

        stdio_initialize = stdio_transport.requests[0]
        http_initialize = http_transport.requests[0]
        self.assertEqual(stdio_initialize[0], "initialize")
        self.assertEqual(http_initialize[0], "initialize")
        self.assertEqual(stdio_initialize[1], http_initialize[1])
        self.assertEqual(stdio_initialize[1]["clientInfo"]["version"], __version__)

    def test_stdio_fixture_server_covers_initialize_and_call(self):
        script = (
            "import json, sys\n"
            "for line in sys.stdin:\n"
            "    request = json.loads(line)\n"
            "    method = request.get('method')\n"
            "    if method.startswith('notifications/'):\n"
            "        continue\n"
            "    if method == 'initialize': result = {'protocolVersion': '2025-06-18'}\n"
            "    elif method == 'tools/list': result = {'tools': [{'name': 'echo', 'inputSchema': {'type': 'object'}}]}\n"
            "    elif method == 'tools/call': result = {'content': [{'type': 'text', 'text': 'stdio'}]}\n"
            "    else: result = {}\n"
            "    print(json.dumps({'jsonrpc': '2.0', 'id': request.get('id'), 'result': result}), flush=True)\n"
        )
        client = MCPClient(
            NormalizedMCPServer(
                name="stdio",
                command=sys.executable,
                args=["-u", "-c", script],
                timeout=2,
            )
        )
        try:
            client.start()
            result = client.call_tool_result("mcp__stdio__echo", {})
        finally:
            client.shutdown()

        self.assertEqual(result.content, "stdio")

    def test_http_fixture_server_covers_session_pagination_and_rich_content(self):
        state = {"deleted": False}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                pass

            def _send(self, payload, *, session=True, status=200):
                body = json.dumps(payload).encode()
                self.send_response(status)
                if session:
                    self.send_header("Mcp-Session-Id", "fixture-session")
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                request = json.loads(self.rfile.read(length) or b"{}")
                method = request.get("method")
                if method == "initialize":
                    self._send({"result": {"protocolVersion": "2025-06-18"}})
                elif method == "tools/list":
                    if request.get("params", {}).get("cursor"):
                        self._send({"result": {"tools": [{"name": "second"}]}})
                    else:
                        self._send(
                            {
                                "result": {
                                    "tools": [{"name": "first"}],
                                    "nextCursor": "next",
                                }
                            }
                        )
                elif method == "tools/call":
                    self._send(
                        {
                            "result": {
                                "content": [
                                    {"type": "text", "text": "fixture"},
                                    {"type": "image", "data": "x"},
                                ]
                            }
                        }
                    )
                else:
                    self._send({}, status=202)

            def do_DELETE(self):
                state["deleted"] = True
                self.send_response(204)
                self.end_headers()

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        client = MCPClient(
            NormalizedMCPServer(
                name="fixture",
                url=f"http://127.0.0.1:{server.server_port}/mcp",
                timeout=2,
            )
        )
        try:
            client.start()
            result = client.call_tool_result("mcp__fixture__first", {})
        finally:
            client.shutdown()
            server.shutdown()
            server.server_close()
            thread.join(timeout=2)

        self.assertEqual([tool["name"] for tool in client.tools], ["first", "second"])
        self.assertEqual(result.content, "fixture")
        self.assertTrue(state["deleted"])

    def test_tools_list_pagination(self):
        client = MCPClient(NormalizedMCPServer(name="demo"))
        transport = PagingTransport()

        tools = client._list_tools(transport)

        self.assertEqual([tool["name"] for tool in tools], ["first", "second"])
        self.assertEqual(transport.calls[1][1], {"cursor": "next"})

    def test_rich_mcp_content_is_preserved(self):
        client = MCPClient(NormalizedMCPServer(name="demo"))
        client._transport = RichTransport()

        result = client.call_tool_result("mcp__demo__lookup", {})
        message = result.to_message_block("tool-use-1")

        self.assertEqual(result.content, "hello")
        self.assertEqual(result.to_model_text(), "hello")
        self.assertEqual(
            message["content"],
            [
                {"type": "text", "text": "hello"},
                {
                    "type": "image",
                    "source": {
                        "type": "base64",
                        "media_type": "image/png",
                        "data": "abc",
                    },
                },
            ],
        )
        self.assertNotIn("is_error", message)

    def test_mcp_unsupported_image_mime_types_fall_back_to_bounded_json_text(self):
        class Transport:
            def request(self, method, params):
                return {
                    "content": [
                        {
                            "type": "image",
                            "data": "<svg></svg>",
                            "mimeType": "image/svg+xml",
                        },
                        {
                            "type": "image",
                            "data": "x" * 10000,
                            "mimeType": "image/tiff",
                        },
                    ]
                }

            def notify(self, method, params):
                pass

            def shutdown(self):
                pass

        client = MCPClient(NormalizedMCPServer(name="demo"))
        client._transport = Transport()

        message = client.call_tool_result("mcp__demo__lookup", {}).to_message_block(
            "tool-use-unsupported-image"
        )

        self.assertEqual(
            [block["type"] for block in message["content"]], ["text", "text"]
        )
        svg = json.loads(message["content"][0]["text"])
        self.assertEqual(svg["type"], "image")
        self.assertEqual(svg["mimeType"], "image/svg+xml")
        self.assertEqual(svg["data"], "<svg></svg>")

        tiff_block = message["content"][1]
        self.assertLessEqual(len(tiff_block["text"]), 4096)
        tiff = json.loads(tiff_block["text"])
        self.assertEqual(tiff["type"], "image")
        self.assertTrue(tiff["truncated"])

    def test_mcp_message_block_normalizes_resources_and_unsupported_blocks(self):
        class Transport:
            def request(self, method, params):
                return {
                    "content": [
                        {"type": "text", "text": "plain"},
                        {
                            "type": "resource",
                            "resource": {
                                "uri": "file:///tmp/report.txt",
                                "mimeType": "text/plain",
                                "text": "report body",
                            },
                        },
                        {"type": "audio", "data": "a" * 10000, "mimeType": "audio/wav"},
                        {"type": "resource_link", "uri": "file:///tmp/report.txt"},
                        {
                            "type": "resource",
                            "resource": {
                                "uri": "file:///tmp/data.bin",
                                "blob": "b" * 10000,
                            },
                        },
                        {"type": "future_block", "payload": {"value": "unknown"}},
                    ]
                }

            def notify(self, method, params):
                pass

            def shutdown(self):
                pass

        client = MCPClient(NormalizedMCPServer(name="demo"))
        client._transport = Transport()

        result = client.call_tool_result("mcp__demo__lookup", {})
        message = result.to_message_block("tool-use-2")
        blocks = message["content"]

        self.assertEqual(blocks[0], {"type": "text", "text": "plain"})
        resource = json.loads(blocks[1]["text"])
        self.assertEqual(resource["type"], "resource")
        self.assertEqual(resource["uri"], "file:///tmp/report.txt")
        self.assertEqual(resource["text"], "report body")

        for block, expected_type in zip(
            blocks[2:], ["audio", "resource_link", "resource", "future_block"]
        ):
            self.assertEqual(block["type"], "text")
            self.assertLessEqual(len(block["text"]), 4096)
            payload = json.loads(block["text"])
            self.assertEqual(payload["type"], expected_type)

    def test_mcp_error_message_block_keeps_is_error(self):
        class Transport:
            def request(self, method, params):
                return {
                    "isError": True,
                    "content": [
                        {"type": "text", "text": "failed"},
                        {"type": "image", "data": "abc", "mimeType": "image/png"},
                    ],
                }

            def notify(self, method, params):
                pass

            def shutdown(self):
                pass

        client = MCPClient(NormalizedMCPServer(name="demo"))
        client._transport = Transport()

        message = client.call_tool_result("mcp__demo__lookup", {}).to_message_block(
            "tool-use-3"
        )

        self.assertTrue(message["is_error"])
        self.assertEqual(message["content"][1]["source"]["media_type"], "image/png")

    def test_stdio_request_times_out(self):
        transport = StdioTransport(
            sys.executable,
            ["-c", "import time; time.sleep(2)"],
            {},
            timeout=0.05,
        )
        transport.start()
        try:
            with self.assertRaises(TimeoutError):
                transport.request("initialize", {})
        finally:
            transport.shutdown()

    def test_http_timeout_and_custom_headers(self):
        class Headers:
            def get_content_type(self):
                return "application/json"

            def items(self):
                return []

        class Response:
            headers = Headers()
            closed = False

            def read(self):
                return b'{"result": {}}'

            def close(self):
                self.closed = True

        transport = HTTPTransport(
            "https://example.test/mcp",
            headers={"Authorization": "Bearer secret"},
            timeout=1.5,
        )
        response = Response()
        with mock.patch(
            "mcp_client.urllib.request.urlopen", return_value=response
        ) as urlopen:
            transport.request("initialize", {})

        request = urlopen.call_args.args[0]
        self.assertEqual(request.headers["Authorization"], "Bearer secret")
        self.assertEqual(urlopen.call_args.kwargs["timeout"], 1.5)
        self.assertTrue(response.closed)

    def test_http_responses_close_for_json_sse_notification_and_errors(self):
        class Headers:
            def __init__(self, content_type="application/json", values=None):
                self._content_type = content_type
                self._values = values or {}

            def get_content_type(self):
                return self._content_type

            def items(self):
                return self._values.items()

        class Response:
            def __init__(
                self,
                body=b"",
                *,
                content_type="application/json",
                values=None,
                lines=None,
            ):
                self.headers = Headers(content_type, values)
                self._body = body
                self._lines = lines or []
                self.closed = False

            def read(self):
                return self._body

            def __iter__(self):
                return iter(self._lines)

            def close(self):
                self.closed = True

        json_response = Response(
            b'{"result": {"kind": "json"}}',
            values={"mcp-session-id": "fixture-session"},
        )
        sse_response = Response(
            content_type="text/event-stream",
            lines=[b'data: {"jsonrpc":"2.0","id":2,"result":{"kind":"sse"}}\n', b"\n"],
        )
        notification_response = Response()
        json_error_response = Response(b'{"error": {"message": "failed"}}')
        sse_error_response = Response(
            content_type="text/event-stream",
            lines=[
                b'data: {"jsonrpc":"2.0","id":4,"error":{"message":"failed"}}\n',
                b"\n",
            ],
        )
        responses = [
            json_response,
            sse_response,
            notification_response,
            json_error_response,
            sse_error_response,
        ]
        transport = HTTPTransport("https://example.test/mcp")

        with mock.patch("mcp_client.urllib.request.urlopen", side_effect=responses):
            self.assertEqual(transport.request("json", {}), {"kind": "json"})
            self.assertEqual(transport.session_id, "fixture-session")
            self.assertEqual(transport.request("sse", {}), {"kind": "sse"})
            transport.notify("notifications/initialized", {})
            with self.assertRaises(RuntimeError):
                transport.request("error", {})
            with self.assertRaises(RuntimeError):
                transport.request("sse-error", {})

        self.assertTrue(json_response.closed)
        self.assertTrue(sse_response.closed)
        self.assertTrue(notification_response.closed)
        self.assertTrue(json_error_response.closed)
        self.assertTrue(sse_error_response.closed)

    def test_http_session_header_lookup_is_case_insensitive(self):
        class Headers:
            def __init__(self, values):
                self._values = values

            def get_content_type(self):
                return "application/json"

            def items(self):
                return self._values.items()

        class Response:
            def __init__(self, values):
                self.headers = Headers(values)
                self.closed = False

            def read(self):
                return b'{"result": {}}'

            def close(self):
                self.closed = True

        first = Response({"mCp-SeSsIoN-Id": "case-insensitive-session"})
        second = Response({})
        transport = HTTPTransport("https://example.test/mcp")

        with mock.patch(
            "mcp_client.urllib.request.urlopen", side_effect=[first, second]
        ) as urlopen:
            transport.request("initialize", {})
            transport.request("tools/list", {})

        self.assertEqual(transport.session_id, "case-insensitive-session")
        second_request = urlopen.call_args_list[1].args[0]
        self.assertEqual(
            next(
                value
                for name, value in second_request.header_items()
                if name.lower() == "mcp-session-id"
            ),
            "case-insensitive-session",
        )
        self.assertTrue(first.closed)
        self.assertTrue(second.closed)

    def test_http_error_response_is_closed_and_message_is_preserved(self):
        class TrackingHTTPError(urllib.error.HTTPError):
            def __init__(self, code, reason):
                super().__init__(
                    "https://example.test/mcp",
                    code,
                    reason,
                    {},
                    io.BytesIO(b"error body"),
                )
                self.close_calls = 0

            def close(self):
                self.close_calls += 1
                super().close()

        request_error = TrackingHTTPError(503, "Service Unavailable")
        notify_error = TrackingHTTPError(403, "Forbidden")
        transport = HTTPTransport("https://example.test/mcp")

        with mock.patch(
            "mcp_client.urllib.request.urlopen",
            side_effect=[request_error, notify_error],
        ):
            with self.assertRaises(RuntimeError) as raised:
                transport.request("initialize", {})
            transport.notify("notifications/initialized", {})

        self.assertEqual(str(raised.exception), "MCP HTTP: 503 Service Unavailable")
        self.assertEqual(request_error.close_calls, 1)
        self.assertEqual(notify_error.close_calls, 1)


class TestProviderAndPersistence(unittest.TestCase):
    def test_streaming_anthropic_error_event_raises_retryable_error(self):
        body = (
            b"event: error\n"
            b'data: {"type":"error","error":{"type":"overloaded_error",'
            b'"message":"busy"}}\n\n'
        )
        provider = MessagesAPIProvider(
            endpoint="https://example.test",
            api_key="secret",
            model="test",
        )

        with self.assertRaises(RetryableError) as raised:
            provider._consume_stream(io.BytesIO(body), lambda text: None)

        self.assertIn("overloaded_error", str(raised.exception))
        self.assertIn("busy", str(raised.exception))

    def test_streaming_openrouter_error_raises_runtime_error(self):
        body = b'data: {"error":{"type":"invalid_request_error","message":"bad request"}}\n\n'
        provider = MessagesAPIProvider(
            endpoint="https://example.test",
            api_key="secret",
            model="test",
            openrouter=True,
        )

        with self.assertRaises(RuntimeError) as raised:
            provider._consume_stream(io.BytesIO(body), lambda text: None)

        self.assertNotIsInstance(raised.exception, RetryableError)
        self.assertIn("invalid_request_error", str(raised.exception))
        self.assertIn("bad request", str(raised.exception))

    def test_provider_http_errors_are_closed_for_transient_and_fatal_errors(self):
        class TrackingHTTPError(urllib.error.HTTPError):
            def __init__(self, code, reason, body):
                super().__init__(
                    "https://example.test",
                    code,
                    reason,
                    {},
                    io.BytesIO(body),
                )
                self.close_calls = 0

            def close(self):
                self.close_calls += 1
                super().close()

        transient = TrackingHTTPError(503, "Service Unavailable", b"busy")
        fatal = TrackingHTTPError(400, "Bad Request", b"bad request")
        provider = MessagesAPIProvider(
            endpoint="https://example.test",
            api_key="secret",
            model="test",
        )

        with mock.patch(
            "model_provider.urllib.request.urlopen",
            side_effect=[transient, fatal],
        ):
            with self.assertRaises(RetryableError):
                provider._open({})
            with self.assertRaises(RuntimeError) as raised:
                provider._open({})

        self.assertIn("bad request", str(raised.exception))
        self.assertEqual(transient.close_calls, 1)
        self.assertEqual(fatal.close_calls, 1)

    def test_streaming_anthropic_text_and_usage(self):
        body = b"".join(
            [
                b'event: message_start\ndata: {"type":"message_start","message":{"usage":{"input_tokens":2}}}\n\n',
                b'event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}\n\n',
                b'event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}\n\n',
                b'event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}\n\n',
            ]
        )
        provider = MessagesAPIProvider(
            endpoint="https://example.test",
            api_key="secret",
            model="test",
        )
        text = []

        result = provider._consume_stream(io.BytesIO(body), text.append)

        self.assertEqual("".join(text), "hi")
        self.assertEqual(result["content"][0]["text"], "hi")
        self.assertEqual(result["usage"]["output_tokens"], 3)

    def test_streaming_openrouter_text_and_tool_calls_keep_separate_blocks(self):
        body = b"".join(
            [
                b'data: {"choices":[{"delta":{"content":"\\u5148\\u8bf4\\u660e"}}]}\n\n',
                b'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-0","function":{"name":"read","arguments":"{\\"path\\":"}}]}}]}\n\n',
                b'data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\\"a.txt\\"}"}}]}}]}\n\n',
                b'data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call-1","function":{"name":"glob","arguments":"{\\"pattern\\":\\"*.py\\"}"}}]}}]}\n\n',
                b'data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}\n\n',
                b"data: [DONE]\n\n",
            ]
        )
        provider = MessagesAPIProvider(
            endpoint="https://example.test",
            api_key="secret",
            model="test",
            openrouter=True,
        )
        text = []

        result = provider._consume_stream(io.BytesIO(body), text.append)

        self.assertEqual("".join(text), "先说明")
        self.assertEqual(
            result["content"],
            [
                {"type": "text", "text": "先说明"},
                {
                    "type": "tool_use",
                    "id": "call-0",
                    "name": "read",
                    "input": {"path": "a.txt"},
                },
                {
                    "type": "tool_use",
                    "id": "call-1",
                    "name": "glob",
                    "input": {"pattern": "*.py"},
                },
            ],
        )
        self.assertEqual(result["stop_reason"], "tool_calls")

    def test_provider_can_be_injected_into_agent_turn(self):
        class FakeProvider:
            model = "fake"
            usage = type(
                "Usage", (), {"requests": 0, "input_tokens": 0, "output_tokens": 0}
            )()

            def complete(self, messages, system_prompt, tools_schema, *, on_text=None):
                self.usage.requests += 1
                return {"content": [{"type": "text", "text": "done"}]}

        messages = [{"role": "user", "content": "hello"}]
        metrics = Metrics()
        run_agent_turn(
            registry=make_registry(store=SnapshotStore()),
            messages=messages,
            system_prompt="system",
            tools_schema=[],
            hook_runner=None,
            store=SnapshotStore(),
            model_provider=FakeProvider(),
            render_markdown=lambda text: text,
            metrics=metrics,
        )

        self.assertEqual(metrics.api_requests, 1)

    def test_session_store_round_trip(self):
        with tempfile.TemporaryDirectory() as root:
            store = SessionStore(os.path.join(root, "session.json"))
            store.save(
                [{"role": "user", "content": "hello"}],
                type(
                    "Plan",
                    (),
                    {
                        "to_dict": lambda self: {
                            "status": "active",
                            "steps": [],
                            "reason": "",
                        }
                    },
                )(),
            )
            loaded = store.load()

        self.assertEqual(loaded.messages[0]["content"], "hello")

    def test_trace_redacts_secrets(self):
        with tempfile.TemporaryDirectory() as root:
            path = os.path.join(root, "trace.jsonl")
            TraceLogger(path).record(
                "request",
                api_key="secret",
                nested={"password": "pw", "message": "Bearer abcdefgh"},
            )
            with open(path, encoding="utf-8") as file:
                payload = json.loads(file.read())

        self.assertEqual(payload["api_key"], "[REDACTED]")
        self.assertEqual(payload["nested"]["password"], "[REDACTED]")
        self.assertNotIn("abcdefgh", payload["nested"]["message"])


if __name__ == "__main__":
    unittest.main()
