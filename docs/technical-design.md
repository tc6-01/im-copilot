# 多平台智能技术支持副驾（IM Copilot）技术方案

| 文档属性 | 内容 |
| :--- | :--- |
| **文档版本** | v1.2（整理定稿版 · 对齐 [PRD v3.1](./多平台智能技术支持副驾（IM%20Copilot）PRD%20v3.1.md)） |
| **架构模式** | **Core 微内核（Go）** + **L1 渠道插件** + **L3 专家插件** + **可选 S1 过程文档插件** |
| **技术栈** | **Go 1.25+** + **纯 Go SQLite**（`modernc.org/sqlite`，零 CGO）+ **`//go:embed` 内嵌单页 Web 审视台** |
| **运行宿主** | **个人 macOS 本机**（`darwin/arm64`，仅绑定 `127.0.0.1`，`launchd` 用户级常驻托管） |
| **CLI 实测基线** | 钉钉 `dws v1.0.73`、飞书 `lark-cli v1.0.98`、私有化 `multica v0.15.0`（兼容扩展 `orca v1.4.314`） |
| **工程规模控制** | 全新独立 Go 服务（完全不依赖、不改动 `cc-stand`），核心代码控制在 ~2,500–3,000 行 |

---

## 1. 架构定位与全局工程边界

系统定位为跑在开发者个人 Mac 上的**人机协同技术支持副驾单二进制服务（`im-copilot`）**。编码前先锁定以下边界，后续实现不得越界。

### 1.1 宿主环境与信任边界
1. **单机单用户**：仅服务于当前登录 Mac 的开发者「本人」（1 个钉钉身份 + 1 个飞书身份），不做多租户与团队排班。
2. **仅回环网络暴露**：HTTP/SSE 审视台**代码层强制校验只允许绑定 `127.0.0.1` / `localhost`**，拒绝绑定 `0.0.0.0` 或局域网地址；无需引入 Web 登录鉴权、Session 或 TLS。
3. **零业务凭证存储**：`im-copilot` **不保存、不刷新、不复制**钉钉、飞书、Multica、Orca 或各家云文档的 OAuth Token，100% 委托本机已登录 CLI（或对应插件独立环境变量）管理。Core 仅读取 `LLM_BASE_URL`、`LLM_API_KEY`、`LLM_MODEL`。
4. **与 `cc-stand` 彻底解耦**：不 Fork、不引用 `alibaba/cc-stand`（其全仓 1,327 个文件围绕 15 种本机终端 Coding Agent 的 PTY/ACP 会话构建，过重且编排模型不同）；仅吸收其「纯 Go 零 CGO 单二进制 + 三态投递回执 + 出站回显过滤」三项工程实践。

### 1.2 本期明确不做（Out-of-Scope）
* **不做跨平台服务端化**：不支持 Linux / Windows / Docker 部署，不做远程访问与跨机凭证迁移。
* **不做大模型自主调工具**：Core 内的大模型 **零 Tool、零 MCP、零 Shell 权限**，不做多轮 ReAct 循环。
* **不做任何静默自动外发**：配置与代码中均不存在 `auto_send` 分支；未经本人在审视台点击【发送】，任何代码路径无法向 IM 群发出消息。
* **不做外部中间件与重前端构建**：不引入 Redis / MQ / Postgres；前端采用内嵌轻量单页应用，`go build` 一步产出完整可执行文件。
* **不主动接话**：除防抖窗口内同一提问人的连续追问外，未 `@本人` 的群消息一律不触发。

### 1.3 模块职责与禁区矩阵

| 模块分层 | Go 包路径 | 只负责做什么（In-Bounds） | 严禁做什么（Out-of-Bounds） |
| :--- | :--- | :--- | :--- |
| **L1 渠道插槽** | `internal/channel/*` | 1. 消费 CLI 事件流并归一化为 `IMEvent`<br>2. 按参数拉取前文、追问与断点补拉历史<br>3. 校验 `ApprovalRecord` 哈希后调 CLI 回发，返回三态结果（`Confirmed / Rejected / Unknown`）<br>4. 探测 CLI 登录态健康度 | • 严禁感知白名单、路由表或防抖时间<br>• 严禁自行重试（尤其是回执未知时）<br>• 严禁直接读写 SQLite 业务表<br>• 严禁无 `ApprovalRecord` 执行发送 |
| **Core 编排与存储** | `internal/engine`<br>`internal/store`<br>`internal/report` | 1. **全局状态唯一拥有者**：幂等去重、白名单与自发回显过滤、12s/30s 防抖聚合<br>2. 驱动路由匹配、查重派单、45s 快轮询与降级、5m 慢追踪与 `SUPERSEDED` 草稿替换<br>3. 组装标准化排查报告 `InvestigationReport`、按策略调用 S1 文档插件<br>4. 驱动脱敏扫描、macOS 原生通知、休眠唤醒与崩溃恢复 | • 严禁硬编码任何钉钉/飞书/Multica/云文档平台的私有字段名或 CLI 参数<br>• 严禁绕过 `store` 事务在内存中裸改任务/草稿状态 |
| **LLM 判定层** | `internal/llm` | 无状态纯函数式推理（固定 3 个入口）：<br>1. `Triage`（意图 + 置信度 + 摘要 + 关键词 JSON）<br>2. `Dedup`（是否合并同群活跃工单 JSON）<br>3. `Rewrite`（按 L3 结论与口吻生成回复正文） | • 严禁挂载任何 Tool / Function / MCP<br>• 严禁访问本地文件、网络或数据库<br>• 严禁在 L3 无结论时自行猜测业务答案 |
| **L3 专家插槽** | `internal/executor/*` | 1. 检索同群近 24h 活跃候选任务<br>2. 幂等创建任务并绑定来源群元数据<br>3. 向在途任务追加追问上下文并唤醒 Agent<br>4. 查询运行状态，提炼**结构化排查步骤 `steps[]` + 根因 + 结论**，归一化 `Retryable` 错误 | • 严禁感知上游 IM 平台差异或下游过程文档存放在哪家云盘<br>• 严禁反向触发任何 IM 消息发送 |
| **S1 过程文档插槽（可选）** | `internal/sink/*` | 1. 接收 Core 脱敏组装后的标准 `InvestigationReport`（结构化字段 + 标准 Markdown）<br>2. 发布或原地更新至指定云文档/云盘（飞书/Google Drive/腾讯/石墨/钉钉等），返回 `{doc_id, url}` | • 未配置时不启用（过程默认停留在原地）<br>• 严禁修改任务状态或编造内容<br>• 发布异常不得阻塞主链路产出草稿 |
| **L4 审视台** | `internal/server`<br>内嵌 Web UI | 1. 展示待审草稿、原群上下文、报错截图、**下游排查步骤时间线**及已过滤列表<br>2. 已接入 S1 插件时，提供**可选输出排查过程为文档**开关/按钮<br>3. 实时渲染脱敏高亮；点击【发送】时生成 `ApprovalRecord` 交由 `engine` 外发 | • 严禁在前端维护独立状态机<br>• 严禁自动或定时调用 `/send` 接口 |

---

## 2. 总体架构与 Go 工程分层

### 2.1 运行时架构全景图

