# SOLID 重构执行清单

## 背景

当前 `nanocode` 已经具备 agent 循环、内置工具、skills、hooks 和 MCP 等核心能力，但从 `SOLID` 角度看，仍有几类设计问题会持续抬高维护成本：

- 错误协议不统一，导致同一类失败在不同模块里判断方式不同
- 文件变更状态依赖全局单例，测试与替换实现不够自然
- `ToolRegistry` 仍承担后端分发细节，扩展新工具来源需要修改核心逻辑
- `HookRunner` 通过硬编码分支决定事件路由，新增工具行为不够开放
- `nanocode.py` 同时负责 API、UI、命令、调度和主循环，职责过重

这份文档把重构方案细化为“按文件的具体改动清单”，目标是分阶段落地，尽量避免一次性大改。

## 重构目标

### 目标 1：统一工具结果协议

所有工具执行结果都走同一套结构，避免继续混用 JSON 错误和 `"error: ..."` 字符串。

### 目标 2：消除主流程对全局 `SnapshotStore` 的硬依赖

文件快照、撤销、baseline 跟踪改为显式注入，保留兼容入口但不再让主流程依赖全局状态。

### 目标 3：让工具执行后端可插拔

将 builtin / skill / MCP 的执行逻辑从 `ToolRegistry` 中拆出，让 registry 只负责注册、查找和委派。

### 目标 4：让 hook 路由声明化

工具该触发哪些 hook，不应继续散落在 `HookRunner` 的分支逻辑里。

### 目标 5：把 `nanocode.py` 收敛为组合入口

主入口只做 wiring，不再直接承载 API、UI、命令处理和 agent orchestration 细节。

## 目标结构

重构完成后，建议代码结构逐步收敛到如下形态：

```text
nanocode.py
agent_loop.py
api_client.py
cli_ui.py
commands.py
registry.py
tool_backends.py
tool_spec.py
result_types.py
fs_utils.py
hooks.py
snapshots.py
tools_builtin.py
```

不要求一次性完成全部结构迁移，但新增抽象应尽量朝这个方向演进。

## Phase 1：统一 `ToolResult` 协议

### 目标

先修复当前最容易引发行为不一致的问题：工具失败的表达方式不统一。

### 涉及文件和改动清单

#### `tool_types.py`

需要做的改动：

- 新增统一结果类型，例如 `ToolResult`
- 为结果类型提供统一的 `is_failure()`、`to_model_text()` 方法
- 将 `format_fatal_result()`、`format_retry_exhausted_result()`、`format_tool_error()` 收敛为统一出口
- 评估是否把结果相关定义拆到新文件 `result_types.py`

建议新增：

```python
@dataclass
class ToolResult:
    ok: bool
    content: str
    error_type: str = ""
    retryable: bool = False
    suggestion: str = ""

    def is_failure(self) -> bool:
        return not self.ok

    def to_model_text(self) -> str:
        ...
```

执行要求：

- 继续保留模型可消费的文本格式
- 从这一阶段开始，外层逻辑不再依赖 `"error:"` 前缀判断

#### `registry.py`

需要做的改动：

- `run()` 内部统一产出 `ToolResult`
- 所有异常都转换为统一结果对象
- 最终返回给模型前，只在一个出口调用 `to_model_text()`
- 不再把结构化错误和普通字符串返回混在一起

执行要求：

- `tool_not_found`
- `hook_denied`
- `retry_exhausted`
- `tool_error`

这些错误类型都走统一协议。

#### `planning.py`

需要做的改动：

- 改造 `tool_result_failed()`，不要继续通过字符串前缀和 JSON 猜测错误
- 如果这里仍然接收到字符串，应只做兼容兜底，不应再是主路径
- `after_tool_nudge()` 应依赖统一失败语义

执行要求：

- 所有工具失败都能稳定触发 failure nudge
- 成功路径不受影响

#### `hooks.py`

需要做的改动：

- `after_tool()` 不再用 `result.startswith("error:")` 判断失败
- 改成基于统一结果协议来决定是否触发 `post_tool_use_failure`
- 如果暂时仍传字符串，至少要先通过统一解析函数转换

