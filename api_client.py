from __future__ import annotations

"""旧 API 入口；新代码通过 model_provider 注入 provider。"""

from model_provider import ModelProvider, MessagesAPIProvider, make_default_provider


def call_api(messages, system_prompt, tools_schema):
    """兼容旧调用方，在调用时读取环境变量并执行一次请求。"""
    return make_default_provider().complete(messages, system_prompt, tools_schema)


__all__ = [
    "ModelProvider",
    "MessagesAPIProvider",
    "call_api",
    "make_default_provider",
]