```mermaid
flowchart LR
    subgraph EXT_L1["上游 IM CLI (本机已登录)"]
        DWS["钉钉 dws v1.0.73"]
        LARK["飞书 lark-cli v1.0.98"]
    end

    subgraph APP["im-copilot 单二进制进程 (macOS 127.0.0.1:18890)"]
        CH["L1: internal/channel\ndingtalk · feishu"]
        ENG["Core: internal/engine\n防抖 · 路由 · 快慢轮询 · 恢复"]
        ST[("internal/store\nSQLite WAL 单写事务")]
        LLM["internal/llm\n无工具 Triage / Dedup / Rewrite"]
        REP["internal/report + sanitize\n标准排查报告组装 · 脱敏高亮"]
        EX["L3: internal/executor\nmultica · orca"]
        SK["S1: internal/sink (可选)\nnoop(停留原地) / 飞书 / GDrive / 腾讯 / 石墨"]
        SRV["L4: internal/server + notify\nREST · SSE · Web 审视台 · macOS 通知"]
    end

    subgraph EXT_R["下游专家与可选文档目标"]
        MUL["Multica v0.15 / Orca v1.4"]
        DOCS["外部云盘 / 在线文档\n(仅接入 S1 且启用时输出)"]
    end

    DWS & LARK <-->|"cliexec (stdin/NDJSON)"| CH
    CH <--> ENG
    ENG <--> ST
    ENG <--> LLM
    ENG <--> EX
    EX <-->|"cliexec (stdin/JSON)"| MUL
    ENG --> REP --> ST
    ENG -.->|"可选 Publish(InvestigationReport)"| SK
    SK -.->|"返回文档 url"| DOCS
    SRV <--> ENG
    SRV <--> ST
    SRV -->|"人工点击【发送】\nApprovalRecord"| CH
```

### 2.2 Go 目录结构与单向包依赖铁律

```text
im-copilot/
├── cmd/im-copilot/
│   └── main.go                  # CLI 入口：serve / validate / doctor
├── internal/
│   ├── model/                   # 零依赖领域模型：IMEvent, Task, Draft, InvestigationReport, ApprovalRecord
│   ├── config/                  # routing.yaml 解析、${ENV} 展开、启动强校验
│   ├── cliexec/                 # 子进程安全执行底座（禁 shell、stdin 管道、Setpgid + SIGTERM）
│   ├── sanitize/                # 确定性脱敏扫描器（正则 + Shannon 信息熵 → 字符偏移）
│   ├── report/                  # 标准 InvestigationReport 组装与统一 GFM Markdown 渲染
│   ├── llm/                     # OpenAI 兼容无工具 HTTP 客户端（Triage / Dedup / Rewrite）
│   ├── channel/                 # L1 ChannelAdapter 接口 + dingtalk / feishu 实现
│   ├── executor/                # L3 ExecutorPlugin 接口 + multica（及 orca 扩展）实现
│   ├── sink/                    # S1 ReportSink 接口 + noop（默认停留原地）及各云文档插件实现
│   ├── store/                   # SQLite WAL 持久化与跨表原子状态跃迁
│   ├── notify/                  # macOS osascript 原生系统通知（同群 60s 合并防抖）
│   ├── engine/                  # 唯一编排核心：组装 store, channel, executor, sink, report, llm, sanitize, notify
│   └── server/                  # 127.0.0.1 HTTP API + SSE + //go:embed ui.html
├── deploy/
│   └── com.imcopilot.agent.plist
├── routing.example.yaml
└── go.mod
```

**包依赖红线**：
1. `channel`、`executor`、`sink`、`llm`、`sanitize`、`store`、`notify` 为平行叶子能力包，**彼此零互相 import**（`report` 仅依赖 `model` 与 `sanitize`）；
2. 只有 `engine` 负责跨包编排；
3. `server` 严禁绕过 `engine` 直接调用 `channel`、`executor` 或 `sink` 的写操作。

### 2.3 第三方直接依赖清单
`go.mod` 直接依赖严格锁定为 **4 个库**，其余全用 Go 标准库：
* `modernc.org/sqlite`：纯 Go SQLite 驱动（零 CGO，编译快、部署干净）；
* `gopkg.in/yaml.v3`：解析 `routing.yaml`；
* `github.com/google/uuid`：生成任务与草稿唯一 ID（兼作 CLI 回发幂等键）；
* `golang.org/x/sync`：`errgroup` 管控常驻协程与优雅退出。

---

## 3. 三大可插拔契约与本机 CLI 映射

### 3.1 `cliexec` 子进程安全执行底座
所有本地 CLI 调用统一收口到 `internal/cliexec`：
1. **禁 Shell 解释**：统一用 `exec.CommandContext(ctx, bin, args...)` 参数切片，彻底杜绝命令注入；
2. **动态多行文本全走 `stdin`**：回复草稿、工单描述、追加评论、文档正文一律通过 `StdinPipe` 喂入，避免引号、换行、反引号及超长参数异常；
3. **优雅退订保护**：常驻流进程（`dws event`、`lark-cli event`）开启独立进程组 `Setpgid: true`；停止时先发 `SIGTERM` 等待最多 `5s`（**实测 `dws event` 若被 `SIGKILL` 强杀会跳过退订，泄漏服务端个人订阅**），超时才兜底 `SIGKILL`；
4. **硬超时与目录隔离**：查询/健康检查默认超时 `15s`，建单/回发/文档发布/下载默认 `30s`；附件统一下载至 `~/.im-copilot/attachments/<task_id>/`。

---

### 3.2 L1 渠道插槽契约（`internal/channel`）

```go
package channel

type DeliveryStatus string

const (
    DeliveryConfirmed DeliveryStatus = "confirmed" // 明确成功 → SENT，写入 outbound_echoes
    DeliveryRejected  DeliveryStatus = "rejected"  // 发送前报错或明确拒绝 → SEND_FAILED（可安全重试）
    DeliveryUnknown   DeliveryStatus = "unknown"   // 超时或回执 unknown → SEND_UNKNOWN（严禁自动重发）
)

type SendParams struct {
    ChatID           string
    ReplyToMessageID string
    ThreadID         string
    Text             string
    Approval         model.ApprovalRecord // 必须满足 sha256(Text) == Approval.TextSha256
}

type SendResult struct {
    Status    DeliveryStatus
    MessageID string
    SentAtMs  int64
    ErrReason string
}

type Adapter interface {
    AdapterType() string // "dingtalk-dws" | "feishu-lark-cli"
    ChannelID() string   // routing.yaml 实例 ID，如 "dingtalk_main"
    SelfUserID(ctx context.Context) (string, error)

    SubscribeEvents(ctx context.Context, out chan<- model.IMEvent) error
    FetchContext(ctx context.Context, p FetchContextParams) ([]model.ContextMessage, error)
    ListMentionsSince(ctx context.Context, chatID string, sinceMs int64) ([]model.IMEvent, error)
    SendMessage(ctx context.Context, p SendParams) SendResult
    Health(ctx context.Context) model.HealthStatus
}
```

#### 钉钉 `dws v1.0.73` 与飞书 `lark-cli v1.0.98` 实测命令映射

> **飞书事件 Schema 实测校准**：`lark-cli event consume im.message.receive_v1` 输出的是**顶层已扁平化 JSON**（`mentions[].id` 直接为 `"ou_xxx"` 字符串，`chat_id`、`thread_id`、`sender_id`、`content`、`create_time` 均在顶层，而非原始 Webhook 的 `.event.message.*`）。统一在 Go 层按真实 Schema 过滤，不在 CLI 拼 `--jq`。

