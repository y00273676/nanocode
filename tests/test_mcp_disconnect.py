from __future__ import annotations

import sys
import tempfile
import time
import unittest
from pathlib import Path
from threading import Thread
from unittest import mock

from mcp_client import HTTPTransport, StdioTransport


class TestMCPDisconnect(unittest.TestCase):
    def test_stdio_disconnect_reports_stderr_and_shutdown_is_bounded(self):
        with tempfile.TemporaryDirectory() as root:
            release_path = Path(root) / "release"
            script = (
                "import os, sys, time\n"
                "release_path = sys.argv[1]\n"
                "if not sys.stdin.readline():\n"
                "    raise SystemExit(2)\n"
                "sys.stderr.write('fixture stdio disconnected\\n')\n"
                "sys.stderr.flush()\n"
                "while not os.path.exists(release_path):\n"
                "    time.sleep(0.001)\n"
                "sys.stdout.close()\n"
            )
            transport = StdioTransport(
                sys.executable,
                ["-u", "-c", script, str(release_path)],
                {},
                timeout=1.0,
            )
            transport.start()
            outcome: dict[str, BaseException | dict] = {}

            def request() -> None:
                try:
                    outcome["result"] = transport.request("initialize", {})
                except BaseException as err:
                    outcome["error"] = err

            request_thread = Thread(target=request, daemon=True)
            request_thread.start()
            try:
                stderr_deadline = time.monotonic() + 0.8
                while not transport.stderr and time.monotonic() < stderr_deadline:
                    time.sleep(0.001)

                self.assertIn("fixture stdio disconnected", transport.stderr)

                release_path.touch()
                request_started = time.monotonic()
                request_thread.join(timeout=0.8)
                request_elapsed = time.monotonic() - request_started

                self.assertFalse(request_thread.is_alive())
                self.assertLess(request_elapsed, 0.8)
                self.assertNotIn("result", outcome)
                self.assertIn(
                    "fixture stdio disconnected",
                    str(outcome["error"]),
                )
            finally:
                release_path.touch()
                shutdown_thread = Thread(target=transport.shutdown, daemon=True)
                shutdown_started = time.monotonic()
                shutdown_thread.start()
                shutdown_thread.join(timeout=0.8)
                shutdown_elapsed = time.monotonic() - shutdown_started

                self.assertFalse(shutdown_thread.is_alive())
                self.assertLess(shutdown_elapsed, 0.8)
                request_thread.join(timeout=0.8)

    def test_http_sse_ending_before_target_response_is_fast_and_closes_response(self):
        class Headers:
            def get_content_type(self):
                return "text/event-stream"

            def items(self):
                return []

        class Response:
            def __init__(self):
                self.headers = Headers()
                self.closed = False

            def __iter__(self):
                return iter(
                    [
                        b'data: {"jsonrpc":"2.0","id":999,"result":{}}\n',
                        b"\n",
                    ]
                )

            def close(self):
                self.closed = True

        response = Response()
        transport = HTTPTransport("https://example.test/mcp", timeout=0.2)

        started = time.monotonic()
        with mock.patch("mcp_client.urllib.request.urlopen", return_value=response):
            with self.assertRaises(RuntimeError) as raised:
                transport.request("initialize", {})
        elapsed = time.monotonic() - started

        self.assertLess(elapsed, 0.5)
        self.assertIn("MCP HTTP stream ended before response", str(raised.exception))
        self.assertTrue(response.closed)


if __name__ == "__main__":
    unittest.main()
