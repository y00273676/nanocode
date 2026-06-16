# nanocode

一个极简的本地终端 coding agent：零依赖、Python 实现、支持工具调用、skills、hooks 和 MCP。

它的目标不是做成庞大的平台，而是保留一个足够小、足够清楚、能自己继续迭代自己的 agent 核心。

![screenshot](screenshot.png)

## 概览

- **Agent 循环**：模型可以连续调用工具，直到给出最终回答
- **基础工具**：`read`、`write`、`edit`、`glob`、`grep`、`bash`
- **Skills**：自动发现、列出、加载，模型也能直接调用 `list_skills` / `load_skill`
- **Hooks**：支持 prompt / tool / shell / MCP 前后钩子
- **MCP**：支持本地 stdio 和远程 HTTP URL
- **对话历史**：支持多轮上下文
- **终端体验**：彩色输出，支持简单 Markdown 粗体渲染

## 当前状态

`nanocode` 现在已经可以作为一个**本地终端 coding agent 的 MVP** 使用：

- 会把用户输入送到 Anthropic 或 OpenRouter 的 Messages API
- 会把模型返回的 `tool_use` 在本地执行，再把 `tool_result` 塞回上下文
- 会自动发现项目和用户目录中的 skills、hooks、MCP 配置
- 会在终端里展示工具执行过程和结果

如果拿它和 Claude Code / Cursor Agent 这种更成熟的产品比，后面还可以继续补（详细路线图见 [ROADMAP.md](ROADMAP.md)）：

- 更全的 MCP 能力面，比如 resources、prompts、订阅和更完整的传输兼容
- 更强的上下文管理，比如自动摘要、历史裁剪、长期记忆、文件索引
- 更严格的权限层和审计能力
- 更完整的任务编排，比如计划、子任务、并行调用、重试和回滚
- 更稳的测试矩阵和真实集成回归

## 工作方式

1. 终端 REPL 读取用户输入
2. 通过 Anthropic / OpenRouter **Messages API** 发送消息，并附带 `tools`
3. 如果模型返回 `tool_use`，本地执行对应工具
4. 将工具结果作为 `tool_result` 追加回对话
5. 重复，直到模型不再请求工具

```mermaid
flowchart TB
    User[用户输入] --> Api[call_api]
    Api --> Model[模型返回 text / tool_use]
    Model --> Tools[本地工具 / MCP / skills]
    Tools --> Results[tool_result]
    Results --> Api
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
| `bash` | 执行命令 | stdout / stderr 合并输出，超时 30 秒 |

工具和 MCP 工具都会一起暴露给模型。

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

Hooks 会在相关事件前后触发，并以 JSON stdin/stdout 的方式执行外部命令。

### 关键行为

- 默认会提示你设置 `NANOCODE_TRUST_HOOKS=1`，用于确认你接受 hooks 执行
- hook 可以返回 JSON，来修改 prompt、输入或权限结果
- 如果 hook 返回非 JSON 文本，会被当作 `agent_message`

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

会自动完成初始化、`tools/list`，并把工具映射成 `mcp__server__tool` 的形式供模型调用。

### 配置位置

- Cursor：`~/.cursor/mcp.json`、`./.cursor/mcp.json`
- Claude Code：`~/.claude/.mcp.json`、`~/.claude/mcp.json`、`./.mcp.json`
- Codex：`~/.codex/mcp.json`、`./.codex/mcp.json`

## 配置

### 环境变量

| 变量 | 作用 |
|------|------|
| `ANTHROPIC_API_KEY` | 直连 Anthropic 时必填 |
| `OPENROUTER_API_KEY` | 使用 OpenRouter 时必填，且优先于 Anthropic |
| `MODEL` | 覆盖默认模型名 |
| `NANOCODE_PROVIDERS` | 控制加载哪些 provider，默认 `cursor,claude,codex` |
| `NANOCODE_TRUST_HOOKS` | 设置为 `1` 表示接受 hooks 执行 |
| `MCP_PROTOCOL_VERSION` | 覆盖 MCP 协议版本，默认 `2025-06-18` |

### 提供商

nanocode 会从这些 provider 里读取配置并合并：

- `cursor`
- `claude`
- `codex`

## 使用

```bash
export ANTHROPIC_API_KEY="your-key"
python nanocode.py
```

### OpenRouter

```bash
export OPENROUTER_API_KEY="your-key"
python nanocode.py
```

指定模型：

```bash
export OPENROUTER_API_KEY="your-key"
export MODEL="openai/gpt-5.2"
python nanocode.py
```

## 命令

| 命令 | 作用 |
|------|------|
| `/c` | 清空对话历史 |
| `/q` 或 `exit` | 退出程序 |
| `/hooks` | 列出当前 hooks |
| `/skills` | 列出当前 skills |
| `/skill <name>` | 加载某个 skill 到上下文 |

## 代码结构

| 模块 | 作用 |
|------|------|
| `nanocode.py` | 薄入口：组装依赖、启动 REPL |
| `agent_loop.py` | agent 内层循环、工具批处理 |
| `api_client.py` | Anthropic / OpenRouter API 调用 |
| `cli_ui.py` | 终端输出与状态摘要 |
| `commands.py` | 斜杠命令注册与处理 |
| `registry.py` | 工具注册与 backend 委派 |
| `tool_backends.py` | builtin / skill / MCP 执行后端 |
| `tool_spec.py` | `Tool`、`Param`、`HookBinding` 定义 |
| `result_types.py` | 统一 `ToolResult` 协议 |
| `errors.py` | `ToolError` / `FatalError` / `RetryableError` |
| `fs_utils.py` | `safe_read` / `safe_write` 等文件 I/O |
| `tool_types.py` | 兼容 re-export 层 |
| `tools_builtin.py` | 内置工具定义（`make_builtin_tools(store)`） |
| `skills.py` | skills 发现、列表、加载和系统提示词 |
| `hooks.py` | hooks 执行与声明式事件路由 |
| `mcp_client.py` | MCP stdio / HTTP 客户端 |
| `mcp_manager.py` | 多 MCP server 管理 |
| `snapshots.py` | 变更快照（undo/diff 基线） |
| `config/` | Cursor / Claude Code / Codex 配置适配器 |

## 示例

```text
────────────────────────────────────────
❯ what files are here?
────────────────────────────────────────

⏺ Glob(**/*.py)
  ⎿  nanocode.py

⏺ There's one Python file: nanocode.py
```

## 备注

- 这是一个轻量项目，不追求完整复刻 Claude Code 的全部能力
- README 会尽量跟随当前实现更新，避免把“计划中”的能力写成“已完成”

## License

MIT
