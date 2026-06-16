from __future__ import annotations

"""Anthropic / OpenRouter Messages API 客户端。"""

import json
import os
import urllib.error
import urllib.request

from retry import retry_with_backoff
from tool_types import RetryableError

OPENROUTER_KEY = os.environ.get("OPENROUTER_API_KEY")
API_URL = (
    "https://openrouter.ai/api/v1/messages"
    if OPENROUTER_KEY
    else "https://api.anthropic.com/v1/messages"
)
MODEL = os.environ.get(
    "MODEL",
    "anthropic/claude-opus-4.5" if OPENROUTER_KEY else "claude-opus-4-5",
)


def _call_api_once(messages, system_prompt, tools_schema):
    """单次 API 请求，网络/5xx 错误抛出 RetryableError。"""
    payload = {
        "model": MODEL,
        "max_tokens": 8192,
        "system": system_prompt,
        "messages": messages,
        "tools": tools_schema,
    }
    if not OPENROUTER_KEY:
        payload["tool_choice"] = {"type": "auto", "disable_parallel_tool_use": False}
    request = urllib.request.Request(
        API_URL,
        data=json.dumps(payload).encode(),
        headers={
            "Content-Type": "application/json",
            "anthropic-version": "2023-06-01",
            **(
                {"Authorization": f"Bearer {OPENROUTER_KEY}"}
                if OPENROUTER_KEY
                else {"x-api-key": os.environ.get("ANTHROPIC_API_KEY", "")}
            ),
        },
    )
    try:
        response = urllib.request.urlopen(request, timeout=120)
    except urllib.error.HTTPError as err:
        if err.code in (429, 500, 502, 503, 504):
            raise RetryableError(f"HTTP {err.code}: {err.reason}") from err
        body = err.read().decode(errors="replace")
        raise RuntimeError(f"HTTP {err.code}: {body}") from err
    except (urllib.error.URLError, TimeoutError, OSError) as err:
        raise RetryableError(str(err)) from err
    return json.loads(response.read())


def call_api(messages, system_prompt, tools_schema):
    """把当前对话和工具清单一起发给模型，可重试错误自动退避重试。"""
    return retry_with_backoff(
        lambda: _call_api_once(messages, system_prompt, tools_schema)
    )