| 契约动作 | 钉钉 `dingtalk-dws`（`dws v1.0.73`） | 飞书 `feishu-lark-cli`（`lark-cli v1.0.98`） |
| :--- | :--- | :--- |
| **本人身份识别** | `dws auth status -f json` → 取 `user_id` | 读配置 `self_open_id`；未配时调 `lark-cli auth status` 取 `identities.user.openId` |
| **实时监听** | `dws event +listen-im --kind at-me`（底层 `user_im_message_receive_at`，默认 `--flatten -f ndjson`；等待 stderr `[event] ready`；毫秒时间取 `event_time`） | `lark-cli event consume im.message.receive_v1 --as bot`（Go 层校验 `chat_type == "group"`、`mentions[].id` 含本人、`sender_id != 本人`） |
| **群名缓存** | `dws chat +conversation-info --group <conv_id> -f json`（SQLite 缓存 24h） | `lark-cli im chats get --chat-id <chat_id> --as user`（SQLite 缓存 24h） |
| **话题与附件** | **命中白名单后**调 `dws chat +messages-mget --msg-ids <msg_id> --no-reactions [--download-resources --output-dir <dir>] -f json` 补齐 `threadId` 与附件 | 事件自带 `thread_id` 与 `reply_to`；含媒体资源时调 `lark-cli im +messages-resources-download` |
| **前文拉取** | 普通群：`dws chat +chat-messages --group <conv_id> --time <RFC3339> --direction older --limit 10 -f json`<br>话题：`dws chat +thread-replies --group <conv_id> --thread-id <tid> --limit 10 -f json` | 普通群：`lark-cli im +chat-messages-list --chat-id <cid> --end <ISO8601> --order desc --page-size 10 --no-reactions --as user`<br>话题：`lark-cli im +threads-messages-list --thread <tid> --order desc --page-size 10 --no-reactions --as user` |
| **追问补拉** | `dws chat +chat-messages --group <conv_id> --start <RFC3339> --end <RFC3339> --order asc --sender <open_dingtalk_id> -f json` | `lark-cli im +chat-messages-list --chat-id <cid> --start <ISO8601> --end <ISO8601> --order asc --no-reactions --as user`（Go 层过滤同 `sender_id`） |
| **断点补拉** | `dws chat +at-me --group <conv_id> --days 1 --page-all -f json`（过滤 `>= sinceMs`） | `lark-cli im +chat-messages-list --chat-id <cid> --start <ISO8601> --order asc --page-all --no-reactions --as user`（过滤 `@本人`） |
| **审批回发** | `dws chat +messages-reply --message-id <msg_id> --body-stdin --content - --as user --uuid <draft_id> --wait-delivery --ai-tag=<bool> --yes -f json`（话题加 `--reply-in-thread`） | `lark-cli im +messages-reply --message-id <msg_id> --text - --idempotency-key <draft_id> --as user`（话题加 `--reply-in-thread`） |
| **健康检查** | `dws auth status -f json` + `dws event status -f json` | `lark-cli auth status`（校验 `identities.bot.available && identities.user.available`；`needs_refresh` 属正常自动续期态） |

---

### 3.3 L3 专家执行插槽契约（`internal/executor`）

```go
package executor

type TaskState string

const (
    StateRunning   TaskState = "running"
    StateCompleted TaskState = "completed"
    StateFailed    TaskState = "failed"
    StateCancelled TaskState = "cancelled"
)

type TaskStatus struct {
    State       TaskState                 `json:"state"`
    Summary     string                    `json:"summary"`      // 最终结论摘要
    RootCause   string                    `json:"root_cause"`   // 根因定位（咨询类可空）
    Steps       []model.InvestigationStep `json:"steps"`        // 结构化排查过程步骤与证据
    Limitations string                    `json:"limitations"`  // 排查边界/局限说明
    References  []model.ReferenceItem     `json:"references"`   // 参考资料标题与链接
    NativeURL   string                    `json:"native_url"`   // 下游原生页面 URL（无则为空）
    UpdatedAtMs int64                     `json:"updated_at_ms"`
}

type Plugin interface {
    AdapterType() string // "multica-mcp" | "multica-cli" | "orca-cli"
    ExecutorID() string  // routing.yaml 实例 ID，如 "multica_internal"

    SearchTasks(ctx context.Context, p SearchParams) ([]CandidateTask, error)
    CreateTask(ctx context.Context, p CreateParams) (CreatedTask, error)
    AppendToTask(ctx context.Context, p AppendParams) error
    GetTaskStatus(ctx context.Context, externalTaskID string) (TaskStatus, error)
    Health(ctx context.Context) model.HealthStatus
}
```

#### L3 双后端 CLI 映射（`multica v0.15.0` 首批默认 + `orca v1.4.314` 扩展兼容）

> 注：`multica v0.15.0` 虽提供 `multica mcp`，但因调用方是 Go 确定性代码而非自主 Coding Agent，直接调无状态 `multica issue ... --output json` 更轻量、无长连接断流重握手问题；配置中写 `multica-mcp` 或 `multica-cli` 均兼容映射到同一实现。

| 接口方法 | 私有化 Multica（`multica v0.15.0`，首批接入） | 本地/配对 Orca（`orca v1.4.314`，同契约扩展） |
| :--- | :--- | :--- |
| `SearchTasks` | 本地 SQLite 近 24h 同群记录 + `multica issue search "<kw>" --limit 5 --output json --profile <p>`，并用 `issue metadata get <id> --key im_copilot_chat` 强校验同群防串单 | 查本地 SQLite 近 24h 同群记录 + `orca orchestration worker-list --json` 过滤活跃 `dispatch_id` |
| `CreateTask` | `multica issue create --title "<摘要>" --description-stdin --assignee "<agent>" [--attachment <f> --allow-external-file] --output json --profile <p>`，随后 `issue metadata set <id> --key im_copilot_chat --value "<ch>:<chat>"` | `orca orchestration worker-start --worktree <ws> --agent <agent> --prompt "<描述>" --json` → 返回 `dispatch:<dispatch_id>`（`NativeURL` 为空） |
| `AppendToTask` | `multica issue comment add <id> --content-stdin --idempotency-key <key> --steer-active --output json --profile <p>`（`--steer-active` 实时注入在途轮次） | `orca orchestration send --to dispatch:<id> --subject "<追问>" --body "<内容>"`（在途可 steer，已完结可原地唤醒续接） |
| `GetTaskStatus` | `issue runs <id>` + `issue get <id>` 判状态；完成后调 `issue run-messages <run_id> --output json` 提炼排查步骤 `Steps[]`，调 `issue comment list <id> --compact --output json` 取结论 | `orca orchestration worker-show --dispatch <id> --json` 判状态；完成后调 `orca orchestration worker-read --dispatch <id> --source transcript --json` 提炼 `Steps[]` 与结论 |
| `Health` | `GET ${server_url}/health` + `multica auth status --profile <p>` | `orca status --json`（校验 `result.app.running == true`） |

---

### 3.4 S1 过程文档输出插槽（`internal/sink`，可选）与标准报告内容定义

