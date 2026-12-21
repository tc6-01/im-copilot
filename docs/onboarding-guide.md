# 多平台智能技术支持副驾（IM Copilot）项目介绍与接入指南

> **定位**：运行在开发者个人 macOS 本机的轻量级人机协同技术支持副驾（Go 单二进制 + 本地 SQLite + 内嵌 Web 审视台）。  
> **说明**：本文面向使用者的接入步骤；实现细节与权威定义以 [`technical-design.md`](technical-design.md) 为准。  
> **核心价值**：自动承接钉钉 / 飞书群聊里的 `@我` 技术支持消息，聚合追问、派发后台专家排查并提炼过程与结论，**经本人审视确认后以本人身份精准回复原群/原话题**，兼顾响应效率与零误答风险。

---

## 一、背景与核心特性

### 1.1 要解决的三个痛点
1. **高频打断**：在客服支持群、研发群、数据需求群频繁被 `@`，反复切上下文查文档、翻日志、跑查询，打断主线研发。
2. **多端与多后端割裂**：钉钉、飞书的消息格式与监听机制各异；后台又有 Multica、Orca 等不同专家 Agent 系统，缺少统一调度入口。
3. **直接自动回复不可控**：让 AI 静默直接回群存在幻觉误答、内网敏感信息泄露与重复刷屏风险。

### 1.2 核心设计特性
* **微内核 + 三插槽热扩展架构**：Core 只做确定性编排与状态持久化，左侧 **L1（IM 渠道）**、右侧 **L3（专家执行）** 与 **S1（排查过程文档输出）** 均按标准契约解耦。
* **代码确定性编排 + 无工具 LLM**：路由匹配、防抖、轮询、超时降级、外发审批全部由 Go 代码执行；大模型不挂载任何 Tool/MCP/Shell，仅做「意图判定、查重判定、草稿口吻改写、派单前准入校验」四类结构化 / 纯文本推理。
* **派单前准入闸口**：按群 / 意图配置必填要素（版本、复现步骤、报错证据等），缺项时先生成追问提醒、收齐后自动复验再派单，详见 [`admission-gate.md`](admission-gate.md)。
* **快慢任务双草稿闭环**：
  * **快任务（≤ 45s）**：直接产出带结论的 `final` 草稿。
  * **慢任务（或快任务超 45s 自动降级）**：先产出 `interim` 过渡草稿（*“收到，已转后台排查，有结论同步群里”*）供及时安抚；后台持久化每 5 分钟追踪工单，出结论后再推第二份 `final` 草稿（若此时过渡草稿仍未发，自动作废顶掉，避免重复回复）。
* **排查过程透明且可插拔输出**：L3 下游排查的完整步骤轨迹默认保存在本地审视台左侧供核验（**未接文档插件时停留在原地**）；接入 S1 文档插件后，支持按路由或审视台一键将标准化排查报告输出到 **飞书云文档、钉钉文档、Google 云盘、石墨文档、腾讯云文档** 并自动附链接。
* **代码级强制人工审批 + 零凭证托管**：回复草稿没有自动外发配置，必须由本人在本地审视台（`127.0.0.1`）点击【发送】签发 `ApprovalRecord`（校验文本 SHA-256）才能回发（唯一例外：准入规则显式配置 `ask_mode: auto` 时，缺项提醒可自动发群，命中脱敏规则即退回人工确认）；不保存任何钉钉/飞书/Multica OAuth 密钥，直接复用本机 CLI 登录态。

---

## 二、整体架构与消息流转

### 2.1 系统全景图

```text
  [ L1 · 渠道插件 ]                 [ Core · Go 微内核单二进制 ]                 [ L3 · 专家执行插件 ]
┌──────────────────────┐        ┌────────────────────────────────────┐        ┌──────────────────────────┐
│ 钉钉 (dws CLI)        │──事件─▶│ 1. 接入治理与滑动防抖 (12s/30s)      │        │ 自托管 Multica (CLI)      │
│ · 监听个人 at-me 流   │        │    幂等去重 · 白名单 · 自发回显过滤   │──派单─▶│ · doc-expert (查文档)     │
│ · 免添加群机器人      │◀─拉取──│    追问补拉 · Mac休眠断点补拉        │◀─步骤──│ · oncall-investigator    │
│                      │        │ 2. 无工具 LLM 判定器                 │  +结论 │ · data-analyst (跑数据)   │
│ 飞书 (lark-cli)       │        │    意图分类 · 同群查重 · 本人口吻改写 │        ├──────────────────────────┤
│ · Bot 监听群 @我      │        │ 3. 确定性状态机 + SQLite (WAL)      │        │ 扩展：Orca / Dify / 自研  │
│ · User 身份回原话题   │◀─回发──│    45s 快轮询 · 5m 慢追踪 · 重启恢复  │        └──────────────────────────┘
└──────────────────────┘ (需审批)│ 4. 标准化排查报告 & 正则/熵脱敏提示   │
                                │ 5. L4 本地审视台 (127.0.0.1:18890)   │        [ S1 · 过程文档插件(可选) ]
                                └──────────────────┬─────────────────┘        ┌──────────────────────────┐
                                                   │                          │ 未接入：默认停留在原地     │
                                       macOS 通知 / 审视确认 ── 可选发布 ─────▶│ 已接入：飞书 / 钉钉 / 石墨 │
                                                   ▼                          │       Google 云盘 / 腾讯  │
                                             开发者本人                        └──────────────────────────┘
```

