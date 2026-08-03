# nanocode 项目指令

## 项目定位

nanocode 是一个极简的本地终端 coding agent：零外部依赖、纯 Python 标准库实现。它的目标不是做成庞大平台，而是保留一个足够小、足够清楚、能自己继续迭代自己的 agent 核心。

## 技术栈

- **语言**：Python 3，`from __future__ import annotations`，无外部依赖
- **API**：Anthropic Messages API（默认）或 OpenRouter Messages API（优先）
- **架构**：单文件模块化，所有 Python 文件放在项目根目录

## 代码结构

| 模块 | 作用 | 关键类/函数 |
|------|------|------------|
| `nanocode.py` | 薄入口：组装依赖、启动 REPL | `main()` |
| `agent_loop.py` | agent 内层循环、工具批处理 | `run_tool_batch()`, `run_agent_turn()` |
| `api_client.py` | API 调用与重试 | `call_api()` |
| `model_provider.py` | 可注入的模型 provider、流式输出和 usage | `ModelProvider`, `MessagesAPIProvider` |
| `cli_ui.py` | 终端输出 | `print_tool_result()`, `print_status()` |
| `commands.py` | 斜杠命令 | `CommandContext`, `@command`, `handle_command()` |
| `registry.py` | 工具注册与 backend 委派 | `ToolRegistry`, `make_registry()` |
| `tool_backends.py` | 可插拔执行后端 | `BuiltinToolBackend`, `SkillToolBackend`, `MCPToolBackend` |
| `tool_spec.py` | 工具 schema 与 hook 元数据 | `Tool`, `Param`, `HookBinding` |
| `result_types.py` | 统一工具结果协议 | `ToolResult`, `tool_result_is_failure()` |
| `errors.py` | 结构化异常 | `FatalError`, `RetryableError`, `ToolError` |
| `fs_utils.py` | 文件 I/O 帮助函数 | `safe_read()`, `safe_write()` |
| `tool_types.py` | 兼容 re-export 层 | 聚合上述类型供旧导入使用 |
| `tools_builtin.py` | 内置文件和 shell 工具 | `make_builtin_tools(store)` |
| `skills.py` | Skills 发现、系统提示词组装 | `build_system_prompt()`, `load_skill_body()` |
| `hooks.py` | Hook 执行与声明式路由 | `HookRunner`, `HookBinding` |
| `mcp_client.py` | MCP 客户端（stdio + HTTP 传输） | `StdioTransport`, `HTTPTransport`, `MCPClient` |
| `mcp_manager.py` | 多 MCP server 管理 | `MCPManager` |
| `sandbox.py` | 工作区路径、命令和子进程资源策略 | `SandboxPolicy` |
| `memory.py` | sliding window 上下文压缩 | `maybe_compress()`, 90k token budget |
| `planning.py` | 规划能力（plan-first prompt） | `prepare_user_turn()`, `after_tool_nudge()` |
| `session.py` | 会话保存、恢复和崩溃 checkpoint | `SessionStore`, `SessionState` |
| `metrics.py` | 完成率、工具轮次、失败恢复和 token 指标 | `Metrics` |
| `trace_logger.py` | 脱敏 JSONL 执行 trace | `TraceLogger` |
| `snapshots.py` | 变更快照（undo/diff 基线） | `SnapshotStore`, `SnapshotRecorder` |
| `retry.py` | 指数退避重试 | `retry_with_backoff()`, 3 次重试 |
| `patch_utils.py` | Unified diff 应用和生成 | `apply_unified_patch()`, `unified_diff()` |
| `config/` | 配置加载层（Cursor/Claude/Codex 适配器） | `load_all()` → `NanocodeConfig` |

## 编码规范

### 风格

- 中文注释，英文代码标识符
- 函数和类用简短 docstring 解释意图，不解释实现细节
- 用 dataclass 和 Protocol 定义结构，不用裸 dict
- 错误用 `ToolResult` 或结构化异常（`FatalError`/`RetryableError`），不用 `"error:"` 字符串前缀判断

