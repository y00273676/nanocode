# nanocode

一个极简的本地终端 coding agent：单一 Go 二进制、无需额外运行时，支持工具调用、skills、hooks 和 MCP。

它的目标不是做成庞大的平台，而是保留一个足够小、足够清楚、能自己继续迭代自己的 agent 核心。

![screenshot](screenshot.png)

## 概览

- **Agent 循环**：模型可以连续调用工具，直到给出最终回答
- **基础工具**：`read`、`write`、`edit`、`glob`、`grep`、`bash`、`undo`、`diff`、`patch`
- **只读子 agent**：父 agent 可通过 `spawn_agent(prompt)` 委派独立调查任务，子 agent 使用独立的 messages、provider、snapshot、runtime、cancellation 和 metrics
- **Skills**：自动发现、列出、加载，模型也能直接调用 `list_skills` / `load_skill`
- **Hooks**：声明式事件路由，支持 prompt / tool / shell / MCP 前后钩子
- **MCP**：支持本地 stdio 和远程 HTTP URL
- **沙箱**：可选的工作区路径限制、Shell 风险拦截和子进程资源限制
- **规划**：复杂任务先出计划，执行中对照计划推进
- **记忆**：基于 token 预算的上下文压缩，固定字段摘要
- **会话**：原子 checkpoint，支持崩溃后恢复
- **可靠执行**：API 指数退避重试、文件变更回滚、结构化失败语义
- **可观测**：完成率/恢复率指标，脱敏 JSONL trace
- **终端体验**：彩色输出，支持简单 Markdown 粗体渲染和流式模型文本

源码构建要求 **Go 1.26**；发布二进制不需要额外运行时或第三方依赖。支持 macOS 和 Linux（amd64/arm64）。

## 当前状态

`nanocode` 现在已经具备本地生产使用所需的执行治理基线：

- 会把用户输入送到 Anthropic 或 OpenRouter 的 Messages API
- 会把模型返回的 `tool_use` 在本地执行，再把 `tool_result` 塞回上下文
- 会自动发现项目和用户目录中的 skills、hooks、MCP 配置
- 会在终端里展示工具执行过程、流式模型文本、usage 和执行指标
- 会自动保存会话，支持崩溃后恢复最近一次 checkpoint
- 有副作用的文件、Shell 和 MCP 操作执行前经过 once/session/deny 审批
- 每个任务有工具轮次、token、时长、重复调用和无进展上限
- 默认限制在工作区，并在可用时自动启用宿主 OS 隔离
- 支持非交互 JSON 调用、配置诊断和脱敏 trace 回放

路线图中的执行内核、MCP/provider 可靠性、任务状态、发布配置、基础 trace 和第一版只读子 agent MVP 已实现；向量数据库和 GUI 仍未纳入范围。详见 [ROADMAP.md](ROADMAP.md)。

### 第一版只读子 agent

父 agent 可通过 `spawn_agent(prompt)` 把独立调查任务交给子 agent。子 registry 只允许 `read`、`glob`、`grep`、`list_skills`、`load_skill`，不能写文件、使用 `bash` 或 MCP，也不能递归调用 `spawn_agent`。

多个连续的 `spawn_agent` 可复用现有最多 8 个 worker 的有界并行；启用 hooks 时按现有规则串行。每次 spawn 都会产生额外模型网络请求和费用，按 `external/network` 影响走审批；非交互模式默认 fail-closed。子 agent 只返回最终文本和运行元数据，TUI 暂无子任务实时树。

这是只读调查 MVP，不包含共享写协作或文件冲突合并。

## 工作方式

1. 终端 REPL 读取用户输入
2. `HandleCommand` 判断是否为斜杠命令，否则进入 agent 循环
3. `PrepareUserTurn`：若判断为复杂任务且尚无活动计划，注入 plan-first 提示
4. `MaybeCompress`：接近 token 预算时压缩早期对话为摘要
5. 通过 Anthropic / OpenRouter **Messages API** 发送消息，并附带 `tools`
6. 可重试错误（408/429/500/502/503/504 等）自动指数退避重试，最多 3 次
7. 如果模型返回 `tool_use`，`RunToolBatch` 在本地执行对应工具
8. `AfterToolNudge`：有活动计划时根据成败推送计划追踪提示
9. 将工具结果作为 `tool_result` 追加回对话
10. 重复，直到模型不再请求工具