将「谁做排查（L3）」与「排查过程输出到哪（S1）」彻底解耦：
* **未接入任何 S1 插件（默认）**：内置 `NoopSink` 生效，**排查过程停留在原地**（完整保存在本地 SQLite `tasks.l3_steps_json` 并在 L4 审视台左侧时间线展示，不创建外部文档）。
* **接入 S1 插件后**：可按路由或按单**可选是否将排查过程输出成在线文档**（Google 云盘、飞书云文档、腾讯云文档、石墨文档、钉钉文档等），并将生成的文档链接附入回复草稿。

#### （1）`ReportSink` Go 接口契约

```go
package sink

type ReportSink interface {
    AdapterType() string // "feishu-doc" | "gdrive" | "tencent-doc" | "shimo-doc" | "dingtalk-doc"
    SinkID() string      // routing.yaml 实例 ID，如 "feishu_doc_support"

    // Publish 创建新文档，或在 ExistingDocID 非空时原地更新已有文档（同一任务追问重跑场景）
    Publish(ctx context.Context, req PublishRequest) (PublishResult, error)
    Health(ctx context.Context) model.HealthStatus
}

type PublishRequest struct {
    ExistingDocID string                    `json:"existing_doc_id,omitempty"`
    TargetFolder  string                    `json:"target_folder,omitempty"`
    Report        model.InvestigationReport `json:"report"`
}

type PublishResult struct {
    DocID string `json:"doc_id"`
    URL   string `json:"url"`
    Title string `json:"title"`
}
```

#### （2）标准化排查过程报告内容模型（`model.InvestigationReport`）

Core 的 `internal/report` 包负责将任务上下文与 L3 返回数据按当前路由 `sanitize_profile` 处理后，封装成统一契约。**同时提供结构化字段与预渲染好的标准 GFM Markdown 全文（`RenderedMarkdown`）**——支持导入 Markdown 的文档/云盘插件直接写 `RenderedMarkdown`，需要原生块 API 的插件读结构化字段，Core 与 L3 均零感知目标平台格式：

```go
package model

type InvestigationStep struct {
    StepNo  int    `json:"step_no"`          // 1, 2, 3...
    Action  string `json:"action"`           // 排查动作，如 "检索上传网关 507 错误日志"
    Source  string `json:"source,omitempty"` // 工具/数据源标识，如 "gateway-log" / "storage-quota"
    Finding string `json:"finding"`          // 观察到的客观证据摘要（已脱敏）
    Status  string `json:"status,omitempty"` // "anomaly"（发现异常）| "ok"（正常排除）| "info"
}

type ReferenceItem struct {
    Title string `json:"title"`
    URL   string `json:"url"`
}

type InvestigationReport struct {
    ReportID        string `json:"report_id"`        // 绑定 task_id，用作幂等键
    Title           string `json:"title"`            // "[排查记录] <问题摘要> (<YYYY-MM-DD>)"
    GeneratedAtMs   int64  `json:"generated_at"`
    SanitizeProfile string `json:"sanitize_profile"` // "strict" | "engineering"

    // 0. 溯源头信息（不含底层敏感 chat_id/open_id）
    Meta struct {
        ChannelID    string `json:"channel_id"`
        ChatName     string `json:"chat_name"`
        AskerName    string `json:"asker_name"`
        AskedAtMs    int64  `json:"asked_at"`
        ExecutorID   string `json:"executor_id"`
        AgentName    string `json:"agent_name"`
        NativeTaskID string `json:"native_task_id,omitempty"`
        DurationSec  int64  `json:"duration_sec"`
    } `json:"meta"`

    // 1. 问题现象与上下文
    Problem struct {
        Summary          string `json:"summary"`
        OriginalQuestion string `json:"original_question"`
        ContextExcerpt   string `json:"context_excerpt,omitempty"`
    } `json:"problem"`

    // 2. 有序排查过程与关键证据
    Process struct {
        Steps []InvestigationStep `json:"steps"`
    } `json:"process"`

    // 3. 根因分析与结论建议
    Resolution struct {
        RootCause   string `json:"root_cause,omitempty"`
        Conclusion  string `json:"conclusion"`
        Limitations string `json:"limitations,omitempty"`
    } `json:"resolution"`

    // 4. 参考资料与附件
    References  []ReferenceItem `json:"references,omitempty"`
    Attachments []Attachment    `json:"attachments,omitempty"`

    // 5. Core 按标准模板预渲染好的 GFM Markdown 全文
    RenderedMarkdown string `json:"rendered_markdown"`
}
```

**`RenderedMarkdown` 统一渲染模板**：
```markdown
# [排查记录] {{.Problem.Summary}} ({{formatDate .GeneratedAtMs}})

> **来源群聊**：{{.Meta.ChatName}} ｜ **提问人**：{{.Meta.AskerName}} ｜ **排查专家**：{{.Meta.AgentName}}（耗时 {{.Meta.DurationSec}}s）

## 一、问题现象与上下文
- **核心诉求**：{{.Problem.Summary}}
- **原始提问**：{{.Problem.OriginalQuestion}}
{{- if .Problem.ContextExcerpt}}
- **背景摘录**：{{.Problem.ContextExcerpt}}
{{- end}}

## 二、排查过程与关键证据
{{- range .Process.Steps}}
{{.StepNo}}. **[{{statusLabel .Status}}] {{.Action}}**{{if .Source}}（`{{.Source}}`）{{end}}
   - 发现与依据：{{.Finding}}
{{- end}}

## 三、根因与处理结论
{{- if .Resolution.RootCause}}
- **根因定位**：{{.Resolution.RootCause}}
{{- end}}
- **结论与建议**：{{.Resolution.Conclusion}}
{{- if .Resolution.Limitations}}
- **排查边界说明**：{{.Resolution.Limitations}}
{{- end}}

{{- if .References}}
## 四、参考资料
{{- range .References}}
- [{{.Title}}]({{.URL}})
{{- end}}
{{- end}}
```

#### （3）常见目标平台 `ReportSink` 适配实现参考

| 插件 `adapter` | 目标平台 | 实现机制（全部消费同一份 `InvestigationReport`） |
| :--- | :--- | :--- |
| *(未配置)* | **默认停留在原地** | `NoopSink`：不发外部请求，过程仅保留在下游与本地 SQLite / L4 审视台 |
| `feishu-doc` | 飞书云文档 | 调用本机 `lark-cli docs +create` / `+update` 写入 `RenderedMarkdown` 至指定 `folder_token` |
| `dingtalk-doc` | 钉钉文档 | 调用本机 `dws doc create` / `dws doc update` 写入 `RenderedMarkdown` |
| `gdrive` | Google 云盘 | 调 Google Drive REST API / CLI 上传 `RenderedMarkdown`（支持 `mimeType: application/vnd.google-apps.document` 自动转在线 Google Doc）至指定 `folder_id` |
| `shimo-doc` | 石墨文档 | 调石墨开放平台导入/创建文档 API 写入 `RenderedMarkdown` 至指定空间文件夹 |
| `tencent-doc` | 腾讯云文档 | 调腾讯文档开放 API 导入 Markdown / 创建在线文档并返回分享链接 |

---

## 4. 声明式配置契约（`routing.yaml`）与启动校验

