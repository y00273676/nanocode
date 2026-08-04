from __future__ import annotations

import time
from collections.abc import Callable
from typing import TypeVar

from tool_types import RetryableError

T = TypeVar("T")
RetryObserver = Callable[[int, float, RetryableError], None]

MAX_RETRIES = 3
BASE_DELAY_SEC = 1.0


def retry_with_backoff(
    fn: Callable[[], T],
    *,
    max_attempts: int = MAX_RETRIES,
    base_delay: float = BASE_DELAY_SEC,
    on_retry: RetryObserver | None = None,
) -> T:
    """对可重试错误做指数退避重试。"""
    last_err: RetryableError | None = None
    for attempt in range(max_attempts):
        try:
            return fn()
        except RetryableError as err:
            last_err = err
            if attempt >= max_attempts - 1:
                break
            delay = max(
                base_delay * (2**attempt),
                float(getattr(err, "retry_after", 0.0) or 0.0),
            )
            if on_retry:
                on_retry(attempt + 1, delay, err)
            time.sleep(delay)
    raise last_err  # type: ignore[misc]