```mermaid
flowchart TB
    User[用户输入] --> Cmd{斜杠命令?}
    Cmd -- 是 --> Command[执行命令]
    Cmd -- 否 --> Plan[PrepareUserTurn: 复杂任务注入计划提示]
    Plan --> Compress[MaybeCompress: 压缩早期对话]
    Compress --> Api[CallAPI / ModelProvider.Complete]
    Api --> Retry{可重试错误?}
    Retry -- 是 --> Api
    Retry -- 否 --> Model[模型返回 text / tool_use]
    Model --> Tools[RunToolBatch: 本地工具 / MCP / skills]
    Tools --> Rollback{批次失败?}
    Rollback -- 是 --> RB[回滚本批文件变更]
    Rollback -- 否 --> Commit[提交快照]
    RB --> Results[tool_result]
    Commit --> Results
    Results --> Nudge[AfterToolNudge: 计划追踪]
    Nudge --> Api
    Model --> Final[最终回答]
```

## 工具

| 工具 | 作用 | 说明 |
|------|------|------|
| `read` | 读取文件 | 支持行号、`offset`、`limit` |
| `write` | 写入文件 | 直接覆盖写入整个文件 |
| `edit` | 替换内容 | 默认要求 `old` 唯一；`all=true` 可替换全部 |
| `glob` | 匹配文件 | 递归匹配并按最近修改时间排序 |
| `grep` | 搜索文本 | 正则搜索，最多返回 50 条结果 |
| `spawn_agent` | 委派独立调查 | 只读 MVP；子 agent 只能调用 `read`、`glob`、`grep`、`list_skills`、`load_skill` |
| `bash` | 执行命令 | stdout / stderr 合并输出，墙钟超时 30 秒，结果最多 100k 字符 |
| `undo` | 撤销文件修改 | 回退最近一批 write/edit/patch；不承诺撤销 bash 副作用 |
| `diff` | 查看文件差异 | 对比文件和最近一次修改前的基线 |
| `patch` | 应用补丁 | 应用 unified diff hunks |

工具和 MCP 工具都会一起暴露给模型。

### 工具并行与回滚

模型一轮内可能返回多个 `tool_use`，`RunToolBatch` 按以下规则执行：

- 只有连续且标记为 `parallel_safe` 的只读工具（如 `read`、`glob`、`grep`、`spawn_agent`）才用有界 goroutine（最多 8 workers）并行；并行还需 hooks 未启用，避免钩子副作用竞态。
- `write`/`edit`/`patch`/`bash`/`undo`/MCP 等变更类工具按模型给出的顺序串行执行。
- 同一批次中任一变更类工具失败时，自动 `SnapshotStore.RollbackBatch` 回滚本批已写入的文件变更，避免留下半成品；回滚后已成功工具的结果标记为 `rolled_back`，提示模型重试。
- 全部成功才 `SnapshotStore.CommitBatch` 提交快照，供后续 `/undo`、`/diff` 使用。

`undo` 只保证回退 nanocode 通过 `write`/`edit`/`patch` 记录的文件修改。Shell 命令可能产生任意副作用，系统不会再用隐藏用户工作区改动的方式假装这些副作用可以安全撤销。

## Skills

可用 skills 会被扫描并注入系统提示词，模型也可以直接调用：

- `list_skills`：列出当前可用 skills
- `load_skill`：按名称、id 或路径加载 skill 全文

### 查找路径

- `~/.cursor/skills`
- `./.cursor/skills`
- `~/.claude/skills`
- `./.claude/skills`
- `~/.agents/skills`
- `./.agents/skills`

### 手动命令

- `/skills`：列出当前已发现的 skills
- `/skill <name>`：把某个 skill 全文加载进上下文

## Hooks

Hooks 会在相关事件前后触发，并以 JSON stdin/stdout 的方式执行外部命令。事件由 `Tool` 上的 `before_hooks` / `after_hooks` 声明，`HookRunner` 只负责执行，不在分支里硬编码。

### 关键行为

- 默认禁用 hooks；只有设置 `NANOCODE_TRUST_HOOKS=1` 后才会执行
- hook 可以返回 JSON，来修改 prompt、输入或权限结果
- 如果 hook 返回非 JSON 文本，会被当作 `agent_message`

### 事件

通用事件（所有工具）：`pre_tool_use`（before）、`post_tool_use` / `post_tool_use_failure`（after，后者基于 `ToolResult` 失败语义）。常见专用事件示例：

