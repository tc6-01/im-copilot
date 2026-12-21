# 设计评审与优化建议（2026-12）

> 路线图的当前权威版本见 [`technical-design.md`](technical-design.md) §11；本文保留评审论证。

结论先行：整体分层（L1 通道 / L3 执行器 / S1 文档插槽 / 本地审视台）清晰，人工审批外发、脱敏二次确认、幂等与断线补偿等「安全底线」做得扎实。主要短板集中在 **编排引擎的并发一致性与可观测性**，以及 **派单前上下文质量（本次以准入闸口补齐）**。

## 必改项（P0）

| # | 问题 | 影响 | 方案 | 本次状态 |
| --- | --- | --- | --- | --- |
| 1 | 派单前无上下文质量门槛 | 下游空转、反复 `blocked`，Agent 成本浪费 | 准入闸口（见 `admission-gate.md`） | ✅ 已实现 |
| 2 | `SaveTask` 整行覆盖、无状态前置条件；`StopTracking` / `RecreateIssue` / worker 可能互相覆盖 | 并发下状态回退、重复派单 | 状态跃迁统一走 CAS：`TransitionState(from…, to)` / `SaveTaskIfState(t, expect)` | ✅ 新增 CAS 原语，准入链路与 `CloseTask` 全部使用；存量 Triage / 派单后状态 / `PromoteIgnoredTask` / `RecreateIssue` / `StopTracking` / `PublishTaskReport` 仍为 `SaveTask`，⏳ 下一步迁移 |
| 3 | `engine.go` 1,055 行单文件，职责混杂 | 难评审、难测试 | 按职责拆分：`engine`（生命周期/循环）、`ingest`（接入）、`pipeline`（分类→派单→跟踪）、`admission`、`actions`（人工动作）、`helpers`；状态常量集中到 `model/state.go` | ✅ 已拆分，行为不变（原测试全绿） |
| 4 | Multica `issue create` 未显式 `--status` | 服务端默认状态若为 backlog，指派给 Agent 也不会启动 run，任务永远「执行中」 | 默认 `--status todo`（`create_status` 可配，`none` 关闭） | ✅ |
| 5 | Multica 服务端「活跃重复」拒绝创建 | 上游 LLM 已判定 create，仍被服务端拒绝 → FAILED | 默认带 `--allow-duplicate`（`allow_duplicate: "false"` 可关） | ✅ |
| 6 | fast 模式在 worker 内阻塞轮询最长 45s，仅 4 个 worker | 4 个 fast 任务即可堵死全部分类/派单 | fast 轮询改为 tracker 驱动（`next_poll_at_ms` + 快间隔），worker 只做一次性动作 | ⏳ 建议下一迭代（需调整时序测试） |
| 7 | 状态变更错误被大量 `_ =` 吞掉 | 卡单无迹可查 | 统一 `e.save(t)` 包装：失败打结构化日志 + `last_error` + SSE `task_error` | ⏳ 建议 |

## 文档核对中发现并修复的实现缺陷（v2.0 梳理）

| # | 问题 | 影响 | 修复 |
| --- | --- | --- | --- |
| 8 | `recoverOnStartup` 只查询 `TRIAGING / DISPATCHING / RUNNING`，`ADMISSION_CHECKING` 分支永远不会命中 | 校验进行中进程退出 → 重启后任务永久卡在「准入校验中」 | 查询加入 `ADMISSION_CHECKING`；新增 `TestRecoverOnStartupResumesAdmissionChecking`（修复前失败、修复后通过） |
| 9 | `moveToTracking` 以「任务已有任何草稿」判断是否跳过过渡草稿，`admission` 缺项提醒也被算入 | 经过追问再放行的 slow 任务没有过渡草稿，群里得不到「已转后台排查」 | 改为 `Store.HasReplyDraft`（不计 `admission`）；`TestAdmissionGateFullLoop` 增加断言 |

## 后续项（P1 / P2）

- **捞回不经准入**（P1）：`PromoteIgnoredTask` 直接置 `DISPATCHING`，跳过准入闸口；建议复用 `enterAdmission`。
- **`defaults.unmatched_intent` 未生效**（P2）：字段已解析但引擎未读取（未匹配意图固定转人工），建议接入或移除。
- **执行器 `blocked` 语义**（P1）：Multica issue 处于 `blocked` 时当前视为 running，直到 24h 超时。建议 `TaskStatus` 增加 `NativeStatus`，blocked 时生成「下游需要补充信息」过渡草稿，并可复用准入闸口的追问能力（向群里补问后 `AppendToTask --steer-active` 回灌）。
- **上下文补充回灌**（P1）：已派单任务收到同人补充时目前走 Dedup→append；建议直接按 `external_task_id` 绑定（同群同人 + 引用匹配，与准入同一套规则），减少一次 LLM 调用和误判。
- **Multica 元数据写入**（P2）：`issue create` 后再两次 `metadata set`，失败被忽略且 SearchTasks 是 N+1 调用；可改用 `--property` 原子写入或批量查询。
- **可观测性**（P1）：增加 `/api/metrics`（各状态计数、LLM 调用次数/失败率、准入通过率、平均追问轮次、执行器耗时）；`doctor` 加入配置引用检查与 SQLite 体积。
- **配置热加载**（P2）：目前改配置需重启；可加 `SIGHUP` 重载 + `validate` 预检，审视台保持只读（配置含密钥引用，不建议网页可写）。
- **过度设计收敛**（P2）：`dispatch_mode fast/slow` 与 `fast_task_timeout_sec` 可合并为「首个结论等待时长」，fast 超时后与 slow 路径完全一致；`report_output` 三层覆盖可保留，但审视台展示「最终生效值」（本次 `/api/config` 已输出 effective 值）。
- **LLM 客户端**（P2）：目前 OpenAI 兼容 chat；建议支持按调用类型配置模型（分类/准入用小模型，回复撰写用大模型）及调用超时独立配置。

## 本次未改动但已验证的点

- 幂等键 + 断线补偿 + 外发回显过滤链路完整；准入补充复用了同一幂等键体系，并新增 `(task_id, message_id)` 唯一约束。
- ApprovalRecord 文本哈希校验在通道层强制执行，缺项提醒外发同样受约束。