```yaml
version: "1.2"

defaults:
  debounce_window_sec: 12
  debounce_max_wait_sec: 30
  context_before_limit: 10
  fast_task_timeout_sec: 45
  fast_poll_interval_sec: 3
  slow_poll_interval_sec: 300
  slow_track_max_hours: 24
  draft_expire_hours: 8
  triage_min_confidence: 0.7
  unmatched_intent: "manual"
  sanitize_profile: "strict"
  interim_with_task_url: true
  report_output:
    mode: "none"                     # 全局默认停留在原地：none | optional | auto

# 1. L1 渠道实例（key 即 channel_id）
channels:
  dingtalk_main:
    adapter: "dingtalk-dws"
    enabled: true
    config:
      ai_tag: "true"
  feishu_main:
    adapter: "feishu-lark-cli"
    enabled: true
    config:
      self_open_id: "${FEISHU_MY_OPEN_ID}"

# 2. L3 专家执行实例（key 即 executor_id）
executors:
  multica_internal:
    adapter: "multica-mcp"           # 兼容 multica-mcp / multica-cli
    config:
      profile: "internal"
      app_url: "https://app.multica.internal"
      server_url: "https://api.multica.internal"
  # orca_local:
  #   adapter: "orca-cli"
  #   config:
  #     worktree: "support-workspace"

# 3. S1 排查过程文档输出实例（可选；不配则全局无外部文档输出，默认停留在原地）
report_sinks:
  feishu_doc_support:
    adapter: "feishu-doc"
    enabled: true
    config:
      folder_token: "${FEISHU_REPORT_FOLDER}"
  # gdrive_support:
  #   adapter: "gdrive"
  #   enabled: true
  #   config:
  #     folder_id: "${GDRIVE_REPORT_FOLDER}"
  # shimo_support:
  #   adapter: "shimo-doc"
  #   enabled: true
  #   config:
  #     folder_guid: "${SHIMO_REPORT_FOLDER}"

# 4. 脱敏策略（warn 高亮 + 发送前二次确认，不硬锁死人工拍板）
sanitize_profiles:
  strict:
    warn: [private_ip, secret, sql, stack_trace, internal_hostname, db_table]
    allow_hosts: ["app.multica.internal"]
  engineering:
    warn: [private_ip, secret]

# 5. 路由规则（白名单 = 所有路由中出现的 channel + chat_id 集合）
routes:
  - name: "客服技术支持群-全量路由"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_support_001" }
        - { channel: "feishu_main",   chat_id: "oc_feishu_support_002" }
    sanitize_profile: "strict"
    interim_with_task_url: false
    report_output:
      mode: "optional"               # 审视台显示【生成过程文档并附链接】按钮，按需一键输出
      sink: "feishu_doc_support"     # 默认选中的目标文档插件（审视台下拉也可临时切到其他已启用 sink）
    intent_dispatch:
      - intent: "doc_consult"
        executor: "multica_internal"
        target_agent: "shimo-expert"
        mode: "fast"
      - intent: "incident_debug"
        executor: "multica_internal"
        target_agent: "oncall-investigator"
        mode: "slow"
        report_output:               # 意图级可覆盖路由级策略：复杂故障自动生成过程文档
          mode: "auto"
          sink: "feishu_doc_support"
      - intent: "data_query"
        executor: "multica_internal"
        target_agent: "data-analyst"
        mode: "slow"

  - name: "后端研发群-仅技术与故障"
    match:
      chats:
        - { channel: "feishu_main", chat_id: "oc_feishu_backend_009" }
    sanitize_profile: "engineering"
    interim_with_task_url: true
    report_output:
      mode: "none"                   # 研发群默认停留在原地（直接看 Multica 原单或审视台按需手动生成）
    intent_dispatch:
      - intent: "incident_debug"
        executor: "multica_internal"
        target_agent: "oncall-investigator"
        mode: "slow"
      - intent: "doc_consult"
        executor: "multica_internal"
        target_agent: "shimo-expert"
        mode: "fast"
```

**启动 Fail-Fast 强校验清单**（任一不满足直接拒绝启动并打印精确错误位置）：
1. 若旧配置文件残留 `send_policy` 且值不为 `"approval"` → 拒绝启动；
2. HTTP `--listen` 地址解析后若不是 `127.0.0.1` / `::1` / `localhost` → 拒绝启动；
3. 路由引用的 `channel`、`executor`、`sanitize_profile` 必须均已注册；
4. 当 `report_output.mode` 为 `"auto"` 时，必须指定一个已注册且 `enabled: true` 的 `sink`；当 `mode` 为 `"optional"` 且指定了默认 `sink` 时，该 `sink` 必须已注册；
5. 同一 `(channel, chat_id)` 组合不得重复出现在多条路由中；
6. `intent` 必须属于 `doc_consult | incident_debug | data_query | other` 枚举，`mode` 必须属于 `fast | slow`。

---

## 5. 存储模型与事务一致性（SQLite WAL）

数据库文件位于 `~/.im-copilot/state.db`。开启 `WAL`、`synchronous=NORMAL`、`busy_timeout=5000`、`foreign_keys=ON`，Go 层设置 `db.SetMaxOpenConns(1)` 单写连接串行化，彻底消除并发 `SQLITE_BUSY`。

### 5.1 核心表结构（6 张表）