| 工具 | before | after |
|------|--------|-------|
| `bash` | `before_shell` | `after_shell` |
| `read`/`write`/`edit` | `before_read` | `after_edit`（write/edit/patch） |
| MCP | `before_mcp` | `after_mcp` |

### 手动命令

- `/hooks`：列出当前已加载的 hooks

### 配置位置

- Cursor：`~/.cursor/hooks.json`、`./.cursor/hooks.json`
- Claude Code：`~/.claude/settings.json`、`./.claude/settings.json`、`./hooks/hooks.json`
- Codex：`~/.codex/hooks.json`、`./.codex/hooks.json`、`./hooks/hooks.json`

## MCP

MCP server 支持两种方式：

- **stdio**：通过命令启动本地进程
- **HTTP URL**：通过远程 HTTP endpoint 连接

会自动完成初始化、带分页的 `tools/list`，监听工具列表变化通知，并把工具映射成 `mcp__server__tool` 的形式供模型调用。stdio 请求有超时和 stderr drain、异常启动清理；HTTP 支持 timeout、自定义 headers 和 session 清理。MCP 工具注册时保留服务端原始 `inputSchema`，`isError` 会转换为结构化失败，并保留富内容块（不只提取 text）。

### 配置位置

- Cursor：`~/.cursor/mcp.json`、`./.cursor/mcp.json`
- Claude Code：`~/.claude/.mcp.json`、`~/.claude/mcp.json`、`./.mcp.json`
- Codex：`~/.codex/mcp.json`、`./.codex/mcp.json`

## 规划

规划不作为独立模块，而是 prompt 注入 + agent 循环里的少量状态追踪：

- `PrepareUserTurn` 用启发式判断是否为多步骤复杂任务（关键词、动作数量、编号列表等），若是且尚无活动计划，追加 plan-first 提示，要求模型先输出 `[PLAN] ... [/PLAN]` 包裹的编号计划（3–7 步）。
- 执行中模型更新计划，用标记区分状态：`[x]` 完成、`[→]` 进行中、` ` 待办。
- `UpdatePlanState` 只用当前 assistant 响应中的新计划更新会话级 `PlanState`。
- `AfterToolNudge` 在有活动计划时，根据工具成败推送 `FailureNudge`（步骤失败，回顾并修订计划）或 `ContinueNudge`（步骤完成，更新计划后继续）。
- 计划本身存在于 messages 里，由模型读写，不依赖外部存储。

`/plan` 查看当前计划；`/plan complete` 或 `/plan abandon` 更新状态。

## 记忆与上下文压缩

`MaybeCompress` 实现 sliding window + token 预算感知压缩：

- 默认 token 预算 90,000，达到 85% 阈值或用户轮次超过 6 轮时触发（`/compact` 可强制）。
- 把早期对话压成一条摘要消息，**不额外调 LLM**，而是按固定字段抽取：`[User constraints]`、`[Modified files]`、`[Test results]`、`[Key decisions]`、`[Remaining steps]`。
- 摘要保留用户约束、修改文件（从 `write`/`edit`/`patch` 的参数抽取）、测试结果（含 test/pytest/unittest/failed/passed 关键词的 tool_result）、关键决策和剩余计划步骤。
- 重复压缩时解析已有摘要分区并继承，避免历史丢失。
- token 估算用字符数 / 4 的粗略值，并预留 system prompt、tools schema 和模型回复的余量。

## 会话与恢复

- `SessionStore` 以原子方式保存 messages 和 `PlanState`，避免崩溃写入半截文件。
- 每次 agent 内层循环结束调用 `checkpoint`，自动保存最近状态。
- 启动时若发现 checkpoint，可恢复最近一次会话。
- `/save`、`/restore` 提供手动保存与恢复。
- 会话目录和文件使用 `0700`/`0600` 权限，跨进程版本检查和文件锁避免静默覆盖。
- `NANOCODE_SESSION_MAX_AGE_DAYS` 可设置保留期限；`NANOCODE_SESSION_ENCRYPTION_KEY` 可配置兼容 Fernet 的认证加密。

## 重试

`RetryWithBackoff` 对 `RetryableError` 做指数退避：最多 3 次，基础延迟 1 秒，退避 `1s → 2s → 4s`。HTTP 408/409/425/429/500/502/503/504 及网络错误转换为可重试错误；流式错误也按 `overload`/`rate_limit`/`timeout`/`unavailable` 等标记判断是否可重试。超过重试次数后向用户报告失败，不进入下一轮工具循环。

## 指标与 Trace

### 指标