### 2.2 模块职责速查

| 模块 | 职责说明 |
| :--- | :--- |
| **L1 渠道插件（`internal/channel`）** | 消费事件流、补拉上下文与未 `@` 追问、断点补拉、校验 `ApprovalRecord` 后以本人身份回发（严格区分 `Confirmed / Rejected / Unknown` 三态回执）。 |
| **Core 引擎与存储（`internal/engine`、`internal/store`）** | 全局唯一状态源（SQLite WAL 7 张表，含准入时间线 `admission_events`）；执行声明式路由、12s/30s 滑动防抖、快慢轮询与崩溃重启恢复。 |
| **L3 专家插件（`internal/executor`）** | 同群 24h 活跃工单查重、建单打标、追问注入（Multica `--steer-active` / Orca `send`）、拉取结构化排查步骤与结论。 |
| **S1 过程文档插件（`internal/sink`，可选）** | 消费统一脱敏后的标准化排查报告 `InvestigationReport`（5 段结构化字段 + 标准 GFM Markdown），按需发布/更新至目标云文档并返回分享链接。 |
| **L4 本地审视台（`internal/server`）** | 内嵌单页 Web UI（仅监听 `127.0.0.1`）：左看上下文与排查步骤时间线、右改草稿并实时高亮脱敏提醒；收件箱按「待补充信息 / 待审视 / 执行中 / 已发送 / 已忽略」分组；任务详情含准入面板（补录、重新校验、确认放行、跳过准入、关闭）、草稿发送 / 复制 / 忽略、【输出过程文档】、【重新建单】、【捞回并派单】、【停止跟踪】；另有「规则与运行状态」页（体检、生效配置、规则试跑）。 |

---

## 三、快速接入指南（macOS）

### 前置依赖与实测版本基线
* **操作系统**：macOS（Apple Silicon / Intel）
* **Go**：`1.26+`（`go.mod` 声明 `go 1.26.0`；仅改前端时另需 Node 18+）
* **本机 CLI 工具**（按实际启用插件安装）：
  * 钉钉：`dws`（实测 `v1.0.73`）
  * 飞书：`lark-cli`（实测 `v1.0.98`）
  * 自托管 Multica：`multica`（实测 `v0.15.0`）
  * （可选扩展）Orca：`orca`（实测 `v1.4.314`）

---

### Step 1：完成各端 CLI 本机登录（一次性操作）

`im-copilot` 零凭证托管，直接复用下列 CLI 的本地登录态：

```bash
# 1. 钉钉 DWS 登录与状态检查
dws auth login
dws auth status -f json

# 2. 飞书 Lark CLI 登录与状态检查（需确保自建应用机器人已加入目标白名单群，且 user 已授权 im:message.send_as_user）
lark-cli auth login
lark-cli auth status

# 3. 自托管 Multica 独立 profile 配置与登录（不覆盖默认 profile）
multica --profile internal config set server_url http://<MULTICA_BACKEND_HOST>:8080
multica --profile internal config set app_url    http://<MULTICA_FRONTEND_HOST>:3000

# 方式 A：浏览器一键授权登录（推荐）
multica --profile internal login
# 方式 B：或在 Multica Web 端生成静态 PAT (mul_...) 后无头登录
# multica --profile internal login --token mul_xxxxxxxx

multica --profile internal auth status
```

---

### Step 2：准备大模型环境变量

支持任意 OpenAI 兼容接口（云端模型或内网 OneAPI / vLLM / Ollama 均可）：

```bash
export LLM_BASE_URL="https://api.openai.com/v1"   # 替换为你的模型网关地址
export LLM_API_KEY="sk-xxxxxxxxxxxxxxxx"
export LLM_MODEL="gpt-4o-mini"                    # 替换为你的模型名
```

---

### Step 3：获取白名单群 ID 并配置 `routing.yaml`

1. **查询目标群 ID 与 Multica 专家 Agent 名称**：
   ```bash
   # 查钉钉群 openConversationId
   dws chat +my-groups -f json

   # 查飞书群 chat_id (oc_xxx)
   lark-cli im +chat-list --as user --format json

   # 查 Multica 工作区可用的 Agent 名称
   multica --profile internal agent list --output json
   ```

