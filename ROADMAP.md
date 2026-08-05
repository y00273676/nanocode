# Roadmap 2.0

nanocode 已完成 MVP 阶段的记忆压缩、错误重试、规划提示、工具并行和文件快照。
下一阶段的目标不是扩大功能面，而是让这个极简 agent 的执行内核可信、可恢复、可验证。

---

## Phase 0：安全与正确性补洞（已完成）

- [x] 未设置 `NANOCODE_TRUST_HOOKS=1` 时完全禁止 hook 执行
- [x] MCP 工具注册时保留服务端原始 `inputSchema`
- [x] MCP `isError` 转换为结构化失败
- [x] bash 使用真实墙钟超时并终止整个进程组
- [x] bash 输出限制为 100k 字符
- [x] 只有显式标记为 `parallel_safe` 的连续工具批次可以并行
- [x] write/edit/patch/bash/undo/MCP 按模型给出的顺序串行执行
- [x] bash 不再通过 `git stash` 制造不可控的 undo
- [x] 增加上述行为的回归测试

### 行为边界

`undo` 只保证回退 nanocode 通过 write/edit/patch 记录的文件修改。shell 命令可能产生任意副作用，
系统不会再用隐藏用户工作区改动的方式假装这些副作用可以安全撤销。

### 附加能力：可选沙箱

- [x] 工作区路径限制和符号链接越界防护
- [x] Shell 风险策略、超时、输出和 POSIX 资源限制
- [x] hooks/MCP stdio 子进程复用沙箱策略
- [x] strict 模式下拒绝远程 HTTP MCP 和明显网络命令

沙箱目前是标准库级策略控制，不替代操作系统级隔离。

---

## Phase 1：稳定的执行内核

- [x] `ToolResult` 在 backend 到 agent loop 之间保持结构化，最后一步才序列化
- [x] tool result 使用 Messages API 的失败标记
- [x] 执行前统一校验 required、类型和默认参数
- [x] 扩展工具副作用元数据，描述读写路径和外部影响
- [x] 文件 batch 执行失败时自动恢复，而不只丢弃快照
- [x] bash 返回明确的退出码、超时和截断状态
- [x] 提供正式的 `/undo`、`/diff`、`/status` 命令

### 验收标准

- 所有失败可以区分参数、权限、执行、超时和外部服务错误
- 失败的文件修改 batch 不留下半成品
- 工具调度测试覆盖并行读、串行写和读写混合顺序

---

## Phase 2：MCP 与模型接口可靠化

- [x] MCP stdio 请求超时、stderr drain 和异常启动清理
- [x] HTTP 请求超时、认证 header 和 session 生命周期
- [x] 支持 `tools/list` 分页及工具列表变化通知
- [x] 保留 MCP 富内容块，不只提取 text
- [x] 用本地 fixture server 覆盖 stdio/HTTP 集成测试
- [x] 抽出 `ModelProvider` 协议，移除 import-time 全局配置
- [x] 增加流式输出和 usage 统计

### 验收标准

- MCP server 崩溃不会卡死主进程
- provider 可以在测试中完整注入
- 模型文本可以流式显示

---

## Phase 3：任务状态与上下文管理

- [x] 用 dataclass 维护 active/completed/abandoned 计划状态
- [x] 上下文压缩依据完整 token 预算，而不是固定轮数
- [x] 摘要固定保留用户约束、修改文件、测试结果、关键决策和剩余步骤
- [x] 支持会话保存、恢复和崩溃恢复
- [x] 增加 `/plan` 和 `/compact`

### 验收标准

- 50+ 轮任务仍能准确说明当前计划、已修改文件和剩余工作

---

## Phase 4：评测与发布工程

- [x] 建立跨文件修改、测试修复、超时、MCP 断连、冲突写入和压缩场景
- [x] 记录完成率、工具轮数、失败恢复率和 token 使用
- [x] 历史 Python 实现的 CI 覆盖支持版本
- [x] 增加 `pyproject.toml`、版本号和可安装 CLI
- [x] 日志支持 JSONL trace，并默认隐藏密钥和敏感环境变量

Phase 1–2 完成后，子 agent 已以只读 MVP 形式落地；向量数据库、GUI 和更多内置工具仍暂缓。

## 已落地能力：第一版只读子 agent MVP

父 agent 可通过 `spawn_agent(prompt)` 把独立调查任务交给子 agent。

- [x] 每个子 agent 使用独立的 messages、provider、snapshot、runtime、cancellation 和 metrics。
- [x] 子 registry 只允许 `read`、`glob`、`grep`、`list_skills`、`load_skill`；不能写文件、使用 `bash` 或 MCP，也不能递归调用 `spawn_agent`。
- [x] 多个连续的 `spawn_agent` 复用现有最多 8 个 worker 的有界并行；启用 hooks 时按现有规则串行。
- [x] `spawn_agent` 的额外模型网络请求和费用按 `external/network` 影响走审批；非交互模式默认 fail-closed。
- [x] 子 agent 只返回最终文本和运行元数据；TUI 暂无子任务实时树。

这是只读调查 MVP，不包含共享写协作或文件冲突合并。