`Metrics` 记录一次会话的可观测执行指标，`/status` 可查看：

- API 请求数 / 失败数
- 工具轮次、执行工具数、失败工具数
- 失败批次数、恢复批次数、恢复率（`recovered / failed_batches`）
- 任务开始 / 完成 / 放弃数、完成率（`completed / started`）
- 输入 / 输出 token 累计

### Trace

`TraceLogger` 可选写入 JSONL 执行 trace，记录 task/turn/batch/tool 关联、审批、重试、回滚和运行终止事件：

- 默认关闭，`NANOCODE_TRACE=1` 开启，输出到 `~/.nanocode/traces/<工作区哈希>.jsonl`。
- 递归脱敏：键名匹配 `api_key`/`token`/`secret`/`password`/`authorization`/`credential` 等的字段置为 `[REDACTED]`，值匹配 `sk-...`/`Bearer ...` 的字符串也替换。
- 每条记录带 UTC 时间戳，按行原子追加，线程安全。
- 工具输入输出只保存脱敏摘要和哈希；trace 支持大小轮转、有限保留及 `/trace failures` 失败时间线。

## 配置

### 环境变量

| 变量 | 作用 |
|------|------|
| `ANTHROPIC_API_KEY` | 直连 Anthropic 时必填 |
| `ANTHROPIC_API_URL` | 覆盖 Anthropic endpoint，默认 `https://api.anthropic.com/v1/messages` |
| `OPENROUTER_API_KEY` | 使用 OpenRouter 时必填，且优先于 Anthropic |
| `OPENROUTER_API_URL` | 覆盖 OpenRouter endpoint，默认 `https://openrouter.ai/api/v1/messages` |
| `OPENAI_API_KEY` | OpenAI 或 OpenAI-compatible provider 的 API key；本地服务可留空 |
| `OPENAI_API_URL` | OpenAI-compatible Chat Completions 完整 endpoint |
| `MODEL` | 覆盖默认模型名（Anthropic 默认 `claude-opus-4-5`，OpenRouter 默认 `anthropic/claude-opus-4.5`） |
| `ANTHROPIC_MODEL` / `OPENROUTER_MODEL` / `OPENAI_MODEL` | 为各 provider 指定模型 |
| `NANOCODE_CONFIG_FILE` | 覆盖用户配置文件路径；默认 `~/.nanocode/config.json` |
| `NANOCODE_PROVIDERS` | 控制加载哪些 provider，默认 `cursor,claude,codex` |
| `NANOCODE_TRUST_HOOKS` | 设置为 `1` 表示接受 hooks 执行 |
| `MCP_PROTOCOL_VERSION` | 覆盖 MCP 协议版本，默认 `2025-06-18` |
| `API_TIMEOUT` | Messages API 请求超时，默认 120 秒 |
| `NANOCODE_SESSION_FILE` | 覆盖会话 checkpoint 文件路径 |
| `NANOCODE_SESSION_MAX_AGE_DAYS` | 会话最大保留天数 |
| `NANOCODE_SESSION_ENCRYPTION_KEY` | 使用 URL-safe base64 Fernet 密钥进行认证加密 |
| `NANOCODE_TRACE` | 设置为 `1` 开启 JSONL trace |
| `NANOCODE_TRACE_FILE` | 覆盖 JSONL trace 文件路径 |
| `NANOCODE_TRACE_MAX_BYTES` / `NANOCODE_TRACE_RETENTION` | trace 轮转大小和保留份数 |
| `NANOCODE_APPROVAL_INTERACTIVE` | 是否允许终端收集 once/session/deny 审批 |
| `NANOCODE_APPROVAL_FAIL_CLOSED` | 审批器不可用时是否拒绝，默认开启 |
| `NANOCODE_MAX_TOOL_ROUNDS` | 每任务最大工具轮次，默认 50 |
| `NANOCODE_MAX_TOKENS` | 每任务最大总 token，默认 1000000 |
| `NANOCODE_MAX_DURATION_SECONDS` | 每任务最长时间，默认 3600 秒 |
| `NANOCODE_MAX_COST_USD` | provider 返回费用时采用的可选费用上限 |

### 沙箱

沙箱默认使用 `workspace` 模式；可通过 `NANOCODE_SANDBOX` 调整：

