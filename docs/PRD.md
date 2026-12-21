# 多平台智能技术支持副驾（IM Copilot）架构与产品方案

| 文档属性 | 内容 |
| :--- | :--- |
| **文档版本** | v3.1（基于 v3.0 修订：补齐慢任务闭环与异常分支、统一命名、审批改为技术强制） |
| **架构模式** | **Core（L2+L4 核心底座）** + **L1 渠道插件** + **L3 专家插件** + **可选 S1 过程文档插件**（Ports & Adapters） |
| **首批接入** | L1：**钉钉**（`DWS CLI`）+ **飞书**（`lark-cli`）；L3：**私有化 Multica**（支持扩展 Orca / Dify） |
| **核心形态** | 人机协同（Human-in-the-Loop）统一技术支持副驾 |
| **核心原则** | 内核与插件彻底解耦、鉴权不泄漏、声明式路由、**审批代码强制**、**编排由代码实现，模型只做判断与改写** |

---

## 0. 修订说明与待确认事项

### 0.1 v3.1 主要修订

| # | v3.0 问题 | v3.1 修订 | 章节 |
| :--- | :--- | :--- | :--- |
| 1 | 慢任务草稿承诺"有结论我同步群里"，但状态机在 `SENT` 终止，无回查闭环 | 新增 `TRACKING` 状态与 `final` 草稿，结论回推审视台 | 4.1–4.3 |
| 2 | 状态机没有异常分支 | 新增 `FAILED` / `SEND_FAILED` / `EXPIRED`，以及渠道健康探测 | 4.2, 4.3, 6.2 |
| 3 | 事件里 `channel_id="dingtalk"`，路由里写的是 `"dingtalk_main"`，无法匹配 | 区分 `adapter`（插件类型）与 `channel_id`（实例 ID），启动时校验配置 | 2, 3, 4.5 |
| 4 | 附录 Prompt 直接调用 Multica MCP，绕开了 `ExecutorPlugin` 抽象 | 编排改由代码实现；模型拆为 3 个不带工具的结构化 Prompt | 2, 附录 |
| 5 | `send_policy` 只是配置项，靠注释"禁止改为 auto"约束 | 删除该配置项；LLM 无工具、代码无自动外发分支，`sendMessage` 仅接受 L4 审批记录 | 2, 3.1, 6.1 |
| 6 | 意图分类没有定义，路由未覆盖的意图无兜底 | 定义意图枚举与置信度；新增 `manual` 兜底 | 4.4, 4.5 |
| 7 | 只监听 @我、只向前拉上下文，未 @ 的追问会丢失 | 防抖窗口关闭时补拉同一发送人的后续消息 | 3.1, 4.2 |
| 8 | 用群名查重，"命中同一问题"判定不明 | 改用 `channel_id + chat_id`；明确合并规则；审视台可改为新建 | 5.1 |
| 9 | 自动过滤与人工忽略都记为 `IGNORED`；审视台状态缺 `COPIED` | 拆分状态；审视台状态与状态机一一对应 | 4.2, 4.3, 4.6 |
| 10 | 事件不含截图/附件 | `IMEvent` 新增 `attachments`、`quoted_message_id` | 3.2 |
| 11 | 没有待审核提醒机制 | 新增通知 | 4.6 |
| 12 | 宕机期间事件丢失 | 新增断点补拉 | 3.1, 6.2 |
| 13 | 没有成功指标，验收标准不可测（如"100% 过滤闲聊"） | 新增 1.4 指标；验收改为可测条件 | 1.4, 6.3 |
| 14 | 脱敏只靠 Prompt | 新增确定性扫描层（审视台高亮提示 + 二次确认，不硬拦截本人操作） | 4.7 |
| 15 | 钉钉插件只写了监听与回发，缺上下文、补拉、健康检查命令 | 按 DWS CLI 官方文档补齐全部命令，回发增加幂等键与回执 | 3.3, 4.3 |
| 16 | 下游只有一句话结论、看不到排查过程与详情链接 | 新增可插拔 **过程文档输出插件（`ReportSink`）** 与标准化排查报告内容契约（未接入时默认停留原地，接入后可选输出至飞书/Google Drive/腾讯/石墨等文档并附链接） | 2, 4.5, 4.6, 5.1, 5.3 |

### 0.2 待确认事项（本版先按"假设"编写，确认后回填）

> 已明确不在本文范围：大模型选型与部署；安全合规风险（外部成员、机器人读群权限等）按可接受处理；指标目标值后续再定。

| # | 事项 | 本版假设 | 影响 |
| :--- | :--- | :--- | :--- |
| Q1 | 使用范围：个人工具，还是团队多人部署 | 个人工具，每人独立部署一套 | 多人部署需补充跨实例去重与共享路由 |
| Q2 | L4 审视台形态 | 本地桌面应用（支持剪贴板与系统通知） | 若做成 Web 服务，需补登录鉴权 |
| Q3 | `cc-stand` 的定义与能力边界 | 待补充 | 影响 Core 初期实现方式 |
| Q4 | 部署主机：个人电脑，还是常驻服务器 | 个人电脑 + 断点补拉 | 常驻服务器可用性更好 |

---

## 1. 背景与核心目标

### 1.1 业务痛点
* **高频打断**：在钉钉、飞书的技术支持群、研发群、数据需求群里经常被 `@`，需要频繁切换上下文去查文档、排查线上日志或跑数据。
* **多端割裂**：不同 IM 平台的消息格式和监听机制各不相同；后台又有多个专业 Agent/工单系统，难以统一管理和复用。
* **外发风险**：让 AI 直接静默回复群聊，存在幻觉误答和内网敏感信息泄漏的风险。