执行要求：

- JSON 错误和 builtin 错误都能触发失败 hook

#### `tools_builtin.py`

需要做的改动：

- 所有直接返回 `"error: ..."` 的 handler 改成统一错误结果
- 重点处理：
  - `_edit_handler()`
  - `_diff_handler()`
  - `_undo_handler()`

执行要求：

- 业务含义不变
- 结果协议统一

### 配套测试

#### `tests/test_core.py`

建议新增或调整：

- `tool_result_failed()` 对统一协议的判断测试
- registry 统一错误出口测试

#### `tests/test_tool_batch.py`

建议新增或调整：

- 失败工具结果进入 batch 后，planner/hook 侧是否仍保持一致行为

#### 建议新增测试用例

- `test_registry_returns_structured_tool_not_found`
- `test_hook_after_tool_detects_json_failure`
- `test_edit_handler_missing_old_returns_tool_result_failure`
- `test_diff_handler_missing_baseline_returns_tool_result_failure`

### 完成标准

- 主流程中不再依赖 `"error:"` 作为主失败协议
- hooks / planning / registry 对失败语义保持一致
- 原有模型交互格式可继续工作

## Phase 2：注入 `SnapshotStore`

### 目标

移除主流程和工具 handler 对 `get_store()` 全局单例的硬依赖。

### 涉及文件和改动清单

#### `snapshots.py`

需要做的改动：

- 保留 `SnapshotStore` 作为具体实现
- 定义更抽象的协议或最小接口，例如 `SnapshotRecorder`
- `get_store()`、`set_store()` 暂时保留为兼容层，但标记为过渡方案

建议新增：

```python
class SnapshotRecorder(Protocol):
    def begin_batch(self) -> None: ...
    def commit_batch(self) -> None: ...
    def discard_batch(self) -> None: ...
    def record_file(self, path: str) -> None: ...
    def record_bash(self, cmd: str) -> None: ...
    def undo(self) -> ToolResult: ...
    def baseline(self, path: str): ...
    def clear(self) -> None: ...
```

执行要求：

- 线程安全语义保持不变
- 不在这一阶段重写 `SnapshotStore` 内部实现

#### `tools_builtin.py`

需要做的改动：

- 把当前模块级 handler 改造成接收 store 的闭包，或改成类封装
- 新增工厂函数，例如 `make_builtin_tools(store)`
- 工具定义不再直接调用 `get_store()`

建议改法：

```python
def make_builtin_tools(store: SnapshotRecorder) -> list[Tool]:
    def _write_handler(args: dict) -> ToolResult:
        store.record_file(args["path"])
        ...
    return [...]
```

执行要求：

- `write` / `edit` / `bash` / `undo` / `diff` / `patch` 全部改成依赖注入
- `read` / `glob` / `grep` 可保持纯函数

#### `registry.py`

需要做的改动：

- `register_builtins()` 改成接收 store
- `make_registry()` 改成 `make_registry(mcp=None, skills=None, store=None)`
- registry 组装时使用 `make_builtin_tools(store)`

执行要求：

- registry 不再隐式依赖全局快照状态

#### `nanocode.py`

需要做的改动：

- 启动阶段显式创建 store
- `run_tool_batch()` 不再调用 `get_store()`
- `/c` 命令改为使用上下文中的 `ctx.store.clear()`
- `CommandContext` 需要持有 `store`

执行要求：

- 主流程中不再出现 `get_store()` 调用

### 配套测试

#### `tests/test_core.py`

建议新增或调整：

- 工具通过 fake store 工作的测试
- `/c` 清理对话时同步清空 store 的测试

#### `tests/test_tool_batch.py`

建议新增或调整：

- batch 中使用 injected store 时的 begin/commit/discard 行为测试

#### 建议新增测试用例

- `test_run_tool_batch_uses_injected_store`
- `test_clear_command_clears_injected_store`
- `test_undo_handler_uses_injected_store`

### 完成标准

- 主流程和 builtin tool 不再直接依赖全局 store
- 测试可通过 fake store 驱动，不需要 `set_store()`

## Phase 3：提取可插拔 `ToolBackend`

### 目标