2. **复制并编辑配置文件**（以仓库内 `routing.example.yaml` 为准，它还包含准入规则 `admission_rules` 与 Multica 的 `create_status` / `allow_duplicate` 示例；下面是精简版）：
   ```yaml
   version: "1.2"

   defaults:
     debounce_window_sec: 12        # 滑动防抖窗口
     debounce_max_wait_sec: 30      # 防抖最长等待
     fast_task_timeout_sec: 45      # 快任务超时后自动降级慢任务
     slow_poll_interval_sec: 300    # 慢任务每 5 分钟轮询一次
     draft_expire_hours: 8
     triage_min_confidence: 0.7
     sanitize_profile: "strict"
     report_output:
       mode: "none"                 # 全局默认停留在原地（none | optional | auto）

   channels:
     dingtalk_main:
       adapter: "dingtalk-dws"
       enabled: true
       config:
         ai_tag: "true"             # 设为 false 可关闭钉钉“AI 发送”角标
     feishu_main:
       adapter: "feishu-lark-cli"
       enabled: true
       config:
         self_open_id: ""           # 留空时自动从 lark-cli auth status 读取本人 openId

   executors:
     multica_internal:
       adapter: "multica-mcp"
       config:
         profile: "internal"
         app_url: "http://multica.example.internal:3000/my-workspace"
         server_url: "http://multica.example.internal:8080"
         create_status: "todo"      # 建单即触发 Agent 运行；"none" 表示沿用服务端默认
         allow_duplicate: "true"    # 上游已做 LLM 查重，跳过服务端活跃重复拒绝

   # 可选：排查过程文档输出插件（不启用则默认停留在原地）
   report_sinks:
     feishu_doc_support:
       adapter: "feishu-doc"        # 支持: feishu-doc | dingtalk-doc | gdrive | shimo-doc | tencent-doc | webhook（后四者共用 Webhook 桥接实现）
       enabled: true
       config:
         folder_token: "${FEISHU_REPORT_FOLDER}"

   sanitize_profiles:
     strict:
       warn: [private_ip, secret, sql, stack_trace, internal_hostname, db_table]
       allow_hosts: ["multica.example.internal"]
     engineering:
       warn: [private_ip, secret]

   routes:
     - name: "客服技术支持群"
       match:
         chats:
           - { channel: "dingtalk_main", chat_id: "<填入真实钉钉群ID>" }
           - { channel: "feishu_main",   chat_id: "<填入真实飞书群ID>" }
       sanitize_profile: "strict"
       interim_with_task_url: true
       report_output:
         mode: "optional"           # 审视台按单手动点击【输出过程文档并附链接】
         sink: "feishu_doc_support"
       intent_dispatch:
         - intent: "doc_consult"
           executor: "multica_internal"
           target_agent: "doc-expert"
           mode: "fast"
         - intent: "incident_debug"
           executor: "multica_internal"
           target_agent: "oncall-investigator"
           mode: "slow"
         - intent: "data_query"
           executor: "multica_internal"
           target_agent: "data-analyst"
           mode: "slow"
   ```

---

### Step 4：编译、配置校验与一键体检

```bash
cd im-copilot

# 编译单二进制（纯 Go 无 CGO）
go build -o ./im-copilot ./cmd/im-copilot

# 1. 静态强校验配置（检查实例引用、重复群、非法模式与仅回环监听）
./im-copilot validate --config ./routing.local.yaml

# 2. 一键只读体检（检测钉钉、飞书、Multica、文档插件与 LLM 连通性）
./im-copilot doctor --config ./routing.local.yaml
```

当 `doctor` 输出所有已启用项均为 `"ok": true` 时，即可启动服务。

> 想先看效果？`./im-copilot demo` 无需任何 CLI 登录或 LLM 凭证，内置假通道 / 执行器 / LLM 与预置场景（含准入追问闭环），打开 http://127.0.0.1:18890 即可。

---

### Step 5：启动运行与 macOS 开机常驻

#### 前台试跑
```bash
./im-copilot serve \
  --config ./routing.local.yaml \
  --data-dir ~/.im-copilot \
  --listen 127.0.0.1:18890
```
打开浏览器访问 **http://127.0.0.1:18890** 即可进入 L4 人工审视台。

#### 配置 `launchd` 后台常驻（推荐）
1. 安装二进制与配置：
   ```bash
   sudo cp ./im-copilot /usr/local/bin/im-copilot
   mkdir -p ~/.im-copilot/logs
   cp ./routing.local.yaml ~/.im-copilot/routing.yaml
   ```
