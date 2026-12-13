# Golder Manager：workspace 级 Manager / Worker 设计

- Status: 本地 Manager v1，含 TUI 评审和桌面只读总览；实际行为与边界见 §19
- Date: 2026-12-07
- Scope: Manager + 现有 workspace worker + 评审/建议 + task 进度展示

> 范围说明：本文覆盖“一个 manager 管理 workspace 里其他 golder worker，评审/建议，
> 并显示 task 进度”。
> **worktree 隔离、手机端、CI/Lark、Kanban/办公流、自动 merge 都不在本文范围**；
> 它们是独立议题，不应混进第一版。

## 1. 背景

golder 已经有 `golder workspace`：命名会话、独立 daemon、owner 证明、pane、
持久化、`workspace list/status/stop`。但今天这些会话彼此独立：

- 人要和每个 golder 分别对话；
- 没有一个地方能看到“整个 workspace 里所有 golder 正在干什么”；
- 没有统一入口拆任务、派活、等待、汇总。

本设计增加一个 **Manager**：它本身是一个 golder 会话，不是新 App；
它管理现有的 golder workspace 会话。Manager 的第一职责是**评审/建议**，
第二职责是**把所有 worker 的工作内容和进度合理展示给用户**；
“承上启下”贯穿两者。

## 2. 目标

1. 人只和 Manager 对话。
2. Manager 能发现同一 `GOLDER_HOME` 下的所有 golder worker。
3. **第一职责：评审/建议**——Manager 默认用比 worker 更强的模型，质疑 worker 的假设、
   结论和证据，给具体建议，要求补证据或重做。
4. **第二职责：展示**——Manager 把所有 worker 的 task、工作内容、进度、证据、阻塞
   整理成用户能一眼看懂的总览，并支持下钻。
5. Manager 能列出/查看/启动/发送/停止 worker，创建/指派 task，等待结果。
6. 第一版先做只读 registry + dashboard 作为工程起点；产品优先级是
   **评审/建议 > 展示 > 控制**。

## 3. 非目标（明确）

- **不做 worktree/branch 隔离**：worker 继续使用现有 workspace 语义；
  但必须实现 repository write lease，同一仓库默认只允许一个 writer，
  其他 worker 只能 read/review/test。详见 4.3。
- **不做手机端**：第一版只做 TUI；GUI 作为第二阶段，手机端不排期。
- **不做 CI/Lark/办公集成**：不接 GitHub Actions、飞书、Slack、Jira/Linear。
- **不做 Kanban/工单系统**：task 是代码任务摘要，不是项目管理工作流。
- **不做自动 merge**：manager 汇总结果，不替人做最终合并决定。
- **不做通用任务依赖编排**：第一版只有
  queued/running/blocked/review/changes_requested/done/failed；
  但 review 轮次、manager token 和单次等待必须有上限。
- **不引入新 App / 新常驻 Hub daemon**：Manager 是 golder 会话；
  registry/task store 由 Manager 进程持有并落盘，不另起服务。

## 4. 术语

| 术语 | 定义 |
| --- | --- |
| Manager | 一个特殊 golder 会话，默认使用比 worker 更强的模型。承上启下：第一职责是评审/建议，第二职责是把 worker 的工作内容和进度合理展示给用户 |
| Worker | 一个现有 `golder workspace` 里的 agent pane，身份为 workspace + pane + conversation；不是 in-process subagent |
| Task | 一个代码任务摘要：goal + assignee + status + progress；不是工单 |
| TaskEvent | worker 发出的结构化进度事件；不含完整 transcript |
| Registry | Manager 维护的 worker 清单，来源于 `workspace list/status` + worker 自报 |
| Review | Manager 对 worker 的结论/证据做评审：approve / needs_changes / reject |
| Advice | Manager 给 worker 的具体建议，作为一条可追踪的 worker 消息 |

### 4.1 Worker 的身份

一个 worker 是 **agent pane**，不是整个 workspace：

```text
worker_id = <workspace>/<pane_id>/<conversation_id>
```

- 同一 daemon 可以有多个 agent pane，每个 pane 是独立 worker；
- shell/browser pane 不是 worker；
- 复用现有 `tuiosctl.Window` / `PaneControlAgent` 的
  `WindowID`、`PaneID`、`Conversation`、`Project`、`Role` 元数据；
- 旧 workspace 缺少元数据时，降级为 workspace 级 read-only worker；
- worker 重启后 `workerInstance` 变化，但 `worker_id` 可保持稳定。

这样可以复用现有 workspace 的 owner 证明、pane metadata 和状态，
不需要新造一套生命周期。

### 4.2 Manager 的核心职责与模型

Manager 的职责排序：

1. **评审/建议（第一）**：检查 worker 的结论、假设、证据；质疑不充分的地方；
   给具体建议；判 `needs_changes` / `reject`。
2. **展示（第二）**：把所有 worker 的 task、工作内容、进度、证据、阻塞整理成总览；
   摘要优先，支持下钻。展示原则见第 9 节。
3. **承上启下**：把用户意图拆成 task 派给 worker；把 worker 的结果/风险/需要决策的点
   带回给用户。

- **Manager 默认用比 worker 更强的模型**：worker 可以便宜/快，manager 负责判断、评审。
  配置在 `$GOLDER_HOME/manager/config.toml`，或 `golder manager --model/--provider` 覆盖。
- **Manager 是 tech lead，不是橡皮图章**：它要质疑假设、检查证据、指出风险，
  而不是 worker 说“done”就转发给人。
- **Manager 可以给 worker 建议**：具体到“补一个失败用例”“解释这个 diff 为什么安全”
  “先复现再改”，不是泛泛地说“再检查一下”。
- **Manager 可以拒绝/要求重做**：review verdict 为 `needs_changes` 或 `reject`；
  worker 修订后重新提交。
- **权限边界**：manager 可以评审、拒绝、建议，但不能绕过 worker 的 sandbox/permissions；
  merge、高危操作仍由人确认。

### 4.3 评审结论与强制设计决策

本节是方案 review 后的结论；与上文冲突时，以本节为准。

#### P0-1：Manager 空闲时必须能被 worker 事件唤醒

Manager 不是 daemon，普通 agent run 结束后会空闲。不能假设 worker 的
`task.review` 会自动触发模型调用。Manager 前端进程维护一个有界 wake queue：

- `task.review` / `task.blocked` 可以唤醒 manager，触发一次短 run；
- `task.progress` 只更新 dashboard，不唤醒模型；
- 同一 task 的 review 事件合并，避免重复调用；
- 用户可关闭 auto-review；
- Manager TUI 关闭时停止 auto-review，task 保持 `review`，下次打开再处理；
- 如果要求“永远在线评审”，必须另立常驻服务议题，不在本方案里偷偷引入。

#### P0-2：Worker 身份精确到 agent pane

采用 4.1 的 `workspace/pane/conversation` 身份。registry 必须能区分同一
workspace 里的多个 agent，不能把整个 workspace 当成一个 worker。

#### P0-3：不做 worktree，也必须做 repository write lease

- task 声明 `writeScope`（repo root / read-only）；
- manager 派发写任务前获取 repo write lease；
- 同一仓库默认只有一个 writer；其他 worker 只能 read/review/test；
- 用户明确允许时才并发写；
- lease 记录 owner task、workerInstance、到期时间；
- worker 崩溃后 lease 过期，task 进入 `blocked/unknown`，不能自动标 done。

#### P0-4：Manager 不得自动批准 runtime approval

