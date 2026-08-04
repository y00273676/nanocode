"""工具系统兼容 re-export。"""

from __future__ import annotations

from approval import ApprovalDecision, ApprovalPolicy, ApprovalRequest, Decision
from errors import FatalError, RetryableError, ToolError
from fs_utils import safe_read, safe_readlines, safe_write
from result_types import (
    ToolResult,
    format_fatal_result,
    format_retry_exhausted_result,
    format_tool_error,
    normalize_handler_result,
    parse_tool_result_text,
    tool_result_is_failure,
)
from tool_spec import (
    BACKEND_BUILTIN,
    BACKEND_MCP,
    BACKEND_SKILL,
    TOOL_CATEGORY_FILE,
    TOOL_CATEGORY_MCP,
    TOOL_CATEGORY_READ,
    TOOL_CATEGORY_SHELL,
    TOOL_CATEGORY_SKILL,
    HookBinding,
    Param,
    SideEffectMetadata,
    Tool,
)

__all__ = [
    "ApprovalDecision",
    "ApprovalPolicy",
    "ApprovalRequest",
    "Decision",
    "BACKEND_BUILTIN",
    "BACKEND_MCP",
    "BACKEND_SKILL",
    "FatalError",
    "HookBinding",
    "Param",
    "RetryableError",
    "SideEffectMetadata",
    "TOOL_CATEGORY_FILE",
    "TOOL_CATEGORY_MCP",
    "TOOL_CATEGORY_READ",
    "TOOL_CATEGORY_SHELL",
    "TOOL_CATEGORY_SKILL",
    "Tool",
    "ToolError",
    "ToolResult",
    "format_fatal_result",
    "format_retry_exhausted_result",
    "format_tool_error",
    "normalize_handler_result",
    "parse_tool_result_text",
    "safe_read",
    "safe_readlines",
    "safe_write",
    "tool_result_is_failure",
]