2. 按实际路径与环境变量修改 `deploy/com.imcopilot.agent.plist`（在 `EnvironmentVariables` 中填入 `LLM_BASE_URL`、`LLM_API_KEY`、`LLM_MODEL`），然后加载服务：
   ```bash
   cp ./deploy/com.imcopilot.agent.plist ~/Library/LaunchAgents/com.imcopilot.agent.plist
   launchctl load -w ~/Library/LaunchAgents/com.imcopilot.agent.plist
   ```
   > 停止或重启请使用 `launchctl unload` / `SIGTERM`，确保 `dws event` 完成正常退订，不要使用 `kill -9`。

---

## 四、插件扩展指南

系统通过三个干净的 Go 接口实现热扩展，新增插件无需修改 Core 编排引擎代码：

### 4.1 扩展新 IM 渠道（L1：`channel.Adapter`）
在 `internal/channel/` 新增适配器并实现 `channel.Adapter` 接口：元信息 `AdapterType`、`ChannelID`、`Capabilities`、`SelfUserID`、`ResolveChatName`、`EnrichEvent`，以及核心方法 `SubscribeEvents`、`FetchContext`、`ListMentionsSince`、`SendMessage`（必须先校验 `ApprovalRecord` 哈希）、`Health`，然后在 `cmd/im-copilot/main.go` 的 `buildPlugins` 注册即可（如后续接入企微、Slack）。

### 4.2 扩展新专家后端（L3：`executor.Plugin`）
在 `internal/executor/` 实现 `SearchTasks`、`CreateTask`、`AppendToTask`、`GetTaskStatus`（返回结构化排查步骤 `Steps[]` + 根因 + 结论）、`Health`。当前已内置：
* `multica-mcp` / `multica-cli`（自托管 Multica `v0.15.0`，两个名称为同一 CLI 实现）
* `orca-cli`（本地 Orca `v1.4.314` Worker 编排）

### 4.3 扩展新排查过程文档目标（S1：`sink.ReportSink`）
实现 `sink.ReportSink` 接口（`AdapterType`、`SinkID`、`Health`，核心是 `Publish(ctx, PublishRequest) -> {DocID, URL, Title}`）。Core 会预先组装并脱敏好标准化的 `InvestigationReport` 数据包：
* **结构化 5 段字段**：`Meta`（溯源头）、`Problem`（问题与上下文）、`Process.Steps[]`（有序排查动作、数据源、证据与状态）、`Resolution`（根因、结论与排查边界）、`References[]`；
* **预渲染标准全文**：`RenderedMarkdown`（GFM Markdown）。

| 接入方式 | 适用平台 | 说明 |
| :--- | :--- | :--- |
| 内置 `feishu-doc` / `dingtalk-doc` | 飞书云文档、钉钉文档 | 直接调用本机 `lark-cli docs +create/+update` 与 `dws doc create`（钉钉每次新建，不做原地更新） |
| 内置通用 `webhook` | Google 云盘、石墨文档、腾讯云文档 | 在 `report_sinks` 配 `webhook_url`，接收标准 `PublishRequest` JSON 并返回 `{"doc_id","url","title"}` 即可零改代码接入，也可按需在 `internal/sink/` 编写原生 Go Adapter |

---

## 五、日常使用与运维 FAQ

* **为什么点【确认外发】时弹了二次确认框？**  
  系统内置确定性脱敏扫描（检测内网 IP、密钥/高熵 Token、SQL、报错堆栈、内网域名），在审视台用琥珀色实时高亮提示。它**不会锁死你的发送权限**，二次确认后仍由本人拍板放行。
* **草稿显示 `SEND_UNKNOWN`（回执未知）怎么办？**  
  网络抖动导致钉钉 `--wait-delivery` 未返回明确回执时，系统**严禁自动重发**以防群里刷屏。请先看一眼群聊：已发出点【群里已看到，标记已发送】，未发出点【没发出去，标记失败】后再重试（沿用同一 `--uuid` 幂等键）。
* **闲聊被误过滤了，或者查重错合并了旧工单怎么办？**  
  * 误过滤：在审视台收件箱的 **「已忽略」** 分组打开该任务，点【捞回并派单】并选择意图即可重新派单。
  * 错合并：在任务详情顶部点 **【重新建单】**，系统会作废未审草稿并跳过查重独立建单。
* **群里第一条问题信息不全，为什么没有直接派单？**  
  命中了准入规则：任务进入「待补充信息」，审视台生成缺项提醒草稿；提问人在群里补充（引用回复、@我 或直接发消息）后自动复验。也可以在准入面板人工补录、确认放行或跳过准入。
* **Mac 合盖休眠期间被 `@` 会丢消息吗？**  
  不会。进程唤醒重连或重启时，会自动恢复 SQLite 中未完结的慢任务轮询，并对白名单群按 `last_event_at - 60s`（最多回溯 24h）自动补拉漏掉的 `@我` 消息，靠 `idempotency_key` 严格去重。