- review approve 和 runtime approval 是两种不同的权限；
- manager 只能发现、展示、转交 approval；
- `tasks_approve` 从 manager 工具列表移除；
- 高危操作必须由人在 worker UI 或明确的人工确认入口批准；
- manager 的 review approve 不能自动放行工具调用。

#### P1-1：专有高速全双工通道，不经 tuios 传消息

- manager ↔ worker 使用持久、双向、多路复用的专有协议 GWP（Golder Wire Protocol）；
- transport 为本地 Unix domain socket（Windows 为 named pipe），不暴露 TCP；
- 不使用 paste/send-keys，不经过终端模拟器，不解析 ANSI/TTY；
- manager→worker：task、advise、evidence request、review、question；
- worker→manager：progress、evidence、review、question、explanation、answer；
- `tuiosctl` 只用于发现 pane 元数据和人手动终端操作，不承担 agent 通信；
- 每条连接独立 reader/writer，支持请求关联、优先级、背压、心跳、重连和断点续传。

#### P1-2：Task attempt 与事件 fencing

Task 和 TaskEvent 必须带 `attempt`、`workerInstance`、`sessionId`、`runId`。
manager 丢弃旧 attempt/旧 instance 的事件，防止 worker 重启或任务改派后
旧事件污染新任务。

#### P1-3：事件以快照为主，证据显式结构化

- 每个 worker 维护有界 ring buffer；`fromSeq` 断档时全量 resync；
- dedupe key 为 `(workerId, workerInstance, seq)`；
- `filesChanged` 标来源和置信度，bash 改文件不能假装来自文件快照；
- `tests` 只接受显式 evidence，不能从 shell 文本猜测；
- evidence 必须有长度上限、来源和脱敏标记。

#### P1-4：Manager 上下文脱敏与 review 预算

- evidence/diff/log 默认脱敏，接入现有 `redact` seam；
- 不默认发送完整 transcript；
- manager token 单独计量；
- 同一 task 最多 3 轮 review/needs_changes，超过后升级给人；
- provider 数据策略不允许时，manager 只能看元数据，不能看 diff。

#### P1-5：事实展示由代码生成，LLM 只写叙事

- `WorkspaceView` / `WorkerView` 由 registry + event projection 确定性生成；
- LLM 只生成一句 narrative；
- 状态、attention queue、时间戳不接受模型幻觉；
- 摘要长度有界，支持下钻。

#### P0-5：Manager 必须能创建和销毁 worker

- `workers_create` 按 template 创建 agent pane，并完成 GWP hello/注册；
- `workers_destroy` 清理 worker runtime、GWP、registry 和 lease；
- stop 保留 worker 身份，destroy 删除 worker 身份；两者语义不混；
- 有活跃 task 时默认拒绝 destroy，除非显式 force 且先取消/标记 task；
- 不删除项目仓库和会话历史；workspace 仅在显式允许且已为空时删除。

## 5. 架构

```text
Human
  ↕
Manager (golder session)
  ├─ Worker registry        # 从 workspace catalog + worker 自报
  ├─ Task store             # task + progress，落盘 $GOLDER_HOME/manager/
  ├─ Wake queue             # review/blocked/question 唤醒；progress 只更新 UI
  ├─ Repo write leases      # 同一仓库默认单 writer
  ├─ GWP duplex channels    # 专有高速全双工；manager/worker 都可主动发消息
  │    ├─ task/control      # assign/advise/review/question
  │    ├─ events/progress   # progress/evidence/review/blocked
  │    └─ Q&A/explanation   # worker question/explanation + manager answer
        ├─ auth/pane-1/conversation-a
        ├─ ui/pane-2/conversation-b
        └─ tests/pane-1/conversation-c
```

关键点：

- Manager 是 **control plane**；worker 是 **execution plane**。
- Manager 不共享 worker 的上下文，只读取结构化摘要；
  worker 自己拥有完整上下文、模型、sandbox、browser、terminal。
- Manager 不替代 `golder workspace` 的生命周期管理；
  它复用 `workspace list/status/start/stop`，再加上 task/进度层。
- Manager TUI 打开时，前端进程负责 wake queue 和事件订阅；
  TUI 关闭后 Manager 不再自动评审，但 worker 和 task 状态保留。
- manager/worker 通信走 GWP 专有双工通道；tuios 只用于发现和人工终端操作。

## 6. 组件

### 6.1 Manager session

`golder manager` 启动一个普通 golder 会话，但：

- 注入 manager system prompt；
- 注册 manager 工具（`workers_*`、`tasks_*`）；
- 启动时加载 registry/task store，并订阅 worker 事件；
- 退出时落盘；worker 继续运行；下次启动恢复。

Manager 前端进程维护：

- `WakeQueue`：有界、按 task 合并；处理 review/blocked/question；
- `GWPClient`：维护每个 worker 的持久双工通道，处理 events 和 Q&A；
- `AutoReview` 开关：默认开启，可关闭；
- 唤醒时启动一个短 manager run；run 结束回到 idle；
- `task.progress` / `worker.explanation` 默认不触发模型调用；
  `worker.question` 触发唤醒，避免 token 爆炸。

Manager 的模型独立于 worker：

- 默认选比 worker 更强的模型/provider；
- `$GOLDER_HOME/manager/config.toml` 保存 manager 的 model/provider/thinking；
- `golder manager --model ...` 可临时覆盖；
- manager 的预算单独计算，不与 worker 的 token 混在一起。

Manager 的评审循环：

1. worker 提交 `task.review` + evidence（diff、tests、日志摘要）；
2. manager 质疑假设/结论/证据，必要时 `tasks_request_evidence`；
3. manager 用 `workers_advise` 给具体建议，或用 `tasks_review` 判 `needs_changes`；
4. worker 修订后重新提交；manager 最终 `approve` 或 `reject`；
5. merge/高危操作仍由人确认。

Manager 的展示职责：

- 从 registry + TaskEvent 生成 `WorkspaceView` / `WorkerView`；
- 按 attention queue 排序（blocked / needs_changes / failed 优先）；
- 摘要优先，详情下钻；不把完整 transcript 放进 manager 上下文。

Manager 不是 daemon；它随 TUI 会话存在。为了防两个 manager 同时写 registry：

- 使用 `$GOLDER_HOME/manager/manager.lock`（`internal/filelock`）；
- 第二个 `golder manager` 默认只读 attach，或明确拒绝；
- 不静默让两个 manager 互相覆盖 task 状态。

### 6.2 Worker registry

数据来源：

1. `golder workspace list --json`：拿命名会话、状态、cwd、pane 数；
2. `golder workspace status <name>`：拿 running/stopped/unreachable、PID、endpoint；
3. `tuiosctl.ListWindows` / `PaneControlAgent`：拿 `pane_id`、`conversation_id`、
   `project`、`role`、`agent_id`；
4. worker 自报：启动后写 `$GOLDER_HOME/manager/workers/<worker_id>.json`，
   包含 `workspace`、`pane_id`、`conversation_id`、`worker_instance`、
   `session_id`、`model`、`role`、`started_at`、`capabilities`。

Registry 只保存**元数据**，不保存 worker transcript。旧 worker 缺少 pane/conversation
元数据时标记 `readOnly/unknown`，不阻止 dashboard 显示。

### 6.3 Task store

第一版用 JSONL 事件日志 + 原子快照，避免引入新的数据库迁移：

```text
$GOLDER_HOME/manager/
  manager.json          # 版本、manager session id、created_at
  config.toml           # manager 的 model/provider/thinking（不含 secret）
  templates/            # worker templates（provider/model/role/capabilities）
  workers.json          # registry 快照（原子替换）
  tasks.jsonl           # task 生命周期事件（append-only）
  tasks.snapshot.json   # 定期/退出时的投影快照
  audit.jsonl           # manager 对 worker 的控制审计
  leases.json           # repository write leases（原子替换）
```

