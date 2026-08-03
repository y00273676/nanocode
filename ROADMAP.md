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
- [x] CI 覆盖支持的 Python 版本
- [x] 增加 `pyproject.toml`、版本号和可安装 CLI
- [x] 日志支持 JSONL trace，并默认隐藏密钥和敏感环境变量

在 Phase 1–2 完成前，暂缓子 agent、向量数据库、GUI 和更多内置工具。
