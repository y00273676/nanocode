from __future__ import annotations

import unittest
from unittest import mock

from errors import RetryableError
from model_provider import CircuitBreaker, FallbackProvider, UsageStats
from retry import retry_with_backoff


class StubProvider:
    def __init__(self, model: str, responses: list[object]) -> None:
        self.model = model
        self.responses = responses
        self.usage = UsageStats()

    def complete(self, messages, system_prompt, tools_schema, *, on_text=None):
        response = self.responses.pop(0)
        if callable(response):
            return response(on_text)
        if isinstance(response, Exception):
            raise response
        return response


class ProviderResilienceTests(unittest.TestCase):
    def test_fallback_provider_uses_next_provider(self):
        primary = StubProvider("primary", [RetryableError("down")])
        secondary = StubProvider(
            "secondary",
            [{"content": [], "usage": {"input_tokens": 2, "output_tokens": 1}}],
        )
        provider = FallbackProvider([primary, secondary])

        response = provider.complete([], "system", [])

        self.assertEqual(response["usage"]["input_tokens"], 2)
        self.assertEqual(provider.usage.input_tokens, 2)

    def test_fallback_does_not_duplicate_partial_stream(self):
        def partial(callback):
            callback("partial")
            raise RetryableError("stream interrupted")

        provider = FallbackProvider(
            [StubProvider("primary", [partial]), StubProvider("secondary", [{}])]
        )
        streamed: list[str] = []

        with self.assertRaises(RetryableError):
            provider.complete([], "system", [], on_text=streamed.append)

        self.assertEqual(streamed, ["partial"])

    def test_circuit_breaker_opens_and_recovers(self):
        breaker = CircuitBreaker(failure_threshold=2, cooldown_seconds=0)
        breaker.record_failure()
        breaker.record_failure()

        breaker.before_request()

        self.assertEqual(breaker.failures, 0)
        self.assertIsNone(breaker.opened_at)

    def test_open_circuit_has_structured_retry_delay(self):
        breaker = CircuitBreaker(failure_threshold=1, cooldown_seconds=60)
        breaker.record_failure()

        with self.assertRaises(RetryableError) as raised:
            breaker.before_request()

        self.assertEqual(raised.exception.error_type, "circuit_open")
        self.assertGreater(raised.exception.retry_after or 0, 0)

    def test_retry_after_is_respected(self):
        calls = 0

        def fail_once():
            nonlocal calls
            calls += 1
            if calls == 1:
                raise RetryableError("limited", retry_after=7)
            return "ok"

        with mock.patch("retry.time.sleep") as sleep:
            result = retry_with_backoff(fail_once, base_delay=1)

        self.assertEqual(result, "ok")
        sleep.assert_called_once_with(7)


if __name__ == "__main__":
    unittest.main()