| 变量 | 作用 |
|------|------|
| `NANOCODE_SANDBOX` | `workspace`（默认）限制工作区；`strict` 额外拦截提权、主机破坏和网络命令；`off` 关闭 |
| `NANOCODE_SANDBOX_ROOT` | 沙箱工作区根目录，默认是启动 nanocode 时的当前目录 |
| `NANOCODE_SANDBOX_EXTRA_PATHS` | 额外允许访问的目录，多个路径用系统路径分隔符连接 |
| `NANOCODE_SANDBOX_NETWORK` | `allow` 或 `deny`；`strict` 默认是 `deny`，也会拒绝远程 HTTP MCP |
| `NANOCODE_SANDBOX_TIMEOUT` | Shell 子进程墙钟超时，默认 30 秒 |
| `NANOCODE_SANDBOX_MAX_OUTPUT` | Shell 最大输出字符数，默认 100000 |
| `NANOCODE_SANDBOX_MAX_CPU_SECONDS` | POSIX 子进程 CPU 秒数上限，可选 |
| `NANOCODE_SANDBOX_MAX_MEMORY_MB` | POSIX 子进程虚拟内存上限，可选 |
| `NANOCODE_SANDBOX_MAX_PROCESSES` | POSIX 子进程数量上限，可选 |
| `NANOCODE_SANDBOX_MAX_FILE_MB` | POSIX 子进程单文件大小上限，可选 |
| `NANOCODE_SANDBOX_ENV_ALLOW` | 额外传给子进程的环境变量名白名单 |
| `NANOCODE_OS_SANDBOX` | `auto`（默认）、`none`、`sandbox-exec`、`bubblewrap` 或 `docker` |
| `NANOCODE_OS_SANDBOX_DOCKER_IMAGE` | Docker 隔离后端使用的镜像 |

例如，只允许 agent 操作当前项目：

```bash
export NANOCODE_SANDBOX=workspace
./build/nanocode
```

更严格的策略：

```bash
export NANOCODE_SANDBOX=strict
export NANOCODE_SANDBOX_MAX_MEMORY_MB=1024
./build/nanocode
```

标准库策略负责路径、命令和资源上限；OS backend 进一步包装 bash、hooks 和 stdio MCP。`auto` 在宿主没有可用 backend 时会明确显示降级状态，显式指定而不可用则 fail-closed。

### 兼容边界

- 配置匹配器和 `grep` 使用 Go RE2。lookaround、反向引用、条件表达式等 Python-only 正则会以稳定的 `unsupported_regex` 失败，不会退化成更宽松的匹配。
- 子进程 CPU、地址空间、进程数和文件大小上限在 macOS/Linux 中由受限 helper 进程应用；未声明支持的平台会 fail closed。
- 非交互 JSON 模式要求能安全隔离进程 stdout，因此当前只声明支持 macOS/Linux。

### 提供商

nanocode 会从这些 provider 里读取配置并合并，用 `NANOCODE_PROVIDERS` 控制启用哪些：

- `cursor`
- `claude`
- `codex`

每个 provider 有独立的 skills 目录、hooks 配置路径和 MCP 配置路径（见上文各章节）。

## 使用

从源码构建 CLI：

```bash
make build
./build/nanocode
```

安装后可用以下命令确认发行版本：

```bash
./build/nanocode --version
```

生产脚本可先诊断配置，再执行单次 JSON 任务：

```bash
./build/nanocode --diagnose
./build/nanocode --prompt "修复测试并报告结果" --json
```

退出码固定为：`0` 成功、`1` 内部错误、`2` 参数错误、`3` 配置错误、`4` 任务未完成。非交互模式不会弹出审批提示，未预先授权的副作用默认拒绝。

配置 Anthropic 后运行：

```bash
export ANTHROPIC_API_KEY="your-key"
./build/nanocode
```

### OpenRouter

```bash
export OPENROUTER_API_KEY="your-key"
./build/nanocode
```

指定模型：

```bash
export OPENROUTER_API_KEY="your-key"
export MODEL="openai/gpt-5.2"
./build/nanocode
```

### 用户配置文件与 LiteLLM

不想长期设置环境变量时，可创建 `~/.nanocode/config.json`。例如接入本机 LiteLLM：

```json
{
  "llm": {
    "provider": "openai",
    "api_url": "http://127.0.0.1:4000/v1/chat/completions",
    "api_key": "sk-litellm",
    "model": "coding-model",
    "timeout_seconds": 120
  }
}
```

`provider` 可选 `openai`、`openrouter` 或 `anthropic`。配置文件只选择一个模型
provider；对应环境变量仍可临时覆盖文件中的值。配置包含密钥时建议执行
`chmod 600 ~/.nanocode/config.json`。LiteLLM 的 `model` 应填写其暴露的模型名或 alias，
并确保后端模型支持 `tools/tool_calls`。