### 1.2 生态级设计目标
将系统抽象为**「统一核心底座 + 左右双端热插拔」**的轻量生态：
1. **L2 + L4 合并封装为 Core**：消息降噪、防抖聚合、意图路由、快慢任务状态机、脱敏改写和人工审视台封装为单一内核（初期承载方式见 Q3），保证生命周期状态天然一致。
2. **L1（IM 渠道）动态插件化**：只负责收发消息和拉取上下文。接入新平台（钉钉、飞书，后续 Slack/企微）无需改动内核。
3. **L3（专家后端）动态插件化**：只负责专业执行与过程吐出（结构化排查步骤 + 结论）。接入新专家系统（私有化 Multica、Orca、Dify）只需实现标准契约并更新路由配置。
4. **S1（排查过程文档输出）可选可插拔**：未接入时排查过程默认停留在原地（下游原处 + 本地审视台可看）；接入文档插件（Google 云盘、飞书云文档、腾讯云文档、石墨文档、钉钉文档等）后，可按路由配置或在审视台按单可选是否将标准化排查过程输出成在线文档并附上链接。
5. **编排确定性**：路由查找、防抖、轮询、超时、降级、文档发布、外发全部由代码实现；大模型只负责**意图判定、查重判定、草稿改写**三件事，且不持有任何工具。

### 1.3 目标用户与范围
* **目标用户**：在钉钉/飞书技术支持类群中被高频 @ 的技术同学（下称"本人"）。范围假设见 Q1。
* **范围内**：@本人的消息 → 生成回复草稿 → 本人审批后以本人身份回复；慢任务出结论后再次生成草稿供审批。
* **非目标（v3.x 不做）**：
  * 自动发送（任何情况都不跳过人工审批）；
  * 主动回复未 @ 本人的群消息；
  * 多人共享同一个 Copilot 实例、团队级排班；
  * 替代 L3 工单系统自身的流转。

### 1.4 成功指标

| 指标 | 定义 |
| :--- | :--- |
| 草稿直接采纳率 | 未修改即发送的草稿数 / 已审核草稿数 |
| 草稿修改率 | 修改后发送的草稿数 / 已审核草稿数（同时记录编辑距离） |
| 误判率 | 忽略原因为"误判"的任务数 / 进入审视台的任务数；"已过滤"页中被纠正的数量计为漏判 |
| 首次响应时长 P50 / P90 | 被 @ → 首条回复发出（含过渡回复） |
| 慢任务闭环率 | 已发出 `final` 回复的慢任务数 / 已发出 `interim` 回复的慢任务数 |
| 敏感信息外发 | 外发消息中出现敏感信息的事件数 |

> 本版只定义指标口径，目标值后续再定；所需数据均已在 6.2 的结构化日志中采集。

---

## 2. 整体架构：微内核（L2+L4）+ 双端动态插件

```text
   [ L1 · 渠道插件 ]                  [ Core · L2+L4 核心底座 ]                   [ L3 · 专家插件 ]
┌───────────────────────┐        ┌────────────────────────────────┐        ┌────────────────────────┐
│ 钉钉 dingtalk-dws      │──事件─▶│ 1. 接入治理（代码）              │        │ 私有化 Multica / Orca   │
│ 飞书 feishu-lark-cli   │        │    幂等去重 · 白名单/本人过滤     │──派单─▶│  · 执行排查             │
│                       │◀─拉取──│    防抖聚合 · 追问补拉 · 断点补拉 │◀─过程──│  · 返回步骤轨迹 + 结论   │
│ · 监听 @我 事件         │        │ 2. 判定（LLM，无工具）           │  +结论 └────────────────────────┘
│ · 上下文 / 追问 / 补拉   │        │    意图判定 · 查重判定 · 草稿改写 │
│ · 凭审批记录回发         │◀─回发──│ 3. 编排（代码）                  │        [ S1 · 过程文档插件(可选) ]
│ · 健康检查              │        │    路由 · 快慢分流 · 慢任务追踪    │        ┌────────────────────────┐
└───────────────────────┘        │ 4. 标准化排查报告 & 脱敏提示      │──可选─▶│ 未接入：默认停留在原地   │
                                 │ 5. L4 审视台（可选出文档+审批回发）│◀─链接──│ 已接入：飞书/Google云盘/ │
                                 └───────────────┬────────────────┘        │        腾讯/石墨/钉钉文档│
                                                 └──通知──▶ 本人            └────────────────────────┘
```

### 生态化设计红线
1. **鉴权不泄漏进 Core**：钉钉 DWS 登录态、飞书 user/bot 凭证、Multica PAT 归各自插件配置管理，Core 内部只认抽象的 `channel_id` 与 `executor_id`。
2. **命名统一**：`adapter` 表示插件类型（如 `dingtalk-dws`）；`channel_id` / `executor_id` 表示 `routing.yaml` 中注册的**实例 ID**（如 `dingtalk_main`）。事件、日志、幂等键、路由匹配一律使用实例 ID。
3. **路由声明式配置**：哪个群的什么问题派给哪个后端专家，全部在 `routing.yaml` 中声明，增减群聊或切换后端不改一行代码。Core 启动时校验配置，路由引用了未注册的实例则拒绝启动。
4. **审批代码强制（不是配置项）**：
   * 不提供 `send_policy` 配置，代码中不存在自动外发分支。
   * LLM 不持有任何工具与 CLI，只能输出结构化文本。
   * 外发唯一路径：本人在 L4 审视台点击【发送】→ 生成 `ApprovalRecord`（绑定 `draftId`、`approvedAt`、最终文本哈希）→ 调用 `L1.sendMessage`；缺少有效审批记录的调用直接拒绝。
5. **编排确定性**：见 1.2 第 4 条。

---

## 3. 左侧插槽：L1 渠道插件标准契约（Channel Adapter）

任何 IM 平台接入 Core，需实现以下接口（支持进程间 stdio/NDJSON、HTTP Webhook 或本地插件模块）。**所有时间戳统一为毫秒。**

