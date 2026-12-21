# IM Copilot

多平台智能技术支持副驾（macOS / Go 单二进制）：统一监听钉钉（`dws`）与飞书（`lark-cli`）群聊，基于路由规则将问题派发至可插拔下游执行器（如私有化 Multica），支持人机协同审视台、脱敏风控，以及可选的可插拔排查过程文档输出（`ReportSink`）。

## 核心特性
- **可插拔 IM 通道（L1 `ChannelAdapter`）**：内置钉钉 `dws` 与飞书 `lark-cli` 适配器。
- **可插拔下游执行器（L3 `ExecutorPlugin`）**：内置私有化 Multica CLI 适配器（兼容 Multica v0.15+ CLI / v0.17+ 服务端 Schema）。
- **可选过程文档输出（S1 `ReportSink`）**：默认停留在原地，按群配置 `none | optional | auto` 输出排查过程至飞书文档、钉钉文档、Google Drive、石墨文档、腾讯文档或 Webhook。
- **本地审视台与脱敏检查**：`127.0.0.1:18890` 本地 Web 审视台 + SQLite 持久化 + 外发前敏感信息提示。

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
```

## 文档
- [项目介绍与接入指南](docs/onboarding-guide.md)
- [产品需求文档（PRD v3.1）](docs/PRD.md)
- [技术架构方案（v1.0）](docs/technical-design.md)