---

# Roadmap 3.0

Roadmap 2.0 已经把执行内核从 MVP 推进到可恢复、可观测、可测试的状态。
Roadmap 3.0 不继续横向增加工具数量，而是先把这些能力变成可发布、可重复评测的稳定基线，
再围绕“执行可信度”推进下一个版本。

## Milestone A：0.2 发布基线

- [x] 版本号只有一个权威来源，CLI、包元数据和 MCP client 信息保持一致
- [x] 补齐许可证、变更记录和 Python package 元数据
- [x] CI 构建 wheel 与 sdist，并在干净环境完成安装、导入和 CLI 冒烟测试
- [x] 发布前同时通过静态检查、完整测试和构建产物验证

### 发布门槛

- 从源码仓库之外安装 wheel 后可以正常导入并启动 CLI
- 支持的 Python 版本都运行完整测试，至少一个版本验证构建产物
- Git tag、包版本、CLI 版本和 MCP client 版本一致

## Milestone B：可重复 Agent 评测

- [x] 提供一条命令运行的确定性评测入口，不依赖真实 API key
- [x] 覆盖跨文件修改、失败后修复、工具恢复、会话恢复和上下文压缩场景
- [x] 输出机器可读报告和终端摘要
- [x] 记录完成率、工具轮数、失败恢复率、token 使用和人工介入情况
- [x] 用显式阈值阻止行为回退

### 评测门槛

- 同一提交重复运行得到一致的任务结果和指标口径
- 单个场景失败时保留场景名、失败阶段和可诊断原因
- 指标来自完整 agent turn，而不是直接调用被测 helper 冒充端到端结果

## Milestone C：风险驱动的健壮性

- [x] 为 provider 流中断和畸形事件增加故障注入测试
- [x] 为 MCP 畸形、过大响应和连接异常增加边界测试
- [x] 验证 checkpoint 写入失败不会破坏最后一次可恢复状态
- [x] 验证 rollback 失败仍保留可重试的恢复信息
- [x] 覆盖符号链接、并发文件变化以及压缩前后的任务状态一致性

### 健壮性门槛

- 错误必须保持结构化，并明确区分可重试与致命失败
- 恢复动作失败时不得丢失原始失败和后续重试所需状态
- 安全边界不能只依赖路径字符串检查

## Milestone D：0.3 执行可信度

完成 A–C 后，0.3 只聚焦一个主题：让用户在执行前理解副作用、在执行后复盘决策。

- [x] 引入独立于 UI 的审批策略接口，按文件写入、shell、MCP 外部影响表达决策
- [x] 让工具副作用元数据参与调度、审批和 trace，而不只是静态描述
- [x] 提供脱敏 trace 回放和失败时间线，能够还原模型、工具、恢复动作之间的因果关系
- [x] 明确 trusted hooks、远程 MCP、shell 和标准库沙箱各自的信任边界
- [x] 用评测任务验证审批不会破坏批处理顺序、恢复能力和非交互使用

## Milestone E：生产运行基线

- [x] 默认启用工作区策略，子进程只继承环境白名单
- [x] 提供 sandbox-exec、bubblewrap 和 Docker OS 隔离 backend
- [x] 增加工具轮次、token、费用、时长、重复调用和无进展预算
- [x] Ctrl-C 和取消信号传播到 agent loop 与子进程组，并在退出前 checkpoint
- [x] 会话使用私有权限、保留期限、可选认证加密和跨进程冲突保护
- [x] provider 支持 Retry-After、熔断和主备切换
- [x] 提供配置诊断、稳定退出码和非交互 JSON 单任务接口
- [x] 增加 prompt injection、工作区逃逸、未审批副作用和真实模型冒烟评测入口

### 生产门槛

- 任意副作用在执行前都必须被策略允许，MCP 进程和网络连接也不例外
- 所有 agent turn 默认有界，并能给出机器可读终止原因
- 审批、执行、重试、回滚和终止可通过同一组 correlation ID 复盘
- 非交互调用不得输出 ANSI 或混杂文本，并对不可审批副作用 fail-closed

暂不进入 0.3 范围：GUI、向量数据库、插件市场和更多内置工具。只读子 agent MVP 已单独落地，但不包含共享写协作。

---

# Roadmap 4.0：Go 迁移与可复现发布

- [x] Go 1.26 标准库实现覆盖完整运行时与 13 个离线评测。
- [x] 默认门切换为 gofmt、vet、test、race、eval 和四目标归档验证。
- [x] macOS/Linux 原生 CI 与 amd64/arm64 静态二进制发布流程。
- [x] 完成 J-API、J-TOOL、J-MCP、J-CONFIG、J-SESSION、J-TRACE、J-SANDBOX 等全部语言中立差分组。
- [x] 冻结 G6 零未解释差异报告，由独立清理批次移除 Python 基线和旧 PyPI 元数据。
- [x] 在 Go-only 工作树重跑发布门，进入 G7。

迁移证据保存在 `migration/`；Fernet、正则、资源限制和平台边界均由差分夹具、Go 回归或明确的 fail-closed 边界覆盖。