```sql
-- 1. 任务主表：一次聚合后的提问 = 1 条 Task
CREATE TABLE IF NOT EXISTS tasks (
    id                  TEXT PRIMARY KEY,              -- "tsk_..."
    channel_id          TEXT NOT NULL,
    chat_id             TEXT NOT NULL,
    chat_name           TEXT NOT NULL DEFAULT '',
    thread_id           TEXT NOT NULL DEFAULT '',      -- 无话题存 ''
    sender_id           TEXT NOT NULL,
    sender_name         TEXT NOT NULL DEFAULT '',
    anchor_message_id   TEXT NOT NULL,                 -- 首条触发消息 ID（回发引用锚点）
    route_name          TEXT NOT NULL DEFAULT '',

    -- AGGREGATING | TRIAGING | FILTERED | AUTO_IGNORED | MANUAL
    -- | DISPATCHING | RUNNING | TRACKING | RESOLVED | FAILED | CLOSED
    state               TEXT NOT NULL,

    debounce_first_ms   INTEGER NOT NULL,
    debounce_expire_ms  INTEGER NOT NULL,

    aggregated_text     TEXT NOT NULL DEFAULT '',
    context_json        TEXT NOT NULL DEFAULT '[]',
    attachments_json    TEXT NOT NULL DEFAULT '[]',
    intent              TEXT NOT NULL DEFAULT '',
    intent_confidence   REAL NOT NULL DEFAULT 0,
    summary             TEXT NOT NULL DEFAULT '',
    keywords_json       TEXT NOT NULL DEFAULT '[]',

    -- L3 派单与排查过程原件（停留原地时直接由审视台读取）
    executor_id         TEXT NOT NULL DEFAULT '',
    target_agent        TEXT NOT NULL DEFAULT '',
    dispatch_mode       TEXT NOT NULL DEFAULT '',      -- "fast" | "slow"
    dedup_decision      TEXT NOT NULL DEFAULT '',      -- "create" | "append" | "manual_recreated"
    external_task_id    TEXT NOT NULL DEFAULT '',
    external_task_url   TEXT NOT NULL DEFAULT '',
    l3_summary          TEXT NOT NULL DEFAULT '',
    l3_root_cause       TEXT NOT NULL DEFAULT '',
    l3_steps_json       TEXT NOT NULL DEFAULT '[]',    -- []InvestigationStep
    l3_limitations      TEXT NOT NULL DEFAULT '',
    l3_references_json  TEXT NOT NULL DEFAULT '[]',

    -- S1 可选过程文档输出状态（未输出时为空串，表示停留在原地）
    report_mode         TEXT NOT NULL DEFAULT 'none',  -- "none" | "optional" | "auto"
    report_sink_id      TEXT NOT NULL DEFAULT '',
    report_doc_id       TEXT NOT NULL DEFAULT '',      -- 追问更新时用于原地更新同一文档
    report_url          TEXT NOT NULL DEFAULT '',
    report_sink_error   TEXT NOT NULL DEFAULT '',

    next_poll_at_ms     INTEGER NOT NULL DEFAULT 0,
    track_deadline_ms   INTEGER NOT NULL DEFAULT 0,
    last_error          TEXT NOT NULL DEFAULT '',
    created_at_ms       INTEGER NOT NULL,
    updated_at_ms       INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_tasks_aggregating
    ON tasks(channel_id, chat_id, thread_id, sender_id) WHERE state = 'AGGREGATING';
CREATE INDEX IF NOT EXISTS idx_tasks_tracking
    ON tasks(next_poll_at_ms) WHERE state = 'TRACKING';
CREATE INDEX IF NOT EXISTS idx_tasks_chat_recent
    ON tasks(channel_id, chat_id, created_at_ms DESC);

-- 2. 原始事件幂等表
CREATE TABLE IF NOT EXISTS task_events (
    idempotency_key     TEXT PRIMARY KEY,              -- "${channel_id}:${chat_id}:${message_id}"
    task_id             TEXT,
    channel_id          TEXT NOT NULL,
    chat_id             TEXT NOT NULL,
    message_id          TEXT NOT NULL,
    raw_event_json      TEXT NOT NULL,
    filter_outcome      TEXT NOT NULL,                 -- "accepted" | "filtered_non_whitelist" | "filtered_self"
    received_at_ms      INTEGER NOT NULL,
    created_at_ms       INTEGER NOT NULL
);

-- 3. 草稿表：1 个 Task 可产生多份草稿（interim / final / failure / manual）
CREATE TABLE IF NOT EXISTS drafts (
    id                  TEXT PRIMARY KEY,              -- "drf_..."，兼作 CLI 回发幂等键
    task_id             TEXT NOT NULL REFERENCES tasks(id),
    kind                TEXT NOT NULL,
    -- PENDING_REVIEW | SENDING | SENT | SEND_FAILED | SEND_UNKNOWN
    -- | COPIED | DISMISSED | SUPERSEDED | EXPIRED
    state               TEXT NOT NULL,

    generated_text      TEXT NOT NULL DEFAULT '',      -- 初始生成草稿（计算编辑距离基准）
    current_text        TEXT NOT NULL DEFAULT '',      -- 当前编辑框文本
    sanitize_profile    TEXT NOT NULL DEFAULT 'strict',
    sanitize_hits_json  TEXT NOT NULL DEFAULT '[]',

    edited              INTEGER NOT NULL DEFAULT 0,
    edit_distance       INTEGER NOT NULL DEFAULT 0,
    dismiss_reason      TEXT NOT NULL DEFAULT '',
    approval_sha256     TEXT NOT NULL DEFAULT '',
    approved_at_ms      INTEGER NOT NULL DEFAULT 0,
    sent_message_id     TEXT NOT NULL DEFAULT '',
    sent_at_ms          INTEGER NOT NULL DEFAULT 0,
    send_error          TEXT NOT NULL DEFAULT '',

    expires_at_ms       INTEGER NOT NULL,
    created_at_ms       INTEGER NOT NULL,
    updated_at_ms       INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_drafts_state_created ON drafts(state, created_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_drafts_task ON drafts(task_id);

-- 4. 渠道断点与健康状态表
CREATE TABLE IF NOT EXISTS channel_checkpoints (
    channel_id          TEXT PRIMARY KEY,
    last_event_at_ms    INTEGER NOT NULL DEFAULT 0,
    health_ok           INTEGER NOT NULL DEFAULT 1,
    health_reason       TEXT NOT NULL DEFAULT '',
    updated_at_ms       INTEGER NOT NULL
);

-- 5. 出站回显过滤表（TTL 24h）
CREATE TABLE IF NOT EXISTS outbound_echoes (
    channel_id          TEXT NOT NULL,
    message_id          TEXT NOT NULL,
    created_at_ms       INTEGER NOT NULL,
    PRIMARY KEY (channel_id, message_id)
);

-- 6. 群名本地缓存表（TTL 24h）
CREATE TABLE IF NOT EXISTS chat_names (
    channel_id          TEXT NOT NULL,
    chat_id             TEXT NOT NULL,
    chat_name           TEXT NOT NULL,
    updated_at_ms       INTEGER NOT NULL,
    PRIMARY KEY (channel_id, chat_id)
);
```

### 5.2 三大跨表原子事务边界
1. **入站幂等与防抖合并事务**：`INSERT task_events ON CONFLICT DO NOTHING` + 更新 `channel_checkpoints.last_event_at_ms` + 新建/顺延 `AGGREGATING` Task 在单事务内提交，杜绝「记了幂等键但丢了任务」。
2. **结论草稿替换未审过渡草稿事务**：落库 `final` 草稿 + 将同 `task_id` 下仍为 `PENDING_REVIEW` 的 `interim` 草稿置为 `SUPERSEDED` + 更新 `tasks.state = 'RESOLVED'` 在单事务内提交（已 `SENT` 的 `interim` 不受影响）。
3. **草稿完结自动关单事务**：草稿更新为 `SENT / COPIED / DISMISSED` 时，同事务内若该 Task 已处终态（`RESOLVED / FAILED / MANUAL`）且无其他未决草稿，自动推进 `tasks.state = 'CLOSED'`。

---

## 6. 核心编排引擎、端到端时序与异常恢复

### 6.1 端到端核心时序图

