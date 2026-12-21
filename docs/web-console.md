# 审视台前端架构

> 本文是前端专题；REST / SSE 契约（字段、错误码）的权威定义见 [`technical-design.md`](technical-design.md) §9。

## 技术选型
- **Preact 10 + TypeScript + Vite 5**：产物 JS 约 46 KB / CSS 约 12 KB（gzip 后合计约 21 KB），无运行时依赖服务；源码在 `web/`。
- 构建产物输出到 `internal/server/web/dist`，由 `internal/server/static.go` 以 `//go:embed all:web/dist` 内嵌 —— **dist 随仓库提交**，`go build` 无需 Node，单二进制开箱即用；改前端后执行 `make web`。
- 路由：hash 路由（`#/tasks/{id}`、`#/rules`），服务端对未知路径回落 `index.html`。
- 实时：`EventSource('/api/events')`，监听 `task_upserted / draft_upserted / admission_updated / health_changed`，250ms 合并刷新；断线 3s 重连，顶栏显示连接状态。
- 前端不维护业务状态机：所有状态以服务端为准，操作后重新拉取。

## 页面
| 视图 | 组件 | 内容 |
| --- | --- | --- |
| 工作台 / 收件箱 | `views/Inbox.tsx` | 分组：待补充信息 / 待审视 / 执行中 / 已发送 / 已忽略 / 全部；搜索；角标：缺项、追问轮次、待审草稿、脱敏风险、发送异常、下游工单号 |
| 准入校验面板 | `views/AdmissionPanel.tsx` | 命中规则、轮次/超时、置信度与结论；必填项 Checklist（已满足/不够具体/缺失 + 证据 + 来源）；缺项提醒草稿（可编辑、脱敏、发送/复制/忽略）；人工补录并重检 / 重新校验 / 确认放行 / 跳过准入 / 关闭；追问与补充时间线 |
| 双栏审视 | `views/TaskDetail.tsx` | 左：原始消息（补充高亮）、附件、群上下文、下游排查步骤、根因/结论、原生任务链接、ReportSink 输出；右：草稿编辑、脱敏命中高亮、确认外发（409 二次确认）、复制标记、忽略、发送未知裁决、草稿历史 |
| 规则与运行状态 | `views/RulesStatus.tsx` | doctor 体检（通道/执行器/ReportSink/LLM）与断点；路由 × 意图分发表（生效的准入规则与文档模式）；准入规则卡片；规则试跑；脱敏策略 |

## 新增 / 对齐的 API

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/tasks?bucket=&q=&limit=` | 收件箱列表 + 分组计数（含草稿统计与缺项标签） |
| GET | `/api/tasks/{id}` | 任务详情：任务、全部草稿、准入时间线、命中规则、路由生效配置 |
| POST | `/api/tasks/{id}/admission/supplement` | 人工补录并重检 |
| POST | `/api/tasks/{id}/admission/recheck` | 重新校验 |
| POST | `/api/tasks/{id}/admission/release` | `approve` 确认放行 / `bypass` 跳过准入 |
| POST | `/api/tasks/{id}/close` | 关闭任务（作废未决草稿） |
| POST | `/api/admission/dry-run` | 准入规则试跑（不落库） |
| GET | `/api/config` | 只读配置视图（插件 config 只回显键名，不回显值） |
| — | 既有 | `/api/events`、`/api/drafts*`、`/api/tasks/ignored`、`/api/tasks/{id}/promote` / `recreate-issue` / `publish-report` / `stop-tracking`、`/api/attachments/{task_id}/{file}`、`/api/health` 保持不变 |

## 本地开发
```bash
./im-copilot demo            # 内置假通道/执行器/LLM + 预置场景，127.0.0.1:18890
cd web && npm i && npm run dev   # Vite 5173，/api 代理到 18890
# 模拟群消息（仅 demo 模式提供此接口；非 @ 消息会被准入补充拉取器捕获）
curl -XPOST 127.0.0.1:18890/api/demo/message -d '{"chat_id":"cid_support","user_id":"u_zhang","name":"张三","text":"日志 ERR_UPLOAD_507","mention":false}'
```
