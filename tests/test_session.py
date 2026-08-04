from __future__ import annotations

import json
import os
import stat
import tempfile
import time
import unittest

from planning import PlanState, PlanStep
from session import SessionConflictError, SessionStore


class ReverseCodec:
    def encode(self, payload: str) -> str:
        return payload[::-1]

    def decode(self, payload: str) -> str:
        return payload[::-1]


class SessionStoreLoadTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tempdir = tempfile.TemporaryDirectory()
        self.store = SessionStore(os.path.join(self.tempdir.name, "session.json"))

    def tearDown(self) -> None:
        self.tempdir.cleanup()

    def write_payload(self, payload: object) -> None:
        with open(self.store.path, "w", encoding="utf-8") as file:
            json.dump(payload, file)

    def test_load_returns_none_for_invalid_field_containers(self):
        invalid_payloads = (
            {"messages": 1},
            {"plan_state": [1]},
            {"metadata": 1},
            {"messages": [{"role": "user"}, 1]},
            {"plan_state": {"steps": 1}},
            {"plan_state": {"steps": [{}, 1]}},
            {"metadata": []},
        )
        for payload in invalid_payloads:
            with self.subTest(payload=payload):
                self.write_payload(payload)
                self.assertIsNone(self.store.load())

    def test_load_returns_none_for_non_object_json(self):
        for payload in (None, [], 1, "session"):
            with self.subTest(payload=payload):
                self.write_payload(payload)
                self.assertIsNone(self.store.load())

    def test_nullable_or_missing_fields_normalize_to_defaults(self):
        self.write_payload({"messages": None, "plan_state": None, "metadata": None})

        loaded = self.store.load()

        self.assertIsNotNone(loaded)
        self.assertEqual(loaded.messages, [])
        self.assertEqual(loaded.plan_state, PlanState())
        self.assertEqual(loaded.metadata, {})

    def test_normal_plan_state_values_are_normalized(self):
        self.write_payload(
            {
                "plan_state": {
                    "status": "unknown",
                    "steps": [
                        {"text": "keep", "status": "active"},
                        {"text": "normalize", "status": "unknown"},
                        {"text": ""},
                    ],
                    "reason": "manual",
                }
            }
        )

        loaded = self.store.load()

        self.assertIsNotNone(loaded)
        self.assertEqual(loaded.plan_state.status, "abandoned")
        self.assertEqual(
            loaded.plan_state.steps,
            [
                PlanStep("keep", "active"),
                PlanStep("normalize", "pending"),
            ],
        )

    def test_save_load_round_trip_preserves_normal_state(self):
        messages = [
            {"role": "user", "content": "hello"},
            {
                "role": "assistant",
                "content": [{"type": "text", "text": "world"}],
            },
        ]
        plan_state = PlanState(
            status="active",
            steps=[PlanStep("finish", "active")],
            reason="in progress",
        )
        metadata = {"metrics": {"api_requests": 1}, "label": "demo"}

        self.store.save(messages, plan_state, metadata=metadata)
        loaded = self.store.load()

        self.assertIsNotNone(loaded)
        self.assertEqual(loaded.messages, messages)
        self.assertEqual(loaded.plan_state, plan_state)
        self.assertEqual(loaded.metadata, metadata)
        self.assertEqual(
            loaded.to_dict(),
            {
                "messages": messages,
                "plan_state": plan_state.to_dict(),
                "metadata": metadata,
            },
        )

    def test_session_file_is_private(self):
        self.store.save([], PlanState())

        mode = stat.S_IMODE(os.stat(self.store.path).st_mode)

        self.assertEqual(mode, 0o600)

    def test_concurrent_writer_does_not_silently_overwrite(self):
        self.store.save([], PlanState())
        first = SessionStore(self.store.path)
        second = SessionStore(self.store.path)
        self.assertIsNotNone(first.load())
        self.assertIsNotNone(second.load())
        first.save([{"role": "user", "content": "first"}], PlanState())

        with self.assertRaises(SessionConflictError):
            second.save([{"role": "user", "content": "second"}], PlanState())

    def test_expired_session_is_removed(self):
        store = SessionStore(self.store.path, max_age_seconds=1)
        store.save([], PlanState())
        old = time.time() - 10
        os.utime(store.path, (old, old))

        self.assertIsNone(store.load())
        self.assertFalse(os.path.exists(store.path))

    def test_injected_codec_protects_plaintext_at_rest(self):
        store = SessionStore(self.store.path, codec=ReverseCodec())
        store.save([{"role": "user", "content": "sensitive marker"}], PlanState())

        with open(store.path, encoding="utf-8") as file:
            persisted = file.read()
        restored = store.load()

        self.assertNotIn("sensitive marker", persisted)
        self.assertEqual(restored.messages[0]["content"], "sensitive marker")


if __name__ == "__main__":
    unittest.main()