### 3.1 标准接口定义
```typescript
interface ChannelAdapter {
  readonly adapter: string;   // 插件类型，如 "dingtalk-dws" | "feishu-lark-cli"
  readonly channelId: string; // 实例 ID，由 Core 按 routing.yaml 注入，如 "dingtalk_main"
  readonly capabilities: {
    supportsThreadReply: boolean; // 是否支持话题内回复
    supportsSendAsUser: boolean;  // 是否支持以本人身份代发（false 时 L4 只提供【复制】）
    supportsAttachments: boolean; // 是否支持下载图片/文件附件
  };

  /** 1. 事件流：持续输出标准化的 @我 事件（channel_id 填实例 ID） */
  subscribeEvents(onEvent: (event: IMEvent) => void): Promise<void>;

  /** 2. 上下文：拉取锚点消息之前的 N 条，以及锚点之后到 afterUntil 的消息（用于补齐未 @ 的追问） */
  fetchContext(params: {
    chatId: string;
    threadId?: string;
    anchorMessageId: string;
    beforeLimit: number;
    afterUntil?: number; // 不传则不拉锚点之后的消息
  }): Promise<ContextMessage[]>;

  /** 3. 断点补拉：Core 重启或渠道恢复后，拉取指定群自 since 起所有 @我 的消息 */
  listMentionsSince(params: { chatId: string; since: number }): Promise<IMEvent[]>;

  /** 4. 回发：必须携带 L4 人工点击生成的审批记录，缺失或文本哈希不匹配直接拒绝 */
  sendMessage(params: {
    chatId: string;
    replyToMessageId: string;
    threadId?: string;
    text: string;
    approval: ApprovalRecord;
  }): Promise<{ messageId: string; sentAt: number }>;

  /** 5. 健康检查：登录态/授权是否有效，供 Core 定时探测 */
  health(): Promise<{
    ok: boolean;
    reason?: "AUTH_EXPIRED" | "PERMISSION_MISSING" | "UNREACHABLE" | string;
  }>;
}

interface ApprovalRecord {
  draftId: string;
  approvedAt: number;
  textSha256: string; // 必须等于 sha256(text)，确保发出的就是审批通过的文本
}
```

### 3.2 标准化事件 Schema（`IMEvent`）
```json
{
  "idempotency_key": "dingtalk_main:cid_support_001:msg_987654",
  "channel_id": "dingtalk_main",
  "chat_id": "cid_support_001",
  "chat_name": "客服技术支持群",
  "thread_id": null,
  "message_id": "msg_987654",
  "quoted_message_id": null,
  "sender": {
    "user_id": "u_123",
    "name": "张三"
  },
  "trigger_text": "@我 企业空间上传报 507 怎么处理？",
  "attachments": [
    { "type": "image", "key": "img_abc123", "name": "报错截图.png" }
  ],
  "received_at": 1734560120000
}
```
* `idempotency_key` = `${channel_id}:${chat_id}:${message_id}`，其中 `channel_id` 为实例 ID。
* `chat_name` 只用于展示，**不参与任何匹配和查重**。
* `attachments`：`supportsAttachments=false` 时为空数组。
* `quoted_message_id`：提问人引用的消息，拉取上下文时一并带上。

