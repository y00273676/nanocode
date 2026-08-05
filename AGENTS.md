# nanocode 项目指令

## 项目定位

nanocode 是一个极简的本地终端 coding agent：零外部依赖、纯 Go 标准库实现。目标是保留一个足够小、足够清楚、能继续迭代自己的 agent 核心。

## 技术栈

- **语言**：Go 1.26，标准库零外部 module
- **平台**：macOS / Linux，amd64 / arm64
- **API**：Anthropic Messages API（默认）或 OpenRouter Messages API（优先）
- **架构**：根目录单一 `package main`；按职责拆分文件，不新增多层包或兼容 facade
- **迁移证据**：G6 已通过；源 revision、冻结 captures 和最终报告保存在 `migration/`

## 代码结构

| 模块 | 作用 | 关键类型/函数 |
|------|------|---------------|
| `main.go` | CLI、依赖组装、REPL、JSON 单任务 | `Main`, `RunNonInteractive` |
| `agent_loop.go` | agent turn、工具批处理与回滚 | `RunToolBatch`, `RunAgentTurn` |
| `model_provider.go` | Messages API、SSE 与 usage | `ModelProvider`, `MessagesAPIProvider` |
| `commands.go` / `cli_ui.go` | 斜杠命令与终端输出 | `CommandContext`, `HandleCommand` |
| `registry.go` / `tool_backends.go` | 工具注册和 backend 委派 | `ToolRegistry`, `MakeRegistry` |
| `tool_spec.go` / `result_types.go` | schema、hook 元数据、统一结果 | `Tool`, `Param`, `HookBinding`, `ToolResult` |
| `tools_builtin.go` | 内置文件和 shell 工具 | `MakeBuiltinTools` |
| `config.go` / `config_adapters.go` | Cursor/Claude/Codex 配置 | `LoadAll`, `NanocodeConfig` |
| `hooks.go` | 声明式 hook 路由 | `HookRunner` |
| `mcp_client.go` / `mcp_manager.go` | stdio/HTTP MCP | `MCPClient`, `MCPManager` |
| `sandbox.go` / `os_isolation.go` | 路径、命令、子进程与 OS 隔离 | `SandboxPolicy` |
| `planning.go` / `memory.go` | 规划和上下文压缩 | `PlanState`, `MaybeCompress` |
| `session.go` / `snapshots.go` | checkpoint、恢复、undo/diff | `SessionStore`, `SnapshotStore` |
| `metrics.go` / `trace_logger.go` | 指标与脱敏 trace | `Metrics`, `TraceLogger` |
| `evals.go` | 13 个确定性离线评测 | `RunEvaluations`, `RunEvalCLI` |

## 编码规范

- 中文注释，英文标识符；导出类型和函数写简短意图注释。
- 领域状态优先用 struct；`map[string]any` 只用于 JSON/协议边界。
- 接口由消费者定义并保持最小；接收接口、返回具体类型。
- 错误保持结构化并支持 `errors.Is/As`；工具失败使用 `ToolResult`，不靠字符串前缀路由。
- 所有 goroutine 必须有清晰停止路径；可取消 I/O 接收 `context.Context`。
- 可观察顺序使用 slice；不得依赖 Go map 遍历顺序。
- 文件 I/O 统一走 `SafeRead` / `SafeWrite` 等帮助函数。
- 变更工具必须使用注入的 `SnapshotStore` 记录文件或 shell 操作，保证 rollback/undo。
- 平台差异使用小型 build-tag 文件；声明支持 macOS/Linux 时必须四目标交叉编译，并至少在两种 OS 原生测试。
- 不得增加外部 Go module；不静默弱化安全、审批、schema 或差分断言。

## 新增工具

1. 在 `MakeBuiltinTools(store)` 中用 `Tool` 声明名称、描述、参数、handler、category 和 backend key。
2. 在 `Tool.BeforeHooks` / `Tool.AfterHooks` 声明 hook；不要向 `HookRunner` 增加按工具名分支。
3. handler 返回文本或 `ToolResult`；失败优先返回结构化 error type。
4. 变更类工具先通过注入的 store 记录，再执行副作用。

## 新增命令与后端

- 命令在 `commands.go` 的有序注册表注册，签名保持 `func(*CommandContext, string)`。
- 新 backend 实现 `ToolBackend` 的最小能力，在 `MakeRegistry` 注册；不要在 `ToolRegistry.Run` 堆叠类型分支。
- MCP 工具名固定为 `mcp__server__tool`，不得与内置工具冲突。

## Hook 路由

通用事件：before `pre_tool_use`；after `post_tool_use` / `post_tool_use_failure`。常见专用事件：bash 的 `before_shell` / `after_shell`，read/write/edit 的 `before_read` / `after_edit`，MCP 的 `before_mcp` / `after_mcp`。只有 `NANOCODE_TRUST_HOOKS=1` 时执行。

## 核心流程

```text
用户输入 → HandleCommand → PrepareUserTurn → MaybeCompress
  → provider.Complete → text/tool_use → RunToolBatch
  → AfterToolNudge → 循环直到无 tool_use
```

只读且 `ParallelSafe` 的连续工具最多 8 个 goroutine 并行；变更工具保持模型顺序。失败的变更批次回滚，全部成功才提交快照。

## 验证

```bash
make fmt-check
make vet
make test
make race
make eval
make release-check
```

测试与实现并列放在 `*_test.go`；每个修复必须有能证明旧实现失败的回归。`make parity` 验证冻结 capture 的完整性。

## 修改原则

- 只改任务相关内容，保留用户已有和不相关变更。
- 显式注入 snapshot、provider、registry、session 等状态，不增加全局单例。
- `edit` 仍要求 old 唯一，除非显式 `all=true`。
- 所有 `TODO(port)` 必须在 `migration/gaps.md` 有编号、行为边界和验证动作。
- 保留 `migration/` 中的源 revision、capture 哈希和最终奇偶性报告。