让 `ToolRegistry` 只负责“注册 + 查询 + 委派”，不再知道 builtin / skill / MCP 的具体执行细节。

### 涉及文件和改动清单

#### `tool_types.py`

需要做的改动：

- 将当前 `Tool` 拆为更偏描述性的结构，例如 `ToolSpec`
- 减弱 `handler` 直接挂在 `Tool` 上的设计
- 如果暂时不想彻底拆分，也至少为 `Tool` 增加 `backend_key` 或 `source`

建议方向：

```python
@dataclass
class ToolSpec:
    name: str
    description: str
    params: list[Param]
    category: str = ""
    backend_key: str = ""
```

执行要求：

- schema 生成仍由 `ToolSpec` 负责
- 执行职责从 spec 中分离出去

#### 新增 `tool_backends.py`

需要做的改动：

- 新增 `ToolBackend` 协议
- 实现三个后端：
  - `BuiltinToolBackend`
  - `SkillToolBackend`
  - `MCPToolBackend`

建议接口：

```python
class ToolBackend(Protocol):
    def supports(self, tool: ToolSpec) -> bool: ...
    def execute(self, tool: ToolSpec, args: dict) -> ToolResult: ...
```

执行要求：

- skill 查询、多匹配、未匹配逻辑移到 `SkillToolBackend`
- MCP 可用性检查和 `mcp.call()` 委派移到 `MCPToolBackend`
- builtin handler 委派移到 `BuiltinToolBackend`

#### `registry.py`

需要做的改动：

- 删除或瘦身 `_dispatch()`
- 增加 backend 列表和委派流程
- `run()` 中先查 tool，再遍历 backend 选择执行者
- registry 不再写死 `if tool.name == "list_skills"` 这类逻辑

建议流程：

1. 查找 `ToolSpec`
2. 运行 `before_tool`
3. 找到支持该 tool 的 backend
4. backend.execute()
5. 运行 `after_tool`
6. 返回统一 `ToolResult`

执行要求：

- 新增 backend 不需要修改 `ToolRegistry.run()`

#### `tools_builtin.py`

需要做的改动：

- 如果 Phase 2 已改成 `make_builtin_tools(store)`，这里进一步与 backend 对齐
- builtin tools 负责产出 `ToolSpec`
- builtin backend 持有 handler map 或 callable map

#### `skills.py`

需要做的改动：

- 保留 skill 发现和内容加载能力
- 不再让 registry 直接承载 skill 匹配逻辑
- skill 执行细节移交给 `SkillToolBackend`

#### `mcp_manager.py`

需要做的改动：

- 维持 tool schema 导出能力
- registry 不再直接知道 `mcp.call()` 的具体细节，改由 backend 包装

### 配套测试

#### `tests/test_core.py`

建议新增或调整：

- registry 能正确路由 builtin / skill / MCP 的测试
- tool not found / backend not found 的异常路径测试

#### 建议新增测试用例

- `test_registry_routes_builtin_tool_to_builtin_backend`
- `test_registry_routes_skill_tool_to_skill_backend`
- `test_registry_routes_mcp_tool_to_mcp_backend`
- `test_registry_returns_failure_when_no_backend_supports_tool`

### 完成标准

- registry 不再硬编码 skill 和 MCP 的执行分支
- 增加新 backend 时无需修改 registry 主逻辑

## Phase 4：让 hook 路由声明化

### 目标

把“某个工具应该触发哪些 hook”从 `HookRunner` 分支中移出去。

### 涉及文件和改动清单

#### `tool_types.py`

需要做的改动：

- 为 `ToolSpec` 新增 hook 元数据
- 明确 before/after 事件与 payload builder 的绑定关系

建议新增：

```python
@dataclass
class HookBinding:
    event: str
    match_value_key: str = ""

@dataclass
class ToolSpec:
    ...
    before_hooks: list[HookBinding] = field(default_factory=list)
    after_hooks: list[HookBinding] = field(default_factory=list)
```

如果不想让 `ToolSpec` 承担太多责任，也可以新建 `hook_policy.py` 承载这部分配置。

#### `hooks.py`

需要做的改动：

