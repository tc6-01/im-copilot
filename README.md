# IM Copilot

多平台智能技术支持副驾（macOS / Go 单二进制）：统一监听钉钉（`dws`）与飞书（`lark-cli`）群聊，基于路由规则将问题派发至可插拔下游执行器（如自托管 Multica、本地 Orca），支持人机协同审视台、脱敏风控，以及可选的可插拔排查过程文档输出（`ReportSink`）。

## 核心特性
- **可插拔 IM 通道（L1 `ChannelAdapter`）**：内置钉钉 `dws` 与飞书 `lark-cli` 适配器。
- **可插拔下游执行器（L3 `ExecutorPlugin`）**：内置 Multica CLI（`multica-cli` / `multica-mcp`）与 Orca CLI（`orca-cli`）适配器。
- **可选过程文档输出（S1 `ReportSink`）**：默认停留在原地，按群配置 `none | optional | auto` 输出排查过程：内置飞书文档、钉钉文档；Google Drive、石墨文档、腾讯文档统一经 Webhook 桥接。
- **派单前准入闸口（Admission Gate）**：按群/意图配置必填要素，AI 结构化校验上下文是否完整；缺项时生成追问提醒，群内补充（@、引用回复或普通消息）后自动复验，超轮次/超时转人工，审视台可人工补录、确认放行或跳过准入。
- **本地审视台与脱敏检查**：`127.0.0.1:18890` 本地 Web 控制台（Preact，`embed.FS` 内嵌）+ SQLite 持久化 + 外发前敏感信息提示；所有回复须本人审批后外发。

## 快速开始

```bash
# 1. 运行测试
go test -race ./...

# 2. 编译单二进制
go build -o ./im-copilot ./cmd/im-copilot

# 3. 准备本地配置（routing.local.yaml 已被 .gitignore 忽略）
cp routing.example.yaml routing.local.yaml
# 按实际环境编辑 routing.local.yaml

# 4. 环境与通道体检
./im-copilot doctor --config ./routing.local.yaml

# 5. 启动服务与本地审视台
./im-copilot serve --config ./routing.local.yaml

# 无需任何外部 CLI / 凭证，体验完整闭环（内置假通道、执行器、LLM 与预置场景）
./im-copilot demo
```

前端源码位于 `web/`（Preact + Vite），构建产物内嵌于 `internal/server/web/dist` 并随仓库提交；修改前端后执行 `make web`。环境要求：Go 1.26+；仅改前端时需要 Node 18+。

## 文档
- [项目介绍与接入指南](docs/onboarding-guide.md)
- [产品需求文档（PRD v3.1）](docs/PRD.md)
- [技术方案 v2.0（唯一权威的完整实现说明）](docs/technical-design.md)
- [消息准入规则（Admission Gate）设计](docs/admission-gate.md)
- [审视台前端架构与 API](docs/web-console.md)
- [设计评审与优化建议](docs/design-review.md)