## 命令

| 命令 | 作用 |
|------|------|
| `/c` | 清空对话历史（同时清空计划和快照） |
| `/q` 或 `exit` | 退出程序 |
| `/hooks` | 列出当前 hooks |
| `/skills` | 列出当前 skills |
| `/skill <name>` | 加载某个 skill 到上下文 |
| `/undo` | 撤销最近一批文件修改 |
| `/diff <path>` | 查看文件修改差异 |
| `/status` | 查看 provider、usage、沙箱和执行指标 |
| `/plan` | 查看当前计划；`/plan complete` 或 `/plan abandon` 更新状态 |
| `/compact` | 立即压缩较早对话 |
| `/save` / `/restore` | 手动保存或恢复会话 |
| `/trace [failures] [path]` | 回放 trace 或查看失败时间线 |

## 开发检查

格式化 Go 代码：

```bash
make fmt
```

运行默认静态与测试门：

```bash
make check
```

运行测试：

```bash
make test
```

运行不需要 API key 的确定性端到端评测：

```bash
make eval
```

评测覆盖完整 agent turn、文件修改与回滚、测试修复、会话恢复、上下文压缩、MCP
恢复、prompt injection、秘密环境变量、混淆 Shell、恶意 MCP 和符号链接逃逸。默认阈值会检查
完成率、失败恢复率、工具轮数和人工介入情况；需要机器可读报告时可运行
`./build/nanocode evals --json report.json`。

构建 macOS/Linux、amd64/arm64 四种归档并验证校验和、文件清单和本机二进制：

```bash
make release-check
```

Go 测试与实现并列放在根目录的 `*_test.go`。`make parity` 验证已冻结的迁移 capture 未被意外改写；完整 G6 结果见 `migration/final-parity-report.md`。

## 代码结构

| 模块 | 作用 | 关键类/函数 |
|------|------|------------|
| `main.go` | 参数解析、依赖组装、REPL 与 JSON 单任务入口 | `Main()`, `RunNonInteractive()` |
| `agent_loop.go` | agent 内层循环、工具批处理与回滚 | `RunToolBatch()`, `RunAgentTurn()` |
| `subagent.go` | 只读子 agent 生命周期与工具后端 | `SubagentRunner`, `SpawnAgentTool()` |
| `model_provider.go` | Messages API、SSE、重试分类和 usage | `ModelProvider`, `MessagesAPIProvider` |
| `commands.go` / `cli_ui.go` | 斜杠命令与终端渲染 | `HandleCommand()`, `PrintStatus()` |
| `registry.go` / `tool_backends.go` | 工具注册和 builtin/skill/MCP backend | `ToolRegistry`, `MakeRegistry()` |
| `tools_builtin.go` | read/write/edit/glob/grep/bash 等内置工具 | `MakeBuiltinTools()` |
| `config.go` / `config_adapters.go` | Cursor/Claude/Codex 配置发现 | `LoadAll()` |
| `hooks.go` | 声明式 hook 执行 | `HookRunner` |
| `mcp_client.go` / `mcp_manager.go` | stdio/HTTP MCP 与多 server 管理 | `MCPClient`, `MCPManager` |
| `sandbox.go` / `os_isolation.go` | 工作区、子进程和 OS 隔离策略 | `SandboxPolicy` |
| `planning.go` / `memory.go` | plan-first 状态和上下文压缩 | `PlanState`, `MaybeCompress()` |
| `session.go` / `snapshots.go` | checkpoint、恢复、undo/diff | `SessionStore`, `SnapshotStore` |
| `metrics.go` / `trace_logger.go` | 指标与脱敏 JSONL trace | `Metrics`, `TraceLogger` |
| `evals.go` | 13 个确定性离线 agent 评测 | `RunEvaluations()`, `RunEvalCLI()` |

## 示例

```text
────────────────────────────────────────
❯ what files are here?
────────────────────────────────────────

⏺ Glob(**/*.go)
  ⎿  main.go

⏺ The Go entry point is main.go.
```

## 备注

- 这是一个轻量项目，不追求完整复刻 Claude Code 的全部能力
- README 会尽量跟随当前实现更新，避免把“计划中”的能力写成“已完成”

## License

本项目采用 [MIT License](LICENSE)。发布记录见 [CHANGELOG.md](CHANGELOG.md)。
