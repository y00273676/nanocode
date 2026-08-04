from __future__ import annotations

import unittest
from unittest import mock

from approval import ApprovalPolicy, ApprovalRequest, Decision
from config.normalize import NormalizedMCPServer
from mcp_manager import MCPManager


class FakeClient:
    instances: list[FakeClient] = []

    def __init__(self, server: NormalizedMCPServer, sandbox=None) -> None:
        self.server = server
        self.sandbox = sandbox
        self.tools: list[dict] = []
        self.started = False
        self.shutdown_calls = 0
        self.instances.append(self)

    def start(self) -> None:
        self.started = True

    def shutdown(self) -> None:
        self.shutdown_calls += 1


class TestMCPStartupApproval(unittest.TestCase):
    def setUp(self) -> None:
        FakeClient.instances = []

    def test_denied_stdio_server_does_not_create_or_start_client(self):
        policy = ApprovalPolicy(interactive=False, fail_closed=True)
        manager = MCPManager(
            [NormalizedMCPServer(name="local", command="local-server")],
            authorizer=policy.decide_request,
        )

        with mock.patch("mcp_manager.MCPClient", FakeClient):
            errors = manager.start_all()

        self.assertEqual(FakeClient.instances, [])
        self.assertEqual(len(errors), 1)
        self.assertIn("approval denied", errors[0])

    def test_denied_remote_server_does_not_create_network_client(self):
        policy = ApprovalPolicy(interactive=False, fail_closed=True)
        manager = MCPManager(
            [NormalizedMCPServer(name="remote", url="https://example.test/mcp")],
            authorizer=policy.decide_request,
        )

        with mock.patch("mcp_manager.MCPClient", FakeClient):
            errors = manager.start_all()

        self.assertEqual(FakeClient.instances, [])
        self.assertEqual(len(errors), 1)
        self.assertIn("approval denied", errors[0])

    def test_transport_type_produces_precise_side_effect_metadata(self):
        requests: list[ApprovalRequest] = []

        def approve(request: ApprovalRequest) -> Decision:
            requests.append(request)
            return Decision.ONCE

        policy = ApprovalPolicy(responder=approve, interactive=False)
        manager = MCPManager(
            [
                NormalizedMCPServer(
                    name="local", command="local-server", args=["--safe"]
                ),
                NormalizedMCPServer(name="remote", url="https://example.test/mcp"),
            ],
            authorizer=policy.decide_request,
        )

        with mock.patch("mcp_manager.MCPClient", FakeClient):
            errors = manager.start_all()

        self.assertEqual(errors, [])
        self.assertEqual(len(FakeClient.instances), 2)
        local, remote = requests
        self.assertTrue(local.side_effects.external)
        self.assertTrue(local.side_effects.mutating)
        self.assertFalse(local.side_effects.network)
        self.assertEqual(local.targets, ("local-server --safe",))
        self.assertTrue(remote.side_effects.external)
        self.assertTrue(remote.side_effects.network)
        self.assertFalse(remote.side_effects.mutating)
        self.assertEqual(remote.targets, ("https://example.test/mcp",))

    def test_once_requires_approval_again_after_restart(self):
        responder = mock.Mock(return_value=Decision.ONCE)
        policy = ApprovalPolicy(responder=responder, interactive=False)
        manager = MCPManager(
            [NormalizedMCPServer(name="local", command="local-server")],
            authorizer=policy.decide_request,
        )

        with mock.patch("mcp_manager.MCPClient", FakeClient):
            self.assertEqual(manager.start_all(), [])
            manager.shutdown()
            self.assertEqual(manager.start_all(), [])

        self.assertEqual(responder.call_count, 2)

    def test_session_approval_is_reused_after_restart(self):
        responder = mock.Mock(return_value=Decision.SESSION)
        policy = ApprovalPolicy(responder=responder, interactive=False)
        manager = MCPManager(
            [NormalizedMCPServer(name="local", command="local-server")],
            authorizer=policy.decide_request,
        )

        with mock.patch("mcp_manager.MCPClient", FakeClient):
            self.assertEqual(manager.start_all(), [])
            manager.shutdown()
            self.assertEqual(manager.start_all(), [])

        self.assertEqual(responder.call_count, 1)

    def test_authorizer_failure_is_fail_closed(self):
        def broken(_request: ApprovalRequest):
            raise RuntimeError("authorizer unavailable")

        manager = MCPManager(
            [NormalizedMCPServer(name="local", command="local-server")],
            authorizer=broken,
        )

        with mock.patch("mcp_manager.MCPClient", FakeClient):
            errors = manager.start_all()

        self.assertEqual(FakeClient.instances, [])
        self.assertIn("authorizer unavailable", errors[0])


if __name__ == "__main__":
    unittest.main()