- `before_tool()` 和 `after_tool()` 改成读取声明式配置
- 删除按 `tool.category` 的大段条件分支
- 保留通用事件：
  - `pre_tool_use`
  - `post_tool_use`
  - `post_tool_use_failure`

执行要求：

- `HookRunner` 只负责“执行和合并 hook”
- 不再负责“推断工具应该触发哪些事件”

#### `tools_builtin.py`

需要做的改动：

- 为 `bash`、`write`、`edit`、`read` 等工具声明 hook 绑定
- 明确哪些工具应触发：
  - `before_shell`
  - `after_shell`
  - `before_read`
  - `after_edit`

执行要求：

- 不再通过 `"file"`、`"read"` 这类模糊 category 组合做隐式推断

#### `registry.py`

需要做的改动：

- 如果 hooks 仍在 registry 中触发，则 registry 需要把 `ToolSpec` 原样传给 `HookRunner`
- registry 不再关心具体 hook 事件名

### 配套测试

#### `tests/test_core.py`

建议新增或调整：

- bash 工具的 before/after shell hook 测试
- edit 工具的 after_edit hook 测试
- failure result 的 `post_tool_use_failure` 测试

#### 建议新增测试用例

- `test_bash_tool_declares_shell_hooks`
- `test_edit_tool_declares_after_edit_hook`
- `test_failure_result_triggers_post_tool_use_failure`

### 完成标准

- 新增一个工具的 hook 行为，不需要改 `HookRunner` 主体
- hook 路由逻辑从条件分支转为声明式配置

## Phase 5：拆分 `nanocode.py`

### 目标

把 `nanocode.py` 从“大总管”拆成薄入口。

### 涉及文件和改动清单

#### 新增 `api_client.py`

需要迁移的内容：

- `_call_api_once()`
- `call_api()`

执行要求：

- 将重试逻辑与 HTTP 请求封装在 API client 中
- 为后续 mock API 调用提供边界

#### 新增 `cli_ui.py`

需要迁移的内容：

- `separator()`
- `render_markdown()`
- `_print_tool_result()`
- `print_status()`

执行要求：

- 纯显示逻辑不应再留在主循环文件

#### 新增 `commands.py`

需要迁移的内容：

- `CommandContext`
- `COMMANDS`
- `command()`
- `handle_command()`
- `_quit_cmd()`
- `_clear_cmd()`
- `_skills_cmd()`
- `_hooks_cmd()`
- `_skill_cmd()`

执行要求：

- 命令系统可以单独测试
- `CommandContext` 需要显式持有：
  - `messages`
  - `cfg`
  - `hook_runner`
  - `mcp`
  - `registry`
  - `store`
  - `should_exit`

#### 新增 `agent_loop.py`

需要迁移的内容：

- `run_tool_batch()`
- 主对话内层循环
- 可选再抽出 `run_session(ctx, api_client, ui, ...)`

执行要求：

- 批量工具执行、消息追加、planner nudge 都在这里收口
- 这个模块要成为 agent orchestration 的主要归属地

#### `nanocode.py`

需要做的改动：

- 只保留 `main()`
- `main()` 只负责：
  - 读取 cwd
  - 加载 config
  - 创建 store / hook_runner / mcp / registry
  - 构建 system prompt
  - 初始化命令上下文
  - 调用 session runner

执行要求：

- 主入口不再直接承担 API、UI、命令和 batch 执行细节

### 配套测试

#### `tests/test_core.py`

建议新增或调整：

- `handle_command()` 的命令分发测试
- clear/quit/skill 等命令的上下文变更测试

#### `tests/test_tool_batch.py`

建议新增或调整：

- `run_tool_batch()` 顺序保持测试
- batch 失败时 discard 行为测试

#### 建议新增测试用例

- `test_handle_command_dispatches_registered_command`
- `test_run_tool_batch_preserves_original_tool_order`
- `test_run_tool_batch_discards_batch_on_exception`

### 完成标准

- `nanocode.py` 成为薄入口文件
- API、UI、命令、agent loop 各自有明确归属

## Phase 6：清理类型与文件职责边界

### 目标

在前面几个阶段稳定后，继续把混杂在一起的定义拆干净。