```mermaid
sequenceDiagram
    autonumber
    participant IM as L1 渠道插件 (钉钉/飞书)
    participant ENG as Core 编排引擎 + SQLite
    participant LLM as 无工具 LLM
    participant L3 as L3 专家插件 (Multica/Orca)
    participant S1 as S1 过程文档插件 (可选)
    participant UI as L4 本地审视台 (本人)

    IM->>ENG: 推送 @我 事件 (IMEvent)
    ENG->>ENG: 幂等去重 + 白名单/回显过滤 + 12s(上限30s)滑动防抖
    ENG->>IM: 窗口关闭：FetchContext(前10条 + 窗口内同人未@追问)
    ENG->>LLM: 1. Triage(上下文 + 聚合问题)
    LLM-->>ENG: {intent, confidence, summary, keywords}

    alt 闲聊 (no_action)
        ENG->>ENG: 记 AUTO_IGNORED（「已过滤」页可随时捞回）
    else 未配置意图 / 低置信度
        ENG->>UI: 生成 manual 草稿 + macOS 通知
    else 命中路由意图
        ENG->>L3: SearchTasks(同群近24h候选)
        ENG->>LLM: 2. Dedup(是否同一在途问题)
        ENG->>L3: CreateTask 或 AppendToTask(--steer-active)

        alt mode=fast 且 45s 内完成
            L3-->>ENG: {completed, steps[], root_cause, summary}
        else mode=slow 或快任务满 45s 超时
            ENG->>LLM: 3a. Rewrite(interim 过渡草稿)
            ENG->>UI: 推送 interim 草稿待审，任务转 TRACKING (每5m轮询)
            UI->>ENG: (可选) 点击【发送】先回群安抚
            ENG->>IM: SendMessage(ApprovalRecord)
            loop 每 5 分钟持久化轮询 (重启不丢)
                ENG->>L3: GetTaskStatus
            end
            L3-->>ENG: {completed, steps[], root_cause, summary}
        end

        opt report_output.mode == "auto" 且已配 S1 插件
            ENG->>S1: Publish(标准化脱敏 InvestigationReport)
            S1-->>ENG: {doc_id, report_url} (若失败则降级为空，不阻塞)
        end

        ENG->>LLM: 3b. Rewrite(final 结论草稿 + 可选 report_url)
        ENG->>ENG: 正则/熵脱敏扫描 + 事务落库(自动 SUPERSEDED 未审 interim)
        ENG->>UI: 推送 final 草稿 + 左侧展示 steps[] 排查过程 + macOS 通知

        opt report_output.mode == "optional" 且本人在审视台点【输出过程文档】
            UI->>ENG: POST /api/tasks/:id/publish-report
            ENG->>S1: Publish(InvestigationReport)
            S1-->>UI: 返回 url 并自动追加至草稿末尾
        end

        UI->>ENG: 本人审阅/修改后点【发送】
        ENG->>IM: SendMessage(含最终文本 SHA-256 的 ApprovalRecord)
        IM-->>ENG: Confirmed (记 outbound_echoes) / Rejected / Unknown
    end
```

### 6.2 常驻协程拓扑（6 类轻量 Goroutine）
1. **Stream Listeners（每启用渠道 1 个）**：守护长连接 CLI 子进程，异常断流按 `1s → 2s → 4s … (上限 60s)` 指数退避重连，重连 `[event] ready` 后自动触发一次断点补拉。
2. **Ingestor & Debounce Scheduler（1 个）**：管理滑动防抖定时器，到期原子认领任务送入 Worker 队列。
3. **Orchestrator Worker Pool（固定 4 Worker）**：限制并发上限，防止群消息突发时打爆本机 CLI 进程数或触发大模型限流。
4. **Slow Tracker & Draft Reaper（1 个，每 30s Tick）**：轮询到期的 `TRACKING` 慢任务、将超 8h 未处理的草稿标为 `EXPIRED`、清理超 24h 的 `outbound_echoes`。
5. **Health Inspector（1 个，每 10m Tick）**：探测所有已启用 L1 / L3 / S1 插件健康度；渠道从 `DEGRADED` 恢复为健康时自动触发断点补拉。
6. **HTTP + SSE Server（1 个）**：承载 `127.0.0.1:18890` 本地审视台。

### 6.3 时间窗口起止精确定义

| 时间参数 | 默认值 | 精确起止边界 |
| :--- | :--- | :--- |
| **滑动防抖窗口** | `12s`（上限 `30s`） | 首条 `@我` 记 `t0`，到期 `t0 + 12s`；同群同话题同发送人新 `@我` 顺延至 `min(now + 12s, t0 + 30s)`。 |
| **追问补拉区间** | `[t0, t_close]` | 窗口在 `t_close` 关闭时，拉取 `[t0, t_close]` 内同一发送人未带 `@` 的补充发言并入聚合问题。 |
| **快任务 45s 计时** | `45s`（`3s` 轮询） | **严格从 L3 `CreateTask / AppendToTask` 成功返回起算**（不含前序防抖与 Triage 耗时）。 |
| **慢任务追踪周期** | 每 `5m`，上限 `24h` | 不论 `interim` 草稿是否发送，均持续追踪至 `completed / failed / 满 24h / 手动停止追踪`。 |
| **断点补拉回溯窗** | `[last_event_at - 60s, now]` | 重启或断流恢复时触发，重叠 `60s` 靠 `idempotency_key` 去重；最多回溯 `24h`（全新首次启动不回溯）。 |
| **草稿过期归档** | `8h` | 超过 8h 未审自动转 `EXPIRED`（可在历史记录中重新点开发送）。 |

### 6.4 异常与降级矩阵

| 异常 / 边界场景 | 确定性兜底行为 |
| :--- | :--- |
| **非白名单群 / 本人发言 / 自发回显** | 在查话题、下附件、调 LLM 之前前置拦截（`FILTERED` 或丢弃），零额外开销。 |
| **LLM 超时或输出非法 JSON** | 自动附错误提示重试 1 次；仍失败降级为 `intent="other"` → 产出 `MANUAL` 草稿提醒本人（绝不静默吞消息）。 |
| **意图未配置路由 / 置信度 `< 0.7`** | 不派 L3 工单，产出 `MANUAL` 草稿供本人在审视台直接手写回复或忽略。 |
| **查重检索失败 / 拿不准是否同一问题** | 一律走 `CreateTask` 新建（**宁可重单，绝不串单**）；审视台亦支持一键【改为新建工单】。 |
| **L3 不可达 / 建单失败** | 仅对 `Retryable=true` 错误做 3 次指数退避（`1s, 2s, 4s`）；仍失败置 `FAILED`，出 `failure` 草稿并弹健康告警。 |
| **S1 过程文档插件（`ReportSink`）发布失败** | **绝不阻塞主链路**：记录 `report_sink_error`，`final` 草稿照常进入审视台，过程保留在本地原地并支持一键重试发布。 |
| **慢任务追踪满 24h 未完成** | 任务转 `FAILED`，产出 `failure` 草稿通知本人人工介入。 |
| **回发前报错（参数/未登录/明确拒绝）** | `DeliveryRejected` → `SEND_FAILED`，支持同幂等键安全【重试】或【复制】手发。 |
| **回发超时 / 钉钉回执 `unknown`** | `DeliveryUnknown` → `SEND_UNKNOWN`，**严禁自动重发**；由本人看一眼群消息后点【确认已发出】或【未发出，重试】。 |
| **CLI 登录态过期** | 10m `Health()` 检出后标为 `DEGRADED` 并弹 macOS 原生通知；重新登录后自动补拉断流期间消息。 |

### 6.5 Mac 合盖休眠与崩溃重启自愈序
个人 Mac 休眠唤醒或进程重启时，`engine.Start()` 按序执行：
1. **在途任务恢复**：`AGGREGATING` 重建剩余定时器（已到期立即送 `TRIAGING`）；`TRIAGING / DISPATCHING` 重新入队（已有 `external_task_id` 直接跳入 `TRACKING` 防重单）；`RUNNING` 平滑转入 `TRACKING`；`TRACKING` 按 `next_poll_at_ms <= now` 立即续接轮询。
2. **断点补拉**：长连接流就绪后，对各白名单群执行 `ListMentionsSince(last_event_at - 60s)` 补齐合盖断网期间漏掉的 `@我`。

---

## 7. 无工具 LLM 判定层与双层脱敏扫描