task 状态由事件投影得到；崩溃后重放 `tasks.jsonl` 即可恢复。
如果未来 task 数量/并发查询明显增长，再评估 SQLite（`modernc.org/sqlite` 已在依赖里），
但 v1 不引入。

### 6.4 GWP：专有高速全双工通道

manager 与 worker 的通信不再经过 tuios、paste、send-keys 或终端模拟器，
而是使用持久、双向、多路复用的 **Golder Wire Protocol（GWP）**。

#### 6.4.1 Transport 与 endpoint

```text
$GOLDER_HOME/workspace/sessions/<name>/workers/<pane_id>-<conversation_id>.sock
```

- macOS/Linux：Unix domain socket；
- Windows：named pipe；
- 不监听 TCP，不暴露网络端口；
- 每个 worker 一条持久连接，独立 reader/writer；
- 只有 manager 启动或显式 opt-in 的 worker 启动 GWP server；
- 现有 standalone worker 不启动，manager 只读发现，行为不变。

#### 6.4.2 Framing 与多路复用

- length-prefixed binary frame，而非 NDJSON/SSE；
- header 至少包含：magic/version/type/flags/channel/requestId/seq/ack/payloadLen/checksum；
- v1 payload 使用 JSON，保持可调试；frame/codec 可独立升级；
- channel 分离：control、task、events、Q&A、evidence；
- 每条消息有 `requestId` 支持请求/响应关联、超时和取消；
- 双向独立写队列，单条慢消息不阻塞另一方向；
- 心跳与 idle timeout 分离；
- 重连使用 `workerInstance + lastSeq` 续传，断档时 snapshot resync。

#### 6.4.3 消息方向

manager → worker：

- `task.assign` / `task.advise` / `task.request_evidence`；
- `task.review` / `task.reopen`；
- `worker.question`（manager 向 worker 提问）；
- `worker.ping` / `worker.cancel_request`。

worker → manager：

- `worker.hello` / `task.progress` / `task.blocked`；
- `task.evidence` / `task.review`；
- `worker.question`（worker 向 manager 提问）；
- `worker.explanation`（解释判断、风险、 deviations，不改变任务状态）；
- `worker.answer`（回答 manager 的问题）；
- `approval.pending`（只读上报，manager 不能批准）。

#### 6.4.4 Worker 提问与解释

`worker.question` 必须包含：

```json
{
  "questionId": "q-17",
  "taskId": "task-42",
  "attempt": 2,
  "workerInstance": "instance-7",
  "body": "这里应该复用现有 middleware 还是新建 handler？",
  "options": ["复用 middleware", "新建 handler"],
  "blocking": true,
  "urgency": "normal",
  "contextSummary": "现有认证中间件不支持该 provider 的 401 格式",
  "expiresAt": "2026-12-07T22:10:00Z"
}
```

- `blocking=true`：task 进入 `blocked(reason=question)`，等待 answer；
- `blocking=false`：worker 继续其他工作，answer 稍后注入；
- question 高优先级，可唤醒 idle manager；
- manager 可回答、给建议、升级给人或明确拒绝；
- `worker.explanation` 默认只更新 dashboard，不唤醒模型；
- 所有 Q&A 写入 task 历史，支持去重、超时和审计。

#### 6.4.5 背压与可靠性

- 每 channel 有界队列；
- 优先级：control/question > review/evidence > progress/explanation；
- progress 可合并，overflow 时标记 degraded 并请求 snapshot；
- 不阻塞 agent runtime 的事件循环；
- 消息幂等，`requestId` + `seq` 去重；
- 旧 attempt/instance 消息拒绝；
- 认证使用每 worker 独立 token + 本地 peer 校验，0600 文件；
- GWP 不授予 shell/文件权限，也不绕过 worker 的 sandbox/approval。

#### 6.4.6 与 agent runtime 对接

- GWP server 跑在 worker 进程内，通过 transport 接口抽象 Unix socket / named pipe；
- manager→worker 的结构化消息转换成 agent 的 user/steering 输入，走与 TUI submit
  相同的队列和 redaction seam；
- worker→manager 的消息由 runtime 事件投影和 manager 工具产生；
- 不写 PTY，不生成键盘事件，不依赖焦点或输入法；
- blocking question 等待期间 worker 仍可处理非阻塞事件；answer 到达后注入为一条
  结构化 user message；
- GWP 断线不取消 worker run；重连后按 seq 补发，避免重复执行工具。

#### 6.4.7 性能原则

- 持久连接复用 buffer，避免每消息建进程/连接；
- 小控制消息走固定 header，evidence 分块传输；
- 不为 progress 做同步 fsync；task 状态异步批量落盘；
- 发布前用本地基准验证双向延迟和吞吐，目标明显低于模型/工具耗时；
- 性能退化时优先合并 progress，不阻塞 question/review/control。

#### 6.4.8 开源方案参考与选型