### 新增工具

1. 在 `tools_builtin.py` 的 `make_builtin_tools(store)` 中用 `Tool` 定义，包含 `name`, `description`, `params`, `handler`, `category`, `backend_key`
2. 在 `Tool` 上声明 `before_hooks` / `after_hooks`（`HookBinding`），不要改 `HookRunner` 分支
3. handler 返回 `str` 或 `ToolResult`；失败优先用 `ToolResult.fatal()` 或抛出 `FatalError`
4. 变更类工具通过注入的 `store` 调用 `record_file` / `record_bash`

### 新增命令

1. 在 `commands.py` 中用 `@command("/name")` 装饰器注册
2. 函数签名统一为 `(ctx: CommandContext, args: str) -> None`
3. 通过 `ctx` 读写共享状态（messages、cfg、registry、store 等）

### 新增配置适配器

1. 在 `config/adapters/` 中继承 `ConfigAdapter`，实现 `skill_dirs`, `hooks_config_paths`, `mcp_config_paths`
2. 在 `config/loader.py` 的 `ADAPTERS` 字典中注册
3. 通过 `NANOCODE_PROVIDERS` 环境变量控制是否启用

### 新增工具后端

1. 在 `tool_backends.py` 实现 `ToolBackend` 协议（`supports()` + `execute()`）
2. 在 `make_registry()` 或 `ToolRegistry.add_backend()` 注册
3. 不要在 `ToolRegistry.run()` 里加新的 `if` 分支

## Hook 路由

Hook 事件由 `Tool.before_hooks` / `Tool.after_hooks` 声明，`HookRunner` 只负责执行。

通用事件（所有工具）：
- before: `pre_tool_use`
- after: `post_tool_use`, `post_tool_use_failure`（基于 `ToolResult` 失败语义）

常见专用事件示例：

| 工具 | before | after |
|------|--------|-------|
| `bash` | `before_shell` | `after_shell` |
| `read`/`write`/`edit` | `before_read` | `after_edit`（write/edit/patch） |
| MCP | `before_mcp` | `after_mcp` |

## 核心流程

```
用户输入 → handle_command（斜杠命令）
  → prepare_user_turn（复杂任务注入 plan-first prompt）
  → maybe_compress（接近 token budget 时压缩早期对话）
  → call_api（可重试错误自动退避）
  → 模型返回 content_blocks（text + tool_use）
  → run_tool_batch（并行执行 tool_use，ThreadPoolExecutor max 8 workers）
  → after_tool_nudge（有计划时推送追踪提示）
  → 循环直到模型不再请求工具
```

## 测试

- 测试放在 `tests/` 目录，用 Python `unittest`
- 运行：`python -m pytest tests/` 或 `python -m unittest discover tests`
- 关键测试文件：`test_core.py`（memory/planning/retry/hooks/commands）、`test_files.py`（patch/snapshots）、`test_tool_batch.py`（并行执行顺序）

## 修改原则

- **最小变更**：只改和任务直接相关的行，不顺手重构相邻代码
- **匹配现有风格**：注释密度、命名习惯、代码组织方式和已有代码保持一致
- **不删不改不相关的死代码**：看到了提一句，不要动
- **变更要有可追溯的验证**：写测试或明确验证步骤

## 注意事项

- 文件 I/O 统一走 `fs_utils.safe_read/safe_write/safe_readlines`，不要直接 `open()`
- 变更操作（write/edit/bash）前必须对注入的 `store` 调用 `record_file/record_bash`，否则 undo 无法回退
- 主流程应显式创建并注入 `SnapshotStore`，不要依赖 `get_store()` 全局单例
- MCP 工具名为 `mcp__server__tool` 格式，不要和内置工具冲突
- Hooks 需要用户设置 `NANOCODE_TRUST_HOOKS=1` 才会真正执行
- `edit` 工具要求 `old` 在文件中唯一，除非显式传 `all=true`