### 7.1 LLM 三个纯函数调用契约
对接标准 `POST ${LLM_BASE_URL}/chat/completions`（标准库 `net/http`，30s 超时，请求体严禁携带 `tools`）：
1. **`Triage(ctx, contextMsgs, aggregatedQuestion)`** → `response_format: json_object`（`temperature: 0.1`），校验返回 `intent ∈ {doc_consult, incident_debug, data_query, no_action, other}`、`confidence ∈ [0,1]`、`summary`、`keywords[]`。
2. **`Dedup(ctx, newProblem, sameChatActiveCandidates)`** → `response_format: json_object`（`temperature: 0.1`），仅在候选为 `running` 且确属同一错误码/同一现象时输出 `append`，其余一律 `create`。
3. **`Rewrite(ctx, draftKind, problem, l3Status, reportURL, taskURL, sanitizeProfile)`** → 纯文本（`temperature: 0.3`），基于 L3 结论改写为第一人称技术同事自然口吻；若 `reportURL` 非空则在末尾附上排查过程文档链接，参考资料一并附上。

### 7.2 确定性脱敏扫描器（`warn` 高亮 + 二次确认）
对「过程报告 `InvestigationReport`」与「回复草稿 `Draft`」共用同一套预编译扫描引擎，返回精确 Rune 区间 `[{rule, match, start, end}]`：
* **6 类检测规则**：`private_ip`（RFC1918 与回环 IP）、`secret`（常见 AK/SK/Token 前缀 + 长度 ≥24 且 Shannon 信息熵 > 4.2 的混合串）、`sql`（`SELECT/INSERT/UPDATE/DELETE` 语句特征）、`stack_trace`（连续多行堆栈特征）、`internal_hostname`（`*.internal / *.corp / *.local`，豁免 `allow_hosts`）、`db_table`（可选配置的敏感表名词典）。
* **交互边界**：命中项在审视台编辑框内实时琥珀色高亮；点击【发送】时若仍有命中且未带 `confirm_warn: true`，返回 `409` 触发前端二次确认弹窗，本人确认后放行，不锁死正常沟通。

---

## 8. L4 本地 Web 审视台、通知与 macOS 托管

### 8.1 `127.0.0.1:18890` HTTP & SSE 接口全表

| 方法与路径 | 用途与边界说明 |
| :--- | :--- |
| `GET /` | 返回 `//go:embed` 内嵌的单页 Web 审视台 |
| `GET /api/events` | **SSE 实时事件流**：推送 `draft_upserted`、`task_upserted`、`health_changed` |
| `GET /api/drafts?state=...` | 查询待审/历史草稿（内联 `Task` 上下文、`l3_steps` 排查步骤、报告状态、脱敏命中区间） |
| `GET /api/tasks/ignored` | 「已过滤」页：查询 `AUTO_IGNORED` 任务列表 |
| `POST /api/tasks/:id/promote` | 误过滤捞回：指定 `intent` 将 `AUTO_IGNORED` 任务送入 `DISPATCHING` |
| `POST /api/tasks/:id/recreate-issue` | 查重纠偏：强制新建独立下游工单，原未发草稿自动置 `SUPERSEDED` |
| `POST /api/tasks/:id/publish-report` | **按需输出过程文档**：指定 `sink_id` 发布/更新该任务的 `InvestigationReport`，返回 `{doc_id, url}` 并可一键插入草稿 |
| `POST /api/tasks/:id/stop-tracking` | 手动终止 `TRACKING` 慢任务轮询，置为 `CLOSED` |
| `POST /api/drafts/:id/preview-sanitize` | 编辑框输入防抖实时计算脱敏高亮区间 |
| `POST /api/drafts/:id/send` | **唯一外发入口**：校验二次确认 → 计算最终文本 SHA-256 构造 `ApprovalRecord` → 调 `engine.SendDraft` |
| `POST /api/drafts/:id/mark-copied` | 前端 `navigator.clipboard.writeText` 成功后上报，置 `COPIED` 并统计编辑距离 |
| `POST /api/drafts/:id/dismiss` | 忽略草稿（必填 `reason`：误判 / 已手动回复 / 无需回复 / 草稿质量差；可选 `stop_tracking`） |
| `POST /api/drafts/:id/resolve-unknown` | `SEND_UNKNOWN` 人工核实后标记 `SENT` 或重置为 `SEND_FAILED` 允许重试 |
| `GET /api/attachments/:task_id/:file` | 安全预览本地下载的群报错截图（强制 `filepath.Base` 防路径穿越） |
| `GET /api/health` | 查询所有 L1 / L3 / S1 插件健康状态、可用 `report_sinks` 列表及最新检查点时间 |

### 8.2 macOS 原生通知、`launchd` 托管与 `doctor` 自检
* **原生系统通知**：通过 `/usr/bin/osascript` 发送 macOS 通知（参数经 `argv` 传递防脚本注入），同一群 60 秒内多条待审合并为 1 条提醒。
* **`im-copilot doctor` 启动前自检**：一键只读核验 `routing.yaml` 校验结果、`dws / lark-cli / multica` 二进制版本与登录态、已启用 `report_sinks` 连通性、LLM 接口连通性。
* **macOS `launchd` 用户级托管模板（`~/Library/LaunchAgents/com.imcopilot.agent.plist`）**：

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>com.imcopilot.agent</string>
    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/im-copilot</string>
        <string>serve</string>
        <string>--config</string><string>/Users/YOUR_USERNAME/.im-copilot/routing.yaml</string>
        <string>--listen</string><string>127.0.0.1:18890</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key><string>/opt/homebrew/bin:/Users/YOUR_USERNAME/.local/bin:/usr/local/bin:/usr/bin:/bin</string>
    </dict>
    <key>KeepAlive</key><true/>
    <key>RunAtLoad</key><true/>
    <key>ExitTimeOut</key><integer>10</integer>
    <key>StandardOutPath</key><string>/Users/YOUR_USERNAME/.im-copilot/logs/stdout.log</string>
    <key>StandardErrorPath</key><string>/Users/YOUR_USERNAME/.im-copilot/logs/stderr.log</string>
</dict>
</plist>
```

---

## 9. 分阶段编码落地路线图

1. **Step 1：微内核底座与数据/报告契约**
   * 实现 `model`、`config`（含 6 项启动 Fail-Fast 强校验单测）、`store`（SQLite 6 张表与 3 大跨表原子事务单测）、`cliexec`、`sanitize`、`report`（`InvestigationReport` 组装与标准 Markdown 渲染单测）。
2. **Step 2：插件实现与编排状态机闭环**
   * 实现 L1 `dingtalk` / `feishu`、L3 `multica`、S1 `noop` + 首个文档插件（如 `feishu-doc` / `dingtalk-doc`）、`llm` 与 `engine`；
   * 用 Fake CLI 测试夹具完整跑通：12s/30s 防抖与追问补拉、45s 快慢降级、慢任务 `SUPERSEDED` 替换、`ReportSink` 可选发布与失败不阻塞降级、`ApprovalRecord` 篡改拒发、`SEND_UNKNOWN` 禁重发、重启恢复与断点补拉。
3. **Step 3：L4 本地审视台与本机真机联调**
   * 实现 `server`（REST + SSE + 内嵌单页审视台，含左侧排查步骤时间线、一键生成过程文档开关、右侧脱敏实时高亮）、`notify` 与 `im-copilot doctor`，在本机真实 CLI 环境下完成端到端验收。