### 涉及文件和改动清单

#### `tool_types.py`

需要做的改动：

- 把结果类型迁到 `result_types.py`
- 把 `ToolSpec` / `Param` 迁到 `tool_spec.py`
- 不再保留文件 I/O 相关帮助函数

#### 新增 `fs_utils.py`

需要迁移的内容：

- `safe_read()`
- `safe_readlines()`
- `safe_write()`

执行要求：

- 文件系统帮助函数与 tool type 定义分离

#### `tools_builtin.py`

需要做的改动：

- 只保留内置工具定义与 handler 工厂
- 不再混入类型系统和公共 I/O 工具定义

### 配套测试

- 文件 I/O 相关测试移动到更明确的测试文件
- 类型与结果协议测试分离

### 完成标准

- 类型定义、结果协议、文件系统帮助函数职责清晰
- `tool_types.py` 不再同时承担“类型 + 结果 + I/O”三种职责

## 建议 PR 划分

### PR 1：统一工具结果协议

涉及文件：

- `tool_types.py`
- `registry.py`
- `planning.py`
- `hooks.py`
- `tools_builtin.py`
- `tests/test_core.py`
- `tests/test_tool_batch.py`

目标：

- 修复失败语义不一致
- 不做大规模目录重组

### PR 2：注入 `SnapshotStore` + backend 抽象

涉及文件：

- `snapshots.py`
- `tools_builtin.py`
- `registry.py`
- `tool_backends.py`
- `skills.py`
- `mcp_manager.py`
- `tests/test_core.py`
- `tests/test_tool_batch.py`

目标：

- 去掉主流程对全局 store 的依赖
- 删除 registry 中的中心化分发

### PR 3：hook 路由声明化 + 拆分主入口

涉及文件：

- `hooks.py`
- `tool_types.py` 或 `tool_spec.py`
- `tools_builtin.py`
- `commands.py`
- `api_client.py`
- `cli_ui.py`
- `agent_loop.py`
- `nanocode.py`
- `tests/test_core.py`
- `tests/test_tool_batch.py`

目标：

- 让 hook 路由可声明
- 把 `nanocode.py` 收敛为薄入口

## 风险与注意事项

### 风险 1：模型协议兼容性

虽然内部可以引入 `ToolResult`，但输出给模型的文本格式必须保持稳定，不能让模型突然读不懂。

### 风险 2：并发 batch 与快照一致性

`run_tool_batch()` 当前有并发执行逻辑，重构 store 注入时要确保：

- `begin_batch()`
- `commit_batch()`
- `discard_batch()`

的语义不变。

### 风险 3：hooks 配置兼容

即便内部改成声明式路由，也应尽量保留现有 hook 事件名，避免用户已有配置失效。

### 风险 4：skills 是“虚拟工具”

skills 工具虽然看起来像普通工具，但执行方式并不相同。迁到 backend 层时，要保留模型可见 schema，同时避免重新把 skill 特判塞回 registry。

## 推荐落地顺序

建议按下面顺序推进：

1. 先做 Phase 1，统一 `ToolResult`
2. 再做 Phase 2，注入 `SnapshotStore`
3. 接着做 Phase 3，拆 registry backend
4. 然后做 Phase 4，声明化 hook 路由
5. 最后做 Phase 5 和 Phase 6，拆 `nanocode.py` 和清理边界

这样每一步都能单独验证，不需要一次性重写整个项目。

## 验收清单

重构完成后，应满足以下条件：

- 工具失败协议统一，hooks / planning / registry 语义一致
- 主流程和 builtin tool 不再依赖全局 `get_store()`
- registry 不再持有 builtin / skill / MCP 的具体执行分支
- hook 路由由工具声明或策略对象定义，而不是硬编码在 runner 中
- `nanocode.py` 成为薄入口文件
- 新增测试覆盖关键边界：失败路径、batch 语义、hook 路由、命令上下文、backend 委派

## 备注

这份方案偏向“最小风险重构”，不是彻底重写。原则是：

- 先统一协议，再拆依赖
- 先修主路径，再优化结构
- 尽量通过小步 PR 落地，而不是单次大改