| 方案 | 适合借鉴的部分 | 不适合直接作为 GWP 的原因 |
| --- | --- | --- |
| [ACP（Agent Client Protocol）](https://agentclientprotocol.com/) | 双向 JSON-RPC、session/turn、capability 协商、permission callback、streaming updates | 标准 transport 是 stdio 换行 JSON；本地够用，但不是高速多路复用 |
| [A2A](https://a2a-protocol.org/) | task lifecycle、input-required、artifact、subscribe/resubscribe | 面向跨组织远程 agent，HTTP/SSE/gRPC 过重，不适合本地 worker |
| [MCP](https://modelcontextprotocol.io/) | JSON-RPC、tools/resources、能力声明 | 是 agent→tool，不是 manager↔worker |
| [smux](https://github.com/xtaci/smux) | 单连接多 stream、v2 per-stream flow control、fair queue、keepalive、MIT | 只解决 stream multiplexing；消息 framing/语义仍要自己做 |
| [yamux](https://github.com/hashicorp/yamux) | 成熟 stream mux、spec、flow control、keepalive、MPL-2.0 | 同样不定义 agent 消息；本地场景可作 smux 备选 |
| [gRPC](https://grpc.io/) | bidirectional streaming、protobuf、codegen、flow control | HTTP/2/TCP 栈较重；本地单二进制不需要这层复杂度 |
| [Cap'n Proto](https://capnproto.org/) | zero-copy、RPC、capability security、promise pipelining | 学习和 schema 成本高；Go RPC 生态不如核心序列化成熟 |
| [Length-prefixed framing](https://digitalgarden.bhekani.com/length-prefixed-framing) | 4-byte length + body、简单、快速、易实现 | 只解决消息边界，不解决多路复用/重连/语义 |

选型结论：

1. **语义借鉴 ACP**：双向请求/通知、session、capability、permission callback；
2. **task 语义借鉴 A2A/Hermes Kanban**：running/input-required/review/completed/cancelled；
3. **transport 采用 Unix socket / named pipe + smux v2（首选）或 yamux**；
4. **GWP 自己定义 agent message schema、length-prefixed message framing、
   requestId、seq、Q&A、review、resume**；stream multiplexing 不自己重写；
5. v1 payload 用 JSON；如果未来需要跨语言或零拷贝，再评估 protobuf/Cap'n Proto；
6. 不直接采用 A2A/MCP/ACP 作为 GWP，避免把远程办公协议塞进本地 worker 通道。

#### 6.4.9 Go 实现栈

Go 很适合实现这条通道：`net.Conn` 的 Read/Write 可以由不同 goroutine 并发调用，
netpoller 会处理 epoll/kqueue/IOCP，不需要自己写事件循环。

推荐实现：

- transport：`net.Listen("unix")` / `net.Dial("unix")`；Windows 用
  `github.com/Microsoft/go-winio`（仓库已有间接依赖）；
- mux：`github.com/xtaci/smux` v2，单连接多 stream、per-stream flow control、
  fair queue、keepalive；`yamux` 作为备选；
- framing：每个 stream 内使用 4-byte big-endian length + payload；
- reader：每连接/stream 一个 reader goroutine，`io.ReadFull` 读 header/body；
- writer：每连接一个有序 writer goroutine，或每 stream 独立 writer + mux 调度；
- 消息：JSON v1，`requestId` 关联，`context` 控制超时/取消；
- 背压：smux stream window + 有界 app queue；progress 可合并；
- 测试：`net.Pipe` + 内存 transport，覆盖部分读写、并发、取消、重连。

不要做：

- 不用 `io.ReadWriter` 假装可并发读写；使用 `net.Conn` 或明确锁；
- 不为每条消息创建 goroutine/进程；
- 不自己实现 epoll/kqueue/IOCP；
- 不在 v1 上 protobuf/Cap'n Proto；JSON 足够，模型耗时远大于序列化；
- 不把 smux/yamux 当 agent 协议；它们只提供 byte stream multiplexing。

`tuiosctl` 仍保留给 pane 元数据发现和人工终端操作，但不承担 manager/worker 通信。

### 6.5 Progress 事件

worker 的 runtime 已经有 `TurnStart`、`ToolExecutionStart/End`、`MessageEnd`、
approval、run end 等事件；新增一个**投影层**，输出 `TaskEvent`：

```json
{
  "seq": 42,
  "taskId": "task-42",
  "attempt": 2,
  "workerId": "auth",
  "workerInstance": "instance-7",
  "sessionId": "20261207-...",
  "runId": "run-9",
  "time": "2026-12-07T22:00:00Z",
  "kind": "progress",
  "step": "复现失败用例",
  "lastTool": "bash",
  "filesChanged": ["auth/handler.go"],
  "tests": "1 failed",
  "tokens": 18234,
  "blocked": null
}
```

事件类型：

- `task.started`
- `task.progress`
- `task.blocked`（approval / question / error / worker exited）
- `task.evidence`（worker 提交 diff/tests/日志摘要）
- `task.review`（worker 请求 manager 评审）
- `task.reviewed`（manager verdict：approve / needs_changes / reject）
- `task.advice`（manager 给 worker 的具体建议）
- `task.changes_requested`（manager 要求修订）
- `worker.question`（worker 向 manager 提问，可阻塞）
- `worker.explanation`（worker 解释判断/风险，不改状态）
- `worker.answer`（worker 回答 manager 的问题）
- `manager.answer`（manager 回答 worker 的问题）
- `task.done`
- `task.failed`

约束：

- `filesChanged` 优先来自文件快照/apply_patch 记录；
- `filesChanged` 必须带 `source` 和 `confidence`；bash 改文件只能标 `unknown/shell`；
- `tests` 来自显式的 test 命令结果，不做猜测；
- `tokens` 是 worker 自己的估算/usage，不要求精确；
- 事件流不包含完整 transcript；需要细节时 manager 调 `worker.status` 或打开 worker 会话。
- 每个 worker 保留有界 ring buffer；`fromSeq` 断档时发送全量 snapshot + 新 `lastSeq`；
- manager 以 `(workerId, workerInstance, seq)` dedupe；
- 旧 attempt / 旧 workerInstance 的事件必须丢弃。

### 6.6 Worker 生命周期：创建、停止、销毁

Worker 状态：

```text
absent → starting → ready ⇄ busy → idle → stopping → destroyed
                         ↘ failed / unknown
```

#### 6.6.1 `workers_create`

Manager 可按 template 动态创建 worker，不需要用户预先手工注册：

```json
{
  "name": "auth",
  "template": "backend",
  "workspace": "auth",
  "project": "/Users/me/code/app",
  "provider": "opencode-go",
  "model": "deepseek-v4.1-flash",
  "thinking": "high",
  "role": "backend",
  "capabilities": ["read", "write", "bash", "browser"],
  "gwp": true
}
```

创建步骤：

1. 校验 name、project、provider/model 和 template；
2. workspace 不存在则创建命名 workspace；存在则复用；
3. 在 workspace 内创建 agent pane（不是 shell/browser pane）；
4. 启动 GWP server，生成独立 token，写入 worker metadata；
5. 等待 `worker.hello`（含 paneId/conversationId/workerInstance）；
6. registry 标记 `ready`，返回 `workerId`；
7. 超时/失败则清理半成品 pane/socket/token，标记 `failed`。

Template 示例：

```json
{
  "name": "backend",
  "provider": "opencode-go",
  "model": "deepseek-v4.1-flash",
  "thinking": "high",
  "role": "backend",
  "capabilities": ["read", "write", "bash"]
}
```

#### 6.6.2 `workers_stop`

- 优雅停止当前 run；
- 保留 worker 身份、registry、session 历史和 workspace；
- GWP 关闭但可重连；
- task 进入 `blocked(worker_stopped)` 或保持可恢复状态；
- 后续 `workers_start` 可重新启动同一逻辑 worker。

#### 6.6.3 `workers_destroy`

Destroy 是**删除 worker runtime 和身份**，不是 stop：

1. 默认拒绝销毁有活跃 task 的 worker；
2. 显式 `force=true` 时先取消 run，把 task 标为 `blocked/failed(worker_destroyed)`；
3. 释放 repo write lease；
4. 关闭 GWP，删除 socket/token；
5. 停止并移除 agent pane；
6. 删除 registry/metadata；
7. 如果 workspace 已无 pane，且 `removeWorkspace=true`，才删除 workspace 记录；
8. **永不默认删除项目仓库、git 历史或会话日志**；
9. destroy 幂等，重复调用返回 already destroyed。

安全默认：

- manager 可以自动 create；
- destroy 默认需要人工确认，或由明确策略允许“自动销毁 manager 创建的 idle worker”；
- `workers_destroy` 的确认绑定 exact workerId + workerInstance，防止误杀重启后的新实例。

## 7. 数据模型

### 7.1 Worker

```json
{
  "id": "auth",
  "workspace": "auth",
  "paneId": "pane-1",
  "conversationId": "conversation-a",
  "workerInstance": "instance-7",
  "sessionId": "20261207-...",
  "project": "/Users/me/code/app",
  "model": "deepseek-v4.1-flash",
  "role": "backend",
  "status": "running",
  "pid": 12345,
  "startedAt": "2026-12-07T21:50:00Z",
  "lastSeenAt": "2026-12-07T22:00:00Z"
}
```

### 7.2 Task

```json
{
  "id": "task-42",
  "goal": "修复登录接口 401",
  "assignee": "auth",
  "attempt": 2,
  "workerInstance": "instance-7",
  "sessionId": "20261207-...",
  "runId": "run-9",
  "status": "running",
  "createdAt": "2026-12-07T21:55:00Z",
  "updatedAt": "2026-12-07T22:00:00Z",
  "writeScope": {
    "repo": "/Users/me/code/app",
    "mode": "write",
    "leaseId": "lease-3"
  },
  "progress": {
    "step": "复现失败用例",
    "lastTool": "bash",
    "filesChanged": ["auth/handler.go"],
    "tests": "1 failed",
    "tokens": 18234
  },
  "review": {
    "verdict": "needs_changes",
    "by": "manager",
    "round": 1,
    "maxRounds": 3,
    "comments": [
      "测试只覆盖 happy path；补一个 401 失败用例",
      "解释为什么改 handler 而不是 middleware"
    ],
    "requestedEvidence": ["negative test", "diff summary"],
    "updatedAt": "2026-12-07T22:05:00Z"
  },
  "questions": [
    {
      "id": "q-17",
      "body": "复用 middleware 还是新建 handler？",
      "blocking": true,
      "status": "answered",
      "askedBy": "worker",
      "answer": "复用 middleware；在现有 401 分支加 provider adapter。",
      "answeredBy": "manager",
      "updatedAt": "2026-12-07T22:07:00Z"
    }
  ]
}
```

状态机：

```text
queued → running → review → done
             ↘ blocked ↗
             ↘ changes_requested → running
             ↘ failed
```

- `blocked` 可由 approval/question/error/worker exited 进入；
- blocking question 由 `manager.answer` 或人工回答后解除；
- `review` 是 worker 声称完成、等待人/manager 检查；
- `changes_requested` 是 manager 的 `needs_changes` 判定；worker 修订后回到 `running`；
- `done` 需要 manager `approve`；merge 仍由人确认；
- `reject` 进入 `failed`，并记录原因；
- 同一 task 最多 3 轮 review/needs_changes；超过后进入 `blocked` 并升级给人；
- task 改派或 worker 重启时 `attempt` 递增，旧事件失效；
- 写任务必须持有 repo write lease；lease 过期后不能自动标 done；
- 不做自动 merge。

### 7.3 Worker 注册

worker 可在启动时写：

```text
$GOLDER_HOME/manager/workers/<workspace>/<pane_id>/<conversation_id>.json
```

Manager 启动时扫描这个目录 + `workspace list/status` + `tuiosctl.ListWindows`，
合并两边；以 live pane/workerInstance 为准，避免把 stale 文件当成 live worker。

## 8. 协议

### 8.1 Manager ↔ worker

- protocol：GWP v1（Golder Wire Protocol），专有 binary framing + JSON payload；
- transport：Unix domain socket；Windows named pipe；不暴露 TCP；
- 持久全双工：独立 reader/writer，多 channel 复用；
- 鉴权：每 worker 独立 token + 本地 peer 校验；不接受空 token；
- frame：magic/version/type/flags/channel/requestId/seq/ack/payloadLen/checksum；
- 请求/响应：`requestId` 关联，支持 timeout/cancel；
- 心跳：ping/pong；idle timeout 与请求 timeout 分离；
- 续传：`workerInstance + lastSeq`；ring buffer gap → snapshot resync；
- 事件必须带 `taskId/attempt/workerInstance/sessionId/runId/seq`；
- 旧 attempt/instance 消息拒绝并记录 audit；
- 背压：有界队列，control/question 优先，progress 可合并；
- 不经 tuios、TTY、ANSI、HTTP 或 SSE。

### 8.2 Manager 工具

| 工具 | 行为 |
| --- | --- |
| `workers_list` | 列出 registry 中的 worker + status |
| `workers_status` | 单个 worker 的 task/progress/last activity |
| `workers_create` | 按 template 创建 agent pane，完成 GWP hello 后注册 |
| `workers_start` | 启动一个已停止的命名 workspace |
| `workers_send` | 向 worker 发送一条消息 |
| `workers_stop` | 请求停止 worker（保留 session 记录） |
| `workers_destroy` | 销毁 worker runtime/身份；活跃 task 默认拒绝，force 需确认 |
| `tasks_create` | 创建 task（默认 queued） |
| `tasks_assign` | 指派 worker；worker 收到消息后进入 running |
| `tasks_wait` | 等待某个 task 的终态；带 timeout，不阻塞 UI |
| `approvals_list` | 只读列出 pending approval；manager 不能批准 |
| `workers_advise` | 给 worker 发一条具体建议（不是新 task） |
| `workers_ask` | 向 worker 提问；worker 通过 `worker.answer` 回答 |
| `tasks_request_evidence` | 要求 worker 补 diff/tests/日志摘要 |
| `tasks_review` | approve / needs_changes / reject；记录 review 历史 |
| `tasks_reopen` | changes_requested → running，要求 worker 修订 |
| `tasks_report` | 汇总多个 task 的状态/证据 |

`tasks_assign` 内部强制检查 repository write lease：写任务拿不到 lease 就保持
`queued/blocked`，不能发给 worker。review 最多 3 轮，超过后升级给人。

Worker 侧工具（注册在 worker 的 agent 里）：

| 工具 | 行为 |
| --- | --- |
| `task_submit_review` | 提交 task 结论 + evidence，触发 `task.review` |
| `task_evidence` | 补充 diff/tests/日志摘要 |
| `task_progress` | 显式更新 step（runtime 也会自动投影） |
| `manager_ask` | 向 manager 提问；blocking 时等待 `manager.answer` |
| `manager_explain` | 向 manager 解释判断、风险或偏差；默认不阻塞 |
| `manager_answer` | 回答 manager 发来的问题 |

工具只做薄封装；共享协议在 `internal/workerproto`，manager 编排在
`internal/manager`，便于 CLI/GUI/测试复用。

## 9. 展示（第二职责）

> 展示是 Manager 的第二职责；第一职责是评审/建议（见 4.2）。
> 目标不是把所有日志贴出来，而是让用户一眼知道：谁在做什么、进展到哪、哪里需要他。

展示原则：

- **事实与叙事分离**：`WorkspaceView` / `WorkerView` 由代码确定性生成；
  LLM 只生成一句 narrative，不负责状态、排序、时间戳等事实。
- **总览优先**：先给所有 worker 的一屏总览；attention queue
  （blocked / needs_changes / failed）排最前，然后 running，最后 done。
- **摘要优先**：每个 worker 一行：task、status、当前 step、last tool、files、tests、
  review verdict、tokens；细节按需展开。
- **变化优先**：manager 用一句话说明“自上次查看：A 完成、B 需要你、C 还在跑”，
  而不是重复整张表。
- **可下钻**：Enter 打开 worker 的 transcript/diff；manager 上下文不包含完整 transcript。
- **稳定与新鲜**：固定排序、时间戳；stale/unknown 明确标注；不假装实时。
- **不重复**：不粘贴 worker 的完整 transcript/tool logs；只给证据摘要和链接。

### 9.1 TUI（v1）

Manager 会话里增加一个 panel，行格式复用现有 `subagentPanel` 的思路：

```text
auth   running           修复登录 401     bash · 2 files · 1 failed
ui     blocked           waiting approval
tests  changes_requested manager: 测试只覆盖 happy path
docs   question          middleware or new handler? → manager answered
```

字段：

- worker / task / status
- 当前 step
- last tool
- files changed 数
- tests 结果
- tokens
- 是否 blocked/需要审批
- review verdict / manager comment（needs_changes 时显示原因）
- open question / 最近一次 answer（blocking question 优先显示）
- worker explanation 的短摘要（不默认展开）

不显示完整 transcript；Enter 打开对应 worker 的会话（复用现有 session 切换）。

### 9.2 GUI（第二阶段）

GUI 复用 `appsession.SessionHub` 的 controller/event 模型，增加 manager dashboard；
v1 不要求 GUI，避免同时改两套 UI。

### 9.3 非目标

- 不做手机端；
- 不做 Kanban 列拖拽；
- 不做跨机器 dashboard。

## 10. Manager 行为

Manager system prompt 的核心约束：

1. **第一职责是评审/建议**；第二职责是展示；承上启下贯穿两者。
2. 默认用比 worker 更强的模型；你是 tech lead，不是执行者，也不是路由器。
3. 质疑 worker 的假设、结论和证据；不要 rubber-stamp；证据不足就判 `needs_changes`。
4. 给具体建议：补哪个测试、解释哪个 diff、先复现哪一步；不要只说“再检查一下”。
5. 展示时先给总览/attention queue，再给单个 worker 摘要；不要粘贴大段日志/完整 transcript。
6. 不替 worker 做它正在做的任务；不要重复派活。
7. 不读完整 transcript；看 diff/tests/摘要；需要细节时 `workers_status` 或直接问 worker。
8. worker blocked 时，先判断是 approval、依赖还是错误；approval 转给人。
9. 汇报用结构化摘要：task、status、证据、review verdict、下一步；不要粘贴大段日志。
10. 不自动 merge；review/done 由人确认。
11. 可以拒绝/要求重做，但不能绕过 worker 的 sandbox/permissions。
12. 同一 task 最多 3 轮 review/needs_changes；超过后标记 blocked 并升级给人。
13. evidence/diff/log 必须脱敏、有界；provider 数据策略不允许时只看元数据。
14. worker 的 blocking question 必须及时回答、给建议或升级给人；不能假装没看见。
15. worker explanation 默认进入 dashboard/Q&A 历史，不无故打断 worker。
16. manager 需要细节时优先通过 `workers_ask` 双向提问，不读完整 transcript。

评审时至少检查：

- 结论是否有测试/证据支撑；
- 失败路径/边界是否覆盖；
- diff 是否与结论一致；
- 是否有未解释的风险/副作用；
- 是否偏离 task、重复劳动或改错文件。

Manager 的上下文只包含：

- task/worker 摘要；
- 最近 N 条 TaskEvent；
- 需要时的单个 worker 详情；

不包含所有 worker 的完整对话。

## 11. 与现有代码的接入点

| 现有组件 | 用途 |
| --- | --- |
| `internal/workspace` `list/status/start/stop` | worker 发现与生命周期 |
| `internal/workspace/owner.go` | 复用 owner 证明/私有 socket 的思路；不直接扩展其 action |
| `internal/tuiosctl` `Window` / `PaneControlAgent` | 只用于 worker 身份发现；不承担通信 |
| `internal/golderhome` | `$GOLDER_HOME/manager/` 路径 |
| `internal/filelock` | manager 单例锁、task 文件锁 |
| `internal/agenttool` | 新增 manager 工具 |
| `internal/cli/tui` | `golder manager` 会话、manager panel |
| `internal/cli/tui/subagentpanel.go` | 行渲染/选择/展开的参考实现 |
| `gui/appsession` `SessionHub` / `Controller.Events` | GUI 第二阶段的 event 聚合参考 |
| `internal/session` | task 与 session id 的关联；不改变现有 JSONL 格式 |
| `internal/runtime` | TaskEvent 投影（TurnStart/ToolExecution/MessageEnd/approval） |
| `internal/redact` | evidence/diff/log 进入 manager 前的脱敏 |
| `internal/workerproto`（新增） | GWP frame/codec/session/mux/resume |
| `internal/remotecontrol` | 不在 v1 范围 |

新增包建议：

```text
internal/manager/
  registry.go     # worker 发现/合并/stale 判定
  taskstore.go    # JSONL + snapshot
  gwp.go          # GWP client/session 管理
  client.go       # manager 侧客户端
  server.go       # worker 侧控制服务（如放在 worker 进程）
  events.go       # TaskEvent 类型/序列
  view.go         # WorkspaceView/WorkerView 投影
  wake.go         # review/blocked/question 唤醒队列
  lease.go        # repository write lease
  attempt.go      # task attempt / worker instance fencing

internal/workerproto/
  frame.go        # binary framing / checksum / version
  codec.go        # v1 JSON payload codec
  mux.go          # smux/yamux streams / request correlation
  resume.go       # heartbeat / reconnect / seq gap / snapshot

internal/agenttool/manager_tools.go
internal/cli/tui/managerpanel.go
```

## 12. MVP 阶段

### Phase 0：只读 registry + dashboard（工程起点）

- `golder manager` 启动 manager 会话；
- 扫描 `workspace list/status` + `tuiosctl.ListWindows`；
- 显示 workspace/pane/conversation、running/stopped/unreachable、cwd、last activity；
- 不启动/停止/发送任何 worker；
- 不做 task store；旧 worker 显示 read-only/unknown。

验收：

- 同一 `GOLDER_HOME` 下多个 workspace / 多个 agent pane 都能发现；
- shell/browser pane 不被误认为 worker；
- stopped/unreachable 不误报 running；
- 不修改任何 workspace 状态；
- manager 退出后 worker 继续运行。

### Phase 1：单 worker 垂直切片（Task + 控制）

- task store（JSONL）+ attempt/workerInstance；
- 一个 manager、一个 opt-in worker、一个 task；
- GWP 持久双工通道：frame/codec/heartbeat/requestId；
- `workers_create` / `workers_destroy` + worker template；
- `tasks_create/assign`；
- `workers_send` / `workers_ask` 通过 GWP；
- worker `manager_ask` / `manager_explain` / `manager_answer`；
- 基础 task 行。

验收：

- 从 manager 创建 task 并派给 stopped worker，worker 启动并收到消息；
- 只操作选中的 pane，不影响同 workspace 的其他 agent；
- 没有 GWP token/opt-in 时拒绝发送；
- manager/worker 可同时发送，互不阻塞；
- manager 从 absent 创建 worker，hello 后进入 ready；
- idle worker 可 destroy；有活跃 task 时默认拒绝，force 先取消并标记 task；
- destroy 不删除仓库/会话历史，空 workspace 仅在显式允许时删除；
- task 状态在 manager 退出/重启后恢复。

### Phase 2：评审/建议闭环（核心）

- `task_submit_review` / `task_evidence`；
- `worker.question` / `manager.answer`；
- `task.review` 进入 wake queue，唤醒 idle manager；
- `tasks_review` / `tasks_request_evidence` / `workers_advise`；
- `changes_requested → running → review`；
- review 历史 + 最多 3 轮预算；
- evidence 脱敏、有界。

验收：

- manager 已回答用户并 idle 后，worker 提交 review 仍能唤醒 manager；
- manager 判 `needs_changes`，worker 修订后重新提交；
- review/advice 在 manager 重启后恢复；
- 超过 3 轮进入 blocked 并升级给人；
- manager 不能自动批准 runtime approval。
- blocking question 能唤醒 manager，回答后解除 blocked。

### Phase 3：多 worker 进度与展示（第二职责）

- worker 侧 TaskEvent 投影 + ring buffer；
- `worker.subscribe` 流；
- attempt/instance fencing；
- manager panel 实时更新 step/tool/files/tests/tokens；
- attention queue（blocked / needs_changes / failed）；
- 确定性 `WorkspaceView` / `WorkerView`；
- LLM 只生成 narrative；
- `task.blocked` 与 approval 只读展示。

验收：

- 所有 worker 都在总览里；attention queue 排序正确；
- 同一 workspace 的多个 agent pane 分别显示；
- progress/explanation 不唤醒模型；review/blocked/question 才唤醒；
- 断线重连、ring buffer gap、旧事件回放都不会污染状态；
- 摘要不包含完整 transcript。

### Phase 4：Repository write lease + 恢复/审计

- repo write lease；
- 同仓库单 writer，其他 worker read/review/test；
- lease 过期、worker 崩溃、manager 重启恢复；
- audit/singleton/stale/unknown。

验收：

- 两个写任务派发到同一仓库时，第二个保持 queued/blocked；
- 用户显式允许后才并发写；
- worker 崩溃后 lease 过期，task 不自动标 done；
- manager 重启后 task/review/advice/lease 状态可恢复；
- stale/unknown 不误报 running。

## 13. 持久化与恢复

- `manager.lock`：单例；第二个 manager 只读 attach 或拒绝。
- `config.toml`：manager 的 model/provider/thinking；不含 secret。
- `workers.json`：原子替换；启动时与 workspace catalog + pane metadata 合并。
- `tasks.jsonl`：append-only；每条带 `seq`；启动时重放；
  包含 `task.evidence` / `task.reviewed` / `task.advice` / `task.changes_requested` /
  `worker.question` / `worker.explanation` / `worker.answer` / `manager.answer`。
- task/event 带 `attempt`、`workerInstance`、`sessionId`、`runId`；恢复时丢弃旧 attempt。
- `tasks.snapshot.json`：退出/定期写，加速恢复；快照损坏时回退 JSONL。
- `leases.json`：repo write lease；启动时清理过期 lease。
- worker create/destroy 写入 `audit.jsonl`；destroy 不删除 session 历史。
- worker 的 `lastSeenAt` 超过 TTL（例如 10s）标记 `unknown`，不直接标 stopped；
  以 workspace status 为准。
- manager 崩溃不影响 worker；重启后从 `tasks.jsonl` 恢复，向 worker 重新订阅 `fromSeq`；
  ring buffer 断档时全量 resync。

## 14. 安全

- GWP 仅本地 Unix domain / Windows named pipe，0600，每 worker 独立 token + peer 校验；
- GWP 只传结构化消息，不授予 shell/文件权限，不绕过 sandbox；
- tuios 仍用于人工终端操作，但不承担 manager/worker 通信；
- manager 不能绕过 worker 的 sandbox/permission；
- manager 只能展示 pending approval，不能批准；
- 高危操作必须由人在 worker UI 或明确的人工确认入口批准；
- manager 的 review approve 不等于高危 approval；merge 仍由人确认；
- evidence/diff/log 进入 manager 前必须脱敏、有界；
- provider 数据策略不允许时，manager 只看元数据；
- 同一 task 最多 3 轮 review，超过后升级给人；
- `workers_create` 只能使用已审核 template，校验 project/provider/model，不允许任意命令注入；
- `workers_destroy` 默认需人工确认，确认绑定 workerId + workerInstance；
- destroy 不删除仓库、git 历史或会话日志；空 workspace 删除需显式授权；
- `audit.jsonl` 记录：谁（manager session）、对哪个 worker、做了什么、结果；
- worker 的 transcript/secret 不进入 manager 上下文；
- 不新增网络监听；远程控制不在 v1。

## 15. 测试

### 单元

- registry：running/stopped/unreachable/stale 判定；
- task store：append/replay/snapshot/损坏回退；
- GWP：token/peer 拒绝、frame 校验、双向并发、requestId 超时/取消；
- channel 多路复用、背压、优先级、progress 合并；
- heartbeat、重连、`fromSeq` gap、snapshot resync；
- ring buffer gap / snapshot resync / duplicate / out-of-order；
- attempt/workerInstance fencing；
- repo write lease：单 writer、过期、崩溃恢复；
- wake queue：review/blocked/question 唤醒，progress/explanation 不唤醒，合并去重；
- 状态机：queued→running→blocked/review→done/failed 的非法迁移。

### 集成

- 启动两个命名 workspace，manager 发现并显示；
- start/send/stop 只影响目标；
- manager 退出/重启，task 状态恢复；
- worker 崩溃，task 进入 failed/blocked；
- approval 路由：manager 只转交，不越权。
- manager 质疑一个无证据的 done，要求补测试；worker 修订后 approve；
- manager 给 advice，worker 收到并记录；review/advice 在重启后恢复；
- manager 不能自动批准高危操作；review approve 不等于 approval。
- 3 个 worker（running/blocked/changes_requested），manager 总览包含全部，
  attention queue 排序正确；摘要不包含完整 transcript；
- stale/unknown 明确标注，不误报 running。
- 同一 workspace 两个 agent pane 显示为两个 worker；shell/browser 不算 worker；
- idle manager 被 worker review 唤醒；关闭 auto-review 后不唤醒；
- 旧 attempt 事件不能覆盖新 task；
- 两个写任务竞争同一 repo lease，第二个保持 queued/blocked；
- evidence 超限/未脱敏时拒绝进入 manager 上下文；
- review 超过 3 轮进入 blocked 并升级给人。
- worker blocking question 唤醒 idle manager；answer 后解除 blocked；
- non-blocking question 不停止 worker；explanation 默认不唤醒；
- manager `workers_ask` → worker `manager_answer` 闭环；
- 双向同时发送不互相阻塞；慢 consumer 不拖垮 runtime；
- GWP 消息不经过 TTY/ANSI，也不生成终端输入。
- create：template 校验、workspace/pane 创建、hello 超时清理、重复 name；
- destroy：idle 成功、active 拒绝、force 取消、lease 释放、幂等、空 workspace 删除边界；
- destroy 不删除仓库/session 历史；确认绑定 workerInstance。

### UI

- TUI panel 的 golden 测试：长 task、blocked、unknown、空列表；
- WorkspaceView golden：所有 worker 都在，attention 优先，排序稳定；
- 摘要长度有界，不包含完整 transcript/tool logs；
- 状态/排序/时间戳由代码生成，LLM narrative 不参与事实判断；
- 不改变现有 transcript/input 布局（manager panel 只在 manager 会话出现）。

## 16. 开放问题

1. GWP server 放 worker 进程还是 workspace daemon？建议先放 worker 进程，
   通过 pane metadata 注册；daemon 转发作为后续优化。
2. manager 单例是否足够？多 manager 只读 attach 的交互需要明确。
3. task store 何时切 SQLite？v1 先 JSONL，量级上来再评估。
4. `tasks_wait` 的默认 timeout/轮询 vs 事件等待。
5. manager 默认强模型的选择与成本；是否允许 manager 和 worker 用不同 provider？
6. worker 能否拒绝 manager 的建议/评审？分歧如何记录并升级给人？
7. review rubric、抽样和预算的具体配置。
8. 展示密度：一屏能放多少 worker？是否分组/折叠？用户能否配置？
9. GUI 第二阶段是否复用 `SessionHub` 还是单独 manager controller。

## 17. 兼容性与迁移

**结论：新增功能，默认不改变现有用法。**

| 现有用法 | 是否变化 |
| --- | --- |
| `golder` / `golder workspace` / `golder workspace -s` / attach/status/stop/list | 不变 |
| 不运行 `golder manager` | 没有 manager 进程/panel/GWP server，行为与今天一致 |
| 默认 provider/model/session | 不变；`golder manager` 是新命令 |
| session JSONL / `config.toml` / workspace owner records | 不修改；manager 状态在 `$GOLDER_HOME/manager/` |
| Phase 0 只读 dashboard | 不写任何 workspace 状态 |
| Phase 1 控制 | 只对 manager 启动/显式 opt-in 的 agent pane 开启 GWP；旧 worker 只读发现 |
| manager 的 send | 通过 GWP 双工通道；不写 TTY，不替换 workspace daemon |
| manager create/destroy | 新能力；create 使用 template，destroy 默认确认；不改现有手工 workspace 用法 |
| 同仓库多 worker | 默认单 writer；read/review/test 可并行；不改变现有 workspace 行为 |
| 新 `[manager]` 配置 | 可选；旧 config 不需要迁移；没有配置时用默认 |
| GUI / Android | 不需要改；忽略 manager state |
| 旧 session 没有 task/worker metadata | 显示 unknown/read-only，不报错 |

回滚：

- 停止 `golder manager` 即可；现有 worker/session 继续运行。
- 删除 `$GOLDER_HOME/manager/` 只丢 manager 的 task/review 历史，不影响 worker/session。
- 不修改现有 `workspace` 的 owner 协议；manager 只读复用 `list/status`，
  manager/worker 通信通过独立 GWP 通道。

## 18. 附录：CLI 形态

```bash
golder manager                 # 在 TTY 中打开 Manager，默认使用当前项目根目录
golder manager tui --project /path/to/local/project
golder manager tui --auto-review=false
golder manager status --json   # 输出 registry/task 快照
golder manager create --name reviewer --project "$PWD" --template read-only
golder manager assign --worker WORKER_ID --goal 'Summarize the test coverage'
golder manager advise --task TASK_ID --body 'Check the failure paths'
golder manager review --task TASK_ID --verdict needs_changes
golder manager reopen TASK_ID
golder manager destroy --instance INSTANCE WORKER_ID
```

自动评审只提出建议，例如指出“现有证据只覆盖成功路径，建议补负例”；由操作者确认是否要求修订、重新派发或接受结果。没有证据时不会把测试状态标成通过。

在项目里启动后，可以直接说「解释这个配置」或「修一下这处文档」，不需要先创建 worker。Manager 可在当前项目内用 `read`、`grep`、`find`、`view_image` 和 `apply_patch` 自己处理；遇到适合并行、隔离或独立复核的任务，再选择复用或创建 worker。创建和派发仍需操作者确认。

`project_context` 提供本地项目目录和内置模板。对话中 `workers_create` 默认用当前项目和 `read-only`；派发写任务时可选 `coding`。`tasks_create` 的只读任务可省略 `repo`，写任务默认使用当前项目。没有平台项目 ID，也不接受仓库 URL 作为本地项目路径。

在已有的 Golder workspace 里，Manager 默认在自己的 pane 旁创建受管 worker pane，不抢焦点，也不启动第二个 daemon。无法验证当前 pane 或目标 workspace 时会拒绝创建，不会绕过嵌套检查。在普通终端里，Manager 自己处理任务不需要 daemon，只有创建 worker 时才可能启动一个无界面的 workspace daemon。

能识别当前 pane 不等于能控制任意 pane。Manager 的 `workers_create` 只能启动受管 worker；Manager 和 worker 都不向模型开放通用 pane 控制或浏览器工具。需要这些功能时，使用有相应工具和权限的普通 Golder 会话。

## 19. 实施记录（2026-12-08）

前文保留设计目标，本节记录当前产品行为：

| 路径 | 实际行为 |
| --- | --- |
| Manager TUI | `golder manager` 在终端中启动实时面板；默认在输入框上方显示汇总和最优先 worker，F6 切到总览，方向键选 worker，Enter 展开摘要，Space 把当前 worker 折叠成一行（多个 worker 时不占面积）；F7 切换自动评审。每个 worker 展开时按三行显示：身份与状态、任务目标、进度。空闲时为待评审或阻塞的任务生成建议，不自动派任务、应用 verdict 或授权工具。 |
| 桌面 GUI | 导航栏 `Mgr` 打开只读快照，可刷新和展开单个 worker。桌面不会成为第二个 manager 写入进程。 |
| 生命周期 | Manager 只维护自己创建并注册的 opted-in worker，不再发现或接管普通 pane。创建、重启需通过认证的 `worker.hello` 并匹配已验证 workspace 的 pane；销毁需指定精确的 instance。`read-only`/`coding` 是内置模板；自定义 JSON 位于 `$GOLDER_HOME/manager/templates/`，文件限 0600。模板只接受 provider、model、thinking、role、capabilities。 |
| 评审与消息 | `send`、`advise`、`ask`、`evidence` 走 GWP。对已提交评审的任务，建议和补证据请求在下一次显式 `reopen` 时带入。保存评审历史、建议和 Q&A。 |
| 恢复 | task 日志持久化 attempt、租约和重放序号。`worker.subscribe` 通过有界日志补齐断线事件；缺口时回传进度快照和仍保留的关键事件，并标注 `replayGap`。不重放结果不明的写操作；旧版本写在只读 worker 上的 `dispatch_unknown` 残留会在启动时自动回滚。 |
| 写入与审批 | 同一或相互包含的仓库路径只允许一个 writer，但这条租约只约束任务派发与 `apply_patch`：Manager 仍然拒绝第二个写任务，`apply_patch` 也只能改项目与有效租约共同覆盖的路径。**Shell 不受租约约束**——见下一行。Manager 的补丁需要确认并占用同一写入租约，不支持用 `/rewind` 撤销。只读模板的 worker 没有编辑工具；写任务的 `apply_patch` 只允许修改项目和有效租约共同覆盖的路径。需要人工授权的调用在 headless worker 中停止，不由 Manager 代批，任务标记为 `operator_required`。 |
| 内置工具 | Manager 和 worker 复用普通 Golder 的 `tuios`、`workspace`、`browser`、`bash`/`write_stdin`、网页搜索和抓取工具，取决于环境可用性及工具配置。**Manager 与 worker 的 shell 都是可写的，能力与普通 Golder 会话一致**，因此可以直接执行 `git`、测试和构建。代价是已知且明确接受的：shell 命令不带租约，一个 agent 可以改动另一个持有租约的 agent 正在写的仓库；需要与其他 agent 串行化的编辑仍应走 `apply_patch`。不开放外部扩展、可执行 hooks 或其他 pane 的主机控制。 |
| 辅助 pane | Manager 可跨任务保留自己的辅助 pane；worker 每次任务尝试都使用独立工具状态。Worker 的辅助 pane 默认开在它所在的 workspace，不抢焦点，用完应主动关闭；任务完成、失败、取消或租约过期时兜底清理，只处理本次创建的 pane，不关闭 worker 的主 pane 或其他人的 pane。浏览器通过已验证的控制端点正常退出；暂停等人工处理、身份不明或退出未确认的 pane 会保留并上报，不强关。 |
| 路径授权 | Manager 对话中可用 `paths_list` / `paths_grant` / `paths_revoke` 管理独立路径策略；必须指定 `workerId`，且路径只能在该 worker 的项目目录内。授权在下一次派发或 reopen 时快照给 worker，不会扩大普通 golder 会话的全局 grants/trust。worker 的读取也被限制在项目路径内。 |

Manager 默认沿用普通 Golder 的全局 provider、模型、连接配置和凭据。若要单独覆盖，可在 `$GOLDER_HOME/manager/config.toml` 设置 `model`、`provider`、`thinking`，或在启动时传 `--model`、`--provider`、`--thinking`；不需要在 Manager 配置里重复写凭据。该文件还支持 `auto_review` 和 `metadata_only`。自动评审使用有界输入和一次短模型调用；`metadata_only` 不向评审模型提供任务目标、问题正文或证据。

一个状态根同一时间只允许一个 Manager 写入进程。`golder manager sync` 手动补齐事件；互动 TUI 持续同步。网络断开或进程丢失不代表任务完成，也不立即释放可能仍在使用的租约。已停止或已过期的任务可显式重新派发；新 attempt 不继承旧事件。崩溃后的未同步事件只存在于 worker 进程内，不能在 worker 进程消失后补回。

当前边界：GUI 仅显示持久化摘要，不提供任务变更、完整 transcript 或 diff 查看器；受管 worker 不自动执行测试命令；同仓库并发写、跨机器接入及自动重新派发未启用。workspace 生命周期沿用嵌入式 workspace 的平台支持，Windows named pipe 并不意味着 Windows workspace 生命周期已支持。
