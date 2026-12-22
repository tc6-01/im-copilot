# IM Copilot — 架构与代码规范

macOS / Go 单二进制（纯 Go、零 CGO）多平台 IM 技术支持副驾。前端构建产物 `internal/server/web/dist` 随仓库提交并通过 `embed.FS` 内嵌，保证 `go build ./...` 无需 Node。

## 整体架构

单向数据流与职责分层：

```text
channel (dws / lark-cli)
  └─▶ engine (ingest → pipeline → admission → actions)
        ├─▶ executor (multica / orca)
        └─▶ sink (可选 ReportSink，默认停留在原地)
```

支撑包：
- `internal/model`：领域模型与任务状态常量（`state.go`）
- `internal/store`：SQLite 持久化、幂等迁移与 CAS 写入（`store.go`、`admission.go`）
- `internal/admission`：准入规则纯逻辑判定、证据/追问构造
- `internal/config`：YAML 配置加载与启动校验（含 `admission_rules`）
- `internal/server`：REST API、SSE 推送与 `embed.FS` 静态托管（`api_tasks.go`、`static.go`）
- `internal/sanitize`：外发前敏感信息扫描与高亮
- `internal/llm`：无工具结构化 JSON 调用封装
- `internal/demo`：`im-copilot demo` 本地假依赖闭环演示（无需真实 IM / Multica）
- `web/`：Preact + TypeScript + Vite 前端源码（构建产物输出至 `internal/server/web/dist`）

## 核心不变量

1. **状态跃迁走 CAS**：新增或修改的状态跃迁一律使用 Store 的 `TransitionState` / `SaveTaskIfState`（冲突时 HTTP 返回 409）；准入闸口已全量使用，存量 `SaveTask` 路径的迁移清单见 `docs/technical-design.md` §3.8 / §11。
2. **准入判定 fail-closed**：准入是否通过由代码按必填项逐项重算，不采信 LLM 返回的 `passed` 字段；LLM 异常一律转人工，禁止静默放行。
3. **外发必须脱敏且人工审批**：对外发群消息经过 `sanitize` 检查与人工确认；唯一例外是 `ask_mode: auto` 的缺项提醒，命中脱敏即回退人工确认。
4. **配置与凭证最小暴露**：`/api/config` 只返回插件配置键名，不返回值；保持 `routing.local.yaml`、二进制、数据库和真实密钥在 `.gitignore` 中。
5. **不吞持久化错误**：新代码的状态/数据写入错误必须记录日志并暴露到任务错误字段或事件流，不要再新增 `_ =` 忽略；存量调用的统一收敛见 `docs/design-review.md` P0-7。

## 代码规范

- **Go**：
  - 按职责拆小文件，沿用 `internal/engine/` 模式（`engine` / `ingest` / `pipeline` / `admission` / `actions` / `helpers`），避免单文件膨胀。
  - I/O、CLI 调用与后台循环显式传递 `context.Context`；测试优先表驱动并覆盖并发/CAS 边界。
  - 提交前运行 `go build ./... && go test -race ./...`（与 `Makefile` 一致）。
- **前端（`web/`）**：
  - Preact + TypeScript 严格类型；界面状态同步走现有 REST + SSE。
  - 修改 `web/` 后执行 `make web`，一并提交 `internal/server/web/dist` 产物。
- **提交与 PR**：
  - 遵循 Conventional Commits（`feat:` / `fix:` / `docs:`）；每个提交保持单一职责，可直接独立评审。

## 参考文档（按需阅读）

- 改准入规则 / 状态机 / 多轮补充归并 → `docs/admission-gate.md`
- 改前端审视台 / REST API / SSE → `docs/web-console.md`
- 查已知 P0/P1 优化项 → `docs/design-review.md`
- **完整实现总览（唯一权威：Schema、状态机、API、已实现 vs 路线图）** → `docs/technical-design.md`
- 查需求背景与接入步骤 → `docs/PRD.md`、`docs/onboarding-guide.md`