### 3.3 首批 L1 插件实现说明
* **钉钉插件（`dingtalk-dws`）**（命令依据 DWS CLI v1.0.73 及官方仓库 [dingtalk-workspace-cli](https://github.com/DingTalk-Real-AI/dingtalk-workspace-cli) 契约）：
  * 监听：`dws event +listen-im --kind at-me`（底层映射个人事件 `user_im_message_receive_at`，默认开启 `--flatten -f ndjson`，无需群内加机器人）。
    * 以 stderr 输出 `[event] ready` 判定订阅就绪；断线由 CLI 长连接自动重连；进程退出需发 `SIGTERM` 以自动退订（禁止 `kill -9`，避免泄漏服务端订阅）。
    * 本人发送的消息已被 CLI 自环过滤；订阅覆盖所有群的 @我，白名单过滤由 Core 完成。
    * 字段映射：`chat_id` ← `conversation_id`，`message_id` ← `message_id`，`sender.user_id` ← `sender_open_dingtalk_id`，`sender.name` ← `sender`，`trigger_text` ← `content`，`quoted_message_id` ← `quoted_message.message_id`，`received_at` ← `event_time`（毫秒整型；`create_time` 为字符串）。
  * 群名与话题识别：
    * 事件 payload 不含群名称，首次遇到 `conversation_id` 时调 `dws chat +conversation-info --group <conversation_id> -f json` 获取并在本地缓存 `chat_name`。
    * 事件 payload 不含 `threadId`，进入白名单后调 `dws chat +messages-mget --msg-ids <message_id> --no-reactions -f json` 识别所属 `threadId`。
  * 上下文（锚点之前）：
    * 普通群：`dws chat +chat-messages --group <conversation_id> --time "<锚点时间>" --direction older --limit 10 -f json`
    * 话题：`dws chat +thread-replies --group <conversation_id> --thread-id <threadId> --limit 10 -f json`
  * 追问补拉（锚点之后）：`dws chat +chat-messages --group <conversation_id> --start "<锚点时间>" --end "<窗口关闭时间>" --order asc --sender <sender_open_dingtalk_id> -f json`
  * 附件：`dws chat +messages-mget --msg-ids <message_id> --download-resources --output-dir <相对目录>`；单个资源可用 `dws chat +messages-resource-download`。
  * 断点补拉：`dws chat +at-me --group <conversation_id> --days 1 --page-all -f json`，再在本地按 `since` 过滤（`--days` 以天为粒度，与 24h 回溯上限一致）。
  * 回发：`dws chat +messages-reply --message-id <message_id> --content "<草稿>" --as user --uuid <draft_id> --wait-delivery --yes`
    * 话题消息追加 `--reply-in-thread`，直接回到原话题，而不是生成一条引用消息。
    * `--uuid` 使用 `draft_id` 作为幂等键，重试不会重复发送。
    * `--wait-delivery` 返回发送回执；**回执状态未知时不得重发**，草稿置为 `SEND_UNKNOWN`（见 4.3）。
    * 该命令默认需要用户确认：L4 点击【发送】生成 `ApprovalRecord` 并校验通过后，插件才带 `--yes` 调用。
    * `--ai-tag` 默认为 true，消息会带"AI 发送"角标；由渠道配置 `ai_tag` 控制（见 4.5）。
  * 健康检查：`dws auth status -f json`（检查 `authenticated`、`token_valid`、`refresh_token_valid`，并在 `refresh_expires_at` 前 3 天提醒重新登录）+ `dws event status -f json`（核查本地 consumer 与服务端订阅状态）。
* **飞书插件（`feishu-lark-cli`）**：
  * 监听：`lark-cli event consume im.message.receive_v1 --as bot --jq 'select(.event.message.mentions[]?.id.open_id == "<MY_OPEN_ID>")'`（需自建应用机器人加入白名单群，并开通 `im:message.group_msg`）。
  * 上下文：普通群调 `lark-cli im +chat-messages-list --as user`，存在 `thread_id` 时调 `lark-cli im +threads-messages-list --as user`；追问补拉使用同一命令按时间范围拉取。
  * 断点补拉：`lark-cli im +chat-messages-list --as user` 按时间范围拉取后，过滤 mentions 中包含本人 `open_id` 的消息。
  * 回发：`lark-cli im +messages-reply --message-id <msg_id> --text "<草稿>" --as user`（需授权 `im:message.send_as_user`）。
  * 健康检查：`lark-cli auth status`。
  * 机器人只加入白名单群。

---

## 4. 核心底座：L2 + L4 微内核设计（Core）

### 4.1 对象模型：任务（Task）与草稿（Draft）
一个**任务**对应一次（聚合后的）提问；一个任务可产生多份**草稿**。

| 草稿类型 `kind` | 生成时机 | 示例 |
| :--- | :--- | :--- |
| `final` | L3 返回 `completed`（快任务 45s 内，或慢任务追踪到结论） | 结论 + 参考文档 |
| `interim` | 慢任务派单成功，或快任务超时降级 | "收到，已转后台排查（工单：<taskUrl>），有结论我同步群里。" |
| `failure` | L3 返回 `failed`、追踪超时或 L3 不可用 | "这个后台暂时没查出结论，我这边继续跟进。"（同时提示本人人工处理） |
| `manual` | 意图不在当前路由内，或判定置信度低于阈值 | 没有预生成正文，只展示原问题，由本人在编辑框里自己写 |

### 4.2 任务状态机
```text
RECEIVED (收到事件)
   │ 1. 幂等去重：idempotency_key（SQLite，TTL 24h），命中则丢弃
   │ 2. 规则过滤：非白名单群 / 本人发言 ────────────────────▶ FILTERED（不进审视台，只记日志）
   ▼
AGGREGATING (防抖聚合)
   │ 按 channel_id + chat_id + thread_id + sender.user_id 聚合，12s 滑动窗口，最长 30s
   │ 窗口关闭时调 fetchContext(beforeLimit=10, afterUntil=窗口关闭时刻)，补齐同一发送人未 @ 的追问
   ▼
TRIAGING (LLM 意图判定，输出结构化 JSON)
   ├─ intent = no_action ─────────────────────────────▶ AUTO_IGNORED（审视台「已过滤」页可查、可纠正）
   ├─ intent 不在当前路由内 / confidence < 阈值 ──────────▶ MANUAL（生成 manual 草稿）
   ▼
DISPATCHING (代码：searchTasks → LLM 查重判定 → createTask / appendToTask)
   ├─ L3 调用失败（可重试错误指数退避 3 次后）──────────────▶ FAILED（生成 failure 草稿 + 告警）
   ▼
RUNNING
   ├─ mode = fast：每 3s 轮询 getTaskStatus，最长 45s
   │    ├─ completed ──▶ 生成 final 草稿 ──▶ RESOLVED
   │    ├─ failed ─────▶ 生成 failure 草稿 ──▶ FAILED
   │    └─ 超时 ───────▶ 按 slow 处理
   └─ mode = slow：立即生成 interim 草稿 ──▶ TRACKING
   ▼
TRACKING (慢任务追踪；不论 interim 草稿是否发出都继续追踪)
   │ 每 5 分钟轮询 getTaskStatus，最长 24h
   ├─ completed ─────────────▶ 生成 final 草稿 ──▶ RESOLVED
   ├─ failed / cancelled / 超过 24h ──▶ 生成 failure 草稿 ──▶ FAILED
   └─ 本人点击【停止追踪】──────────────────────▶ CLOSED

RESOLVED / FAILED / MANUAL ──(名下草稿全部处理完毕)──▶ CLOSED
AUTO_IGNORED ──(本人在「已过滤」页点【转为待处理】并选择意图)──▶ DISPATCHING
```

### 4.3 草稿状态机
```text
PENDING_REVIEW (待审核，推送通知)
   ├─【发送】（有脱敏告警则二次确认）──▶ 生成 ApprovalRecord ──▶ SENDING
   │                                   SENDING ──成功──▶ SENT
   │                                   SENDING ──失败──▶ SEND_FAILED（可【重试】，沿用同一幂等键；或【复制】）
   │                                   SENDING ──回执未知──▶ SEND_UNKNOWN（不自动重发，提示本人到群里确认；确认后手动标记为已发送或重试）
   ├─【复制】──▶ COPIED
   ├─【忽略】（必选原因：误判 / 已手动回复 / 无需回复 / 草稿质量差）──▶ DISMISSED
   ├─ 同一任务的 final 草稿到达，而 interim 仍待审核 ──▶ SUPERSEDED
   └─ 超过 draft_expire_hours 未处理 ──▶ EXPIRED（可在历史中恢复）
```
* 忽略 `interim` 草稿时可勾选"同时停止追踪"。
* `manual` 草稿走同一流程：本人在编辑框里写好后点【发送】，同样经过脱敏提示与审批记录。

### 4.4 意图定义

| intent | 含义 | 示例 |
| :--- | :--- | :--- |
| `doc_consult` | 文档、用法、架构咨询 | "企业空间的配额怎么配置？" |
| `incident_debug` | 报错、容量、线上故障 | "企业空间上传报 507 怎么处理？" |
| `data_query` | 访问记录、指标统计 | "帮我查下上周 A 客户的访问量" |
| `no_action` | 闲聊、感谢、纯抄送、礼貌提及 | "收到，感谢 @我" |
| `other` | 有明确诉求，但不属于以上类别 | — |

意图判定输出（Prompt 见附录 A）：
```json
{ "intent": "incident_debug", "confidence": 0.86, "summary": "企业空间上传返回 507", "keywords": ["企业空间", "上传", "507"] }
```

### 4.5 声明式路由配置（`routing.yaml`）
```yaml
version: "1.1"

defaults:
  debounce_window_sec: 12
  debounce_max_wait_sec: 30
  context_before_limit: 10
  fast_task_timeout_sec: 45
  fast_poll_interval_sec: 3
  slow_poll_interval_sec: 300
  slow_track_max_hours: 24
  draft_expire_hours: 8            # 建议值
  triage_min_confidence: 0.7       # 建议值，上线后按误判数据调整
  unmatched_intent: "manual"       # 意图不在路由内时生成 manual 草稿，不派单
  sanitize_profile: "strict"
  interim_with_task_url: true
  # 注意：不提供 send_policy，人工审批在代码层强制

# 1. 渠道实例（key 即 channel_id；凭证从环境变量读取，不硬编码）
channels:
  dingtalk_main:
    adapter: "dingtalk-dws"
    enabled: true
    config:
      ai_tag: true                 # DWS 默认在回复上显示"AI 发送"角标；设为 false 则显示为普通消息
  feishu_main:
    adapter: "feishu-lark-cli"
    enabled: true
    config:
      self_open_id: "${FEISHU_MY_OPEN_ID}"

# 2. 专家实例（key 即 executor_id）
executors:
  multica_internal:
    adapter: "multica-mcp"
    config:
      profile: "internal"
      app_url: "https://app.multica.internal"
  # 未来扩展示例：
  # orca_prod:
  #   adapter: "orca-webhook"
  #   config:
  #     webhook_url: "${ORCA_WEBHOOK_URL}"

# 2.5 可选注册 S1 排查过程文档输出插件（不配置则默认停留在原地）
report_sinks:
  # feishu_doc_support:
  #   adapter: "feishu-doc"          # 可扩展: gdrive | tencent-doc | shimo-doc | dingtalk-doc
  #   config:
  #     folder_token: "${FEISHU_REPORT_FOLDER}"
  # gdrive_archive:
  #   adapter: "gdrive"
  #   config:
  #     folder_id: "${GDRIVE_REPORT_FOLDER}"

# 3. 脱敏策略（规则说明见 4.7；默认 warn 高亮提示 + 二次确认，不硬锁死本人发送）
sanitize_profiles:
  strict:                          # 面向客服/业务群：全部敏感项高亮提示并二次确认
    warn: [private_ip, secret, sql, stack_trace, internal_hostname, db_table]
    allow_hosts: ["app.multica.internal"]
  engineering:                     # 面向研发群：仅对内网 IP 与密钥做二次确认，保留技术排查细节
    warn: [private_ip, secret]

# 4. 路由规则（按顺序匹配；白名单 = 所有路由中出现的 channel + chat_id 组合，无需单独维护）
routes:
  - name: "客服技术支持群-全量路由"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_support_001" }
        - { channel: "feishu_main",   chat_id: "oc_feishu_support_002" }
    sanitize_profile: "strict"
    interim_with_task_url: true
    # 可选：是否将排查过程输出成外部文档（mode: none=停留原地[默认] | optional=审视台手动点选 | auto=出结论自动生成并附链接）
    report_output:
      mode: "optional"
      # sink: "feishu_doc_support"
    intent_dispatch:
      - intent: "doc_consult"
        executor: "multica_internal"
        target_agent: "shimo-expert"
        mode: "fast"               # 45s 内等结论，超时降级为 slow
      - intent: "incident_debug"
        executor: "multica_internal"
        target_agent: "oncall-investigator"
        mode: "slow"               # 建单后立即出 interim 草稿，进入 TRACKING
      - intent: "data_query"
        executor: "multica_internal"
        target_agent: "data-analyst"
        mode: "slow"

  - name: "后端研发群-仅技术与故障"
    match:
      chats:
        - { channel: "feishu_main", chat_id: "oc_feishu_backend_009" }
    sanitize_profile: "engineering"
    intent_dispatch:
      - intent: "incident_debug"
        executor: "multica_internal"
        target_agent: "oncall-investigator"
        mode: "slow"
      - intent: "doc_consult"
        executor: "multica_internal"
        target_agent: "shimo-expert"
        mode: "fast"
      # data_query / other 未声明 → 按 unmatched_intent 生成 manual 草稿
```
**启动校验**（任一失败即拒绝启动，并输出具体错误）：
* 路由引用的 `channel` / `executor` / `sanitize_profile` 均已注册；
* 同一个 `channel + chat_id` 组合不出现在多条路由中；
* `intent` 取值属于 4.4 定义的枚举。

### 4.6 L4 统一审视台交互规范
* **形态**：见 Q2。
* **通知**：新草稿进入 `PENDING_REVIEW` 时发系统通知（平台、群名、一句话摘要），同一群 1 分钟内的通知合并。可选通过飞书/钉钉私聊提醒本人（只发摘要，不含草稿正文）。
* **待办列表**：按时间倒序，展示 `平台标签（钉钉/飞书）`、`来源群名`、`问题摘要`、`指派专家`、`草稿类型`、`状态`。
  * 草稿状态与 4.3 一一对应：待审核 / 发送中 / 已发送 / 发送失败 / 状态未知 / 已复制 / 已忽略 / 已被替代 / 已过期。
  * 任务处于 `RUNNING` / `TRACKING` 时显示"处理中 / 追踪中"标记。
* **「已过滤」页**：展示 `AUTO_IGNORED` 任务，可点【转为待处理】纠正误判（计入漏判指标）。
* **审视详情**：
  * 左侧：原群上下文（含补拉的追问和附件缩略图）、**下游 L3 排查过程步骤时间线与结论摘要**（附原单链接，如有）、查重结果（如"已追加到工单 #123"，可点【改为新建工单】）。
  * 右侧：可编辑的回复草稿框；脱敏扫描命中处实时高亮，点【发送】时弹出二次确认提示（不硬锁死，最终由本人拍板）。
  * **过程文档输出开关（仅当已接入 S1 文档插件时显示）**：
    * 若路由为 `optional`：提供 **【输出排查过程为文档】**（可下拉选择目标插件，如飞书云文档 / Google 云盘 / 石墨 / 腾讯文档），点击后按标准内容契约（5.3）生成文档并将链接自动插入草稿末尾；
    * 若路由为 `auto`：草稿生成时已自动产出文档链接，支持一键重新生成或在草稿中删去链接；
    * 若未接入任何 S1 插件（或 `mode: none`）：不显示该控件，排查过程默认停留在原地（仅保存在下游与本地审视台）。
* **操作按钮**：
  * **【发送】**：合并了 v3.0 的【确认发送】和【修改后发送】，系统自动记录是否修改及编辑距离；`supportsSendAsUser=false` 时隐藏。
  * **【复制】**、**【忽略】**（必选原因）、**【停止追踪】**（仅慢任务）。

### 4.7 双层脱敏
1. **LLM 改写层**：按附录 C 的要求改写为口语化回复并去除敏感信息（尽力而为，不作为安全保证）。
2. **确定性扫描层**：草稿生成后、本人点击【发送】前各扫描一次（本人手动修改的内容同样要过扫描）。

| 规则 | 检测内容 |
| :--- | :--- |
| `private_ip` | 10.0.0.0/8、172.16.0.0/12、192.168.0.0/16 等内网 IP |
| `secret` | AK/SK、Token、密码等密钥特征（正则 + 熵检测） |
| `sql` | SELECT / INSERT / UPDATE / DELETE 等 SQL 语句特征 |
| `stack_trace` | 多行 `at xxx(...)`、`Traceback` 等堆栈特征 |
| `internal_hostname` | `*.internal` 等内网域名（`allow_hosts` 除外） |
| `db_table` | 配置的库表名清单 |

---

## 5. 右侧插槽：L3 专家执行插件标准契约（Executor Plugin）

### 5.1 标准接口定义
```typescript
interface ExecutorPlugin {
  readonly adapter: string;    // 插件类型，如 "multica-mcp"
  readonly executorId: string; // 实例 ID，如 "multica_internal"

  /** 1. 查重候选：按来源群 + 关键词检索近 N 小时的活跃工单，只返回候选，由 Core 判定是否合并 */
  searchTasks(params: {
    channelId: string;
    chatId: string;      // 不再使用群名
    keywords: string[];
    withinHours: number;
    limit: number;       // 建议 5
  }): Promise<Array<{
    taskId: string;
    taskUrl: string;
    title: string;
    summary: string;
    status: string;
    createdAt: number;
  }>>;

  /** 2a. 新建工单：需按 metadata.idempotency_key 保证幂等，重试不重复建单 */
  createTask(params: {
    targetAgent: string;
    title: string;
    description: string;               // 含来源渠道、群名、提问人、原始问题与上下文摘要
    attachments?: Attachment[];
    metadata: Record<string, string>;  // 至少包含 idempotency_key、channel_id、chat_id
  }): Promise<{ taskId: string; taskUrl: string }>;

  /** 2b. 向已有工单追加上下文 */
  appendToTask(params: {
    taskId: string;
    content: string;
    attachments?: Attachment[];
  }): Promise<void>;

  /** 3. 查询结果与排查过程：供快任务轮询和慢任务追踪 */
  getTaskStatus(taskId: string): Promise<{
    state: "running" | "completed" | "failed" | "cancelled";
    summary?: string;                  // 最终结论摘要
    rootCause?: string;                // 根因定位（咨询类可为空）
    steps?: InvestigationStep[];       // 结构化排查过程步骤与关键证据
    limitations?: string;              // 排查边界/局限说明（可选）
    references?: Array<{ title: string; url: string }>;
    nativeUrl?: string;                // 下游原生详情链接（如 Multica 工单 URL；本地 Orca 可为空）
    updatedAt: number;
  }>;

  /** 4. 健康检查 */
  health(): Promise<{ ok: boolean; reason?: string }>;
}

interface InvestigationStep {
  stepNo: number;                      // 步骤序号 1, 2, ...
  action: string;                      // 排查动作，如 "检索网关 5xx 错误日志"
  source?: string;                     // 工具或数据源标识，如 "loki-gateway" / "shimo-kb"
  finding: string;                     // 观察到的客观证据或输出摘要
  status?: "ok" | "anomaly" | "info";  // 正常排除项 / 发现异常证据 / 一般信息
}

// 所有方法失败时抛出 ExecutorError { code: string; retryable: boolean }
// Core 只对 retryable=true 的错误做指数退避重试
```

**查重合并规则**（由 LLM 判定，Prompt 见附录 B）：
* 只在同一 `channel_id + chat_id` 的候选中判定；
* 必须同时满足"候选工单状态为 running"和"描述的是同一现象（同一错误码 / 同一功能 / 同一对象）"才合并；
* 不确定时一律新建，并在描述中附上相关工单链接（**宁可重复，不可错并**）；
* 判定结果展示在审视台，本人可点【改为新建工单】纠正。

### 5.2 首批 L3 插件：私有化 Multica（零魔改 MCP 接入）
> 以下 MCP 配置只供 `multica-mcp` 插件进程使用，**不挂载给 Core 的 LLM**。

1. **服务端 `.env` 校准**（避免返回的 `taskUrl` 指向 `localhost`）：
   ```env
   MULTICA_APP_URL=https://app.multica.internal
   FRONTEND_ORIGIN=https://app.multica.internal
   MULTICA_PUBLIC_URL=https://api.multica.internal
   MULTICA_DAEMON_SERVER_URL=https://api.multica.internal
   ```
   自检：`curl -fsS https://api.multica.internal/health` 需返回 `HTTP 200` 且包含 `"status":"ok"`。
2. **专用低权限 Token 绑定**：
   ```bash
   multica setup self-host --profile internal \
     --server-url https://api.multica.internal \
     --app-url https://app.multica.internal
   multica login --profile internal --token <MULTICA_ASSISTANT_PAT>
   multica auth status --profile internal
   ```
3. **MCP 配置挂载（插件进程内的 `.mcp.json`）**：
   ```json
   {
     "mcpServers": {
       "multica": {
         "command": "multica",
         "args": ["mcp", "--profile", "internal"],
         "env": { "MULTICA_PROFILE": "internal" }
       }
     }
   }
   ```

### 5.3 可插拔过程文档插槽（S1：`ReportSink`）与标准报告内容定义

为了把“排查过程留在哪”与“用谁做排查（Multica / Orca）”彻底解耦，系统定义独立的 **过程文档发布插件契约（`ReportSink`）** 与 **标准化排查报告内容模型（`InvestigationReport`）**。

#### （1）插槽行为边界
* **未接入插件（默认）**：排查过程**停留在原地**（保留在 L3 原系统及 Core 本地存储中，本人在 L4 审视台左侧可随时查看完整 `steps` 过程，不对外生成文档）。
* **已接入插件**：支持输出至任意实现了 `ReportSink` 接口的目标位置（如 **Google 云盘、飞书云文档、腾讯云文档、石墨文档、钉钉文档** 等），并按 `report_output.mode` 决定是出结论时自动生成（`auto`）还是在审视台按单手动点击生成（`optional`）。文档插件调用失败时自动降级回“停留在原地”，绝不阻塞草稿产出。

#### （2）`ReportSink` 插件接口契约
```typescript
interface ReportSink {
  readonly adapter: string; // 如 "gdrive" | "feishu-doc" | "tencent-doc" | "shimo-doc" | "dingtalk-doc"
  readonly sinkId: string;  // routing.yaml 注册的实例 ID

  /** 创建或原地更新（追问重出结论且传入 existingDocId 时）一篇排查过程文档 */
  publish(params: {
    existingDocId?: string;
    targetFolder?: string;
    report: InvestigationReport;
  }): Promise<{ docId: string; url: string; title: string }>;

  health(): Promise<{ ok: boolean; reason?: string }>;
}
```

#### （3）标准化排查过程报告内容定义（`InvestigationReport`）
Core 将问题上下文与 L3 返回的排查轨迹按当前路由的 `sanitize_profile` 处理后，统一组装为以下标准结构（**同时提供结构化字段与预渲染好的标准 Markdown 全文**，云盘/文档插件直接写入 `renderedMarkdown` 或映射原生文档块均可）：

```json
{
  "report_id": "tsk_9f8e7d6c5b4a3210",
  "title": "[排查记录] 企业空间上传返回 507 (2026-12-19)",
  "generated_at": 1734560180000,
  "sanitize_profile": "strict",
  "meta": {
    "channel_id": "dingtalk_main",
    "chat_name": "客服技术支持群",
    "asker_name": "张三",
    "asked_at": 1734560120000,
    "executor_id": "multica_internal",
    "agent_name": "oncall-investigator",
    "native_task_id": "SUP-128",
    "duration_sec": 82
  },
  "problem": {
    "summary": "企业空间上传文件返回 HTTP 507",
    "original_question": "@我 企业空间上传报 507 怎么处理？刚试了 20MB 的设计稿也传不上去",
    "context_excerpt": "群内前序反馈某租户从 15:40 起批量上传失败"
  },
  "process": {
    "steps": [
      {
        "step_no": 1,
        "action": "检索上传网关 507 错误日志",
        "source": "gateway-log",
        "finding": "定位到租户 quota_check 模块返回 ERR_WORKSPACE_QUOTA_EXCEEDED",
        "status": "anomaly"
      },
      {
        "step_no": 2,
        "action": "核对该企业空间配额与实际占用",
        "source": "storage-quota-service",
        "finding": "总额度 100GB，已用 99.98GB（回收站未清理占 38GB）",
        "status": "anomaly"
      },
      {
        "step_no": 3,
        "action": "检查底层对象存储集群健康度",
        "source": "oss-monitor",
        "finding": "集群容量与写入延迟均正常，排除平台级故障",
        "status": "ok"
      }
    ]
  },
  "resolution": {
    "root_cause": "目标企业空间存储配额已满（回收站历史文件占用 38GB 未释放），触发 507 Insufficient Storage。",
    "conclusion": "引导客户清空企业空间回收站或扩容空间配额后即可恢复上传。",
    "limitations": "未直接代客清理回收站文件，需企业管理员自行操作。"
  },
  "references": [
    { "title": "企业空间配额与回收站清理指南", "url": "https://kb.example.com/doc/space-quota" }
  ],
  "rendered_markdown": "# [排查记录] 企业空间上传返回 507\n\n> **来源**：客服技术支持群 · 提问人：张三 · 排查专家：oncall-investigator（耗时 82s）\n\n## 一、问题现象与上下文\n...\n## 二、排查过程与关键证据\n1. **[异常] 检索上传网关 507 错误日志**（`gateway-log`）：...\n2. **[异常] 核对该企业空间配额与实际占用**（`storage-quota-service`）：...\n3. **[正常] 检查底层对象存储集群健康度**（`oss-monitor`）：...\n\n## 三、根因与处理结论\n- **根因**：...\n- **建议处理**：...\n- **排查边界**：...\n\n## 四、参考资料\n- [企业空间配额与回收站清理指南](https://kb.example.com/doc/space-quota)\n"
}
```

---

## 6. 运维、安全与验收标准

### 6.1 安全基线
* **权限最小化**：私有化 Multica 使用独立的低权限助理账号签发 PAT，不使用管理员主凭证；飞书机器人只加入白名单群。
* **审批代码强制**：见第 2 章红线 4（LLM 无工具、代码无自动外发分支、`sendMessage` 校验 `ApprovalRecord`）。
* **双层脱敏（防误发、不挡人）**：LLM 改写默认剔除敏感信息；确定性扫描在审视台高亮提醒并做发送前二次确认（见 4.7）。
* **外发留痕**：每条外发消息在本地记录 `draft_id`、原始草稿、最终文本、是否修改、审批时间、L1 返回的 `messageId`。

### 6.2 运维基线
* **进程守护与版本锁定**：Core、L1 插件及 Multica Daemon 均由 `systemd` / `launchd` 托管（`Restart=always` + 指数退避重连，停止信号使用 `SIGTERM` 以便 `dws event` 正常退订）；本机 `multica` CLI 版本与服务端 `MULTICA_IMAGE_TAG` 严格一致。
* **健康探测**：Core 每 10 分钟调用各插件 `health()`；连续失败或返回 `AUTH_EXPIRED` 时，审视台顶部告警并发系统通知，渠道标记为 `DEGRADED`。
* **断点补拉**：Core 按渠道记录检查点 `last_event_at`。启动时或渠道从 `DEGRADED` 恢复后，对每个白名单群调用 `listMentionsSince(last_event_at - 60s)`，结果经幂等去重后进入正常流程。最多回溯 24h，超出部分只提示条数。
* **配置**：`routing.yaml` 修改后重启生效（热加载为可选），启动校验规则见 4.5。
* **结构化日志**：全链路记录 `idempotency_key`、`channel_id`、`chat_id`、`executor_id`、`task_id`、`task_state`、`draft_kind`、`draft_outcome`、`edited`、`edit_distance`、`dismiss_reason`、`sanitize_hits`，以及各阶段耗时（聚合、判定、L3、改写、等待审核）和是否触发 45s 超时降级。

### 6.3 系统验收清单
- [ ] **连通**：`multica auth status --profile internal` 与私有化 `/health` 正常；各 L1 插件 `health()` 返回 ok。
- [ ] **配置**：新增白名单群或调整路由只改 `routing.yaml`，重启后生效；路由引用未注册的 `channel_id` 时拒绝启动并给出明确报错。
- [ ] **规则过滤**：本人发言、非白名单群 100% 进入 `FILTERED`，不出现在审视台。
- [ ] **意图判定**：在 ≥200 条已标注的历史 @ 消息上，`no_action` 判定的精确率与召回率可统计输出（目标值后续再定）。
- [ ] **聚合**：同一人 12s 内连续 @ 3 次 → 只生成 1 个任务；@ 后 10s 内再发 2 条不带 @ 的消息 → 该任务上下文包含这 2 条。
- [ ] **幂等**：同一 `message_id` 的事件重复投递 3 次 → 只生成 1 个任务、1 张工单。
- [ ] **快任务**：L3 在 45s 内返回 `completed` 时，结果返回后 ≤10s 出现 `final` 草稿；L3 45s 未返回时，出现 `interim` 草稿且任务进入 `TRACKING`。
- [ ] **慢任务闭环**：工单完成后，一个轮询周期（5 分钟）内出现 `final` 草稿并推送通知；若此时 `interim` 仍待审核，自动标记为 `SUPERSEDED`。
- [ ] **异常**：停掉 Multica → 重试 3 次后出现 `failure` 草稿并告警；L1 发送失败 → `SEND_FAILED`，可重试或复制，且重试不会重复发出（同一 `--uuid`）。
- [ ] **回执未知**：钉钉 `--wait-delivery` 返回未知状态 → 草稿进入 `SEND_UNKNOWN`，不自动重发。
- [ ] **审批强制**：不传 `ApprovalRecord` 或审批后篡改文本（`textSha256` 不匹配）调用 `sendMessage`，均被拒绝。
- [ ] **脱敏提示**：在含内网 IP、密钥、SQL、堆栈的测试草稿集上，审视台高亮命中项，点击【发送】弹出二次确认。
- [ ] **断点补拉**：停掉 Core 10 分钟，期间在白名单群 @本人 → 重启后对应任务出现，且不重复。
- [ ] **凭证过期**：撤销飞书 user 授权 → 10 分钟内审视台告警。
- [ ] **回发**：人工审批后，钉钉与飞书均以本人身份回复原消息；飞书话题消息准确落入原 `thread_id`。

---

## 附录：Core 判定 Prompt 模板（均不带工具，只输出结构化结果）

> v3.0 的单一调度 Prompt 拆为以下 3 个。路由查找、轮询、超时、降级、调用 L3 和外发全部由代码完成，模型不接触任何插件。

### A. 意图判定
```markdown
你是 IM Copilot 的意图判定器。你没有任何工具，只输出一个 JSON 对象，不输出其他内容。

输入：聚合后的群聊上下文（含追问）、触发消息、本群允许的意图列表。

意图定义：
- doc_consult：文档、用法、架构咨询
- incident_debug：报错、容量、线上故障
- data_query：访问记录、指标统计
- no_action：闲聊、感谢、纯抄送通知、礼貌提及，没有需要本人回答的问题
- other：有明确诉求，但不属于以上类别

输出格式：
{"intent": "<上述之一>", "confidence": <0 到 1>, "summary": "<20 字以内的问题摘要>", "keywords": ["<3-5 个检索关键词，优先错误码、功能名、对象名>"]}

规则：
- 不要回答问题本身。
- 拿不准是否需要回复时，选 other 而不是 no_action：后面还有人工审核，漏掉问题比多生成一条待办代价大。
```

### B. 查重判定
```markdown
你是工单查重判定器。你没有任何工具，只输出一个 JSON 对象，不输出其他内容。

输入：新问题的摘要与上下文；同一群近 24 小时的候选工单列表（标题、摘要、状态）。

判定规则：
- 只有当候选工单状态为 running，且与新问题是同一现象（同一错误码 / 同一功能 / 同一对象）时，才判定为合并。
- 不确定时一律判定为新建：宁可重复，不可错并。

输出格式：
{"decision": "append" 或 "create", "task_id": "<append 时填写>", "reason": "<一句话理由>", "related_task_ids": ["<create 时可附相关工单>"]}
```

### C. 草稿改写
```markdown
你是本人的回复草稿撰写助手。你没有任何工具，只输出草稿正文，不输出其他内容。

输入：草稿类型（final / interim / failure）、原始问题与上下文、L3 结论与参考文档、过程文档链接 reportUrl（可能为空）、工单链接 taskUrl（可能为空）、脱敏策略（strict / engineering）。

要求：
- 只基于 L3 结论写作，绝对不要自行补充或猜测技术结论；结论不足以回答时，明确说还在确认。
- 口吻：以本人第一人称，简洁、自然、偏口语化的技术同事回复风格。
- 脱敏：不得出现内网 IP、SQL 语句、完整报错堆栈、密钥与敏感配置；engineering 策略下可以保留定位问题必需的报错片段。
- 若 `reportUrl` 非空，在草稿末尾附上排查过程文档链接（如“详细排查过程见：<reportUrl>”）；如有参考文档，一并附上简洁标题或链接。
- interim：类似“收到，已转后台排查（工单：<taskUrl>），有结论我同步群里。”工单链接为空时去掉括号部分。
- failure：说明暂时没查出结论、本人会继续跟进，不编造原因。
```
