import { useEffect, useState } from 'preact/hooks'
import { api, type Draft, type HealthSnapshot, type TaskDetail } from '../api'
import { DraftEditor } from '../components/DraftEditor'
import { Badge, Button, Card, Empty, PromptModal, errText, toast } from '../components/ui'
import { DRAFT_KIND_LABEL, DRAFT_STATE_LABEL, INTENT_LABEL, STATE_LABEL, STATE_TONE, fmtTime } from '../labels'
import { AdmissionPanel } from './AdmissionPanel'

const ACTIVE_DRAFT = new Set(['PENDING_REVIEW', 'SEND_FAILED', 'SEND_UNKNOWN', 'EXPIRED', 'SENDING'])

export function TaskDetailView(props: { id: string; tick: number }) {
  const [detail, setDetail] = useState<TaskDetail | null>(null)
  const [err, setErr] = useState('')
  const [reload, setReload] = useState(0)
  const [sinks, setSinks] = useState<HealthSnapshot['sink_list']>([])

  useEffect(() => {
    let cancelled = false
    api.getTask(props.id).then((d) => { if (!cancelled) { setDetail(d); setErr('') } }).catch((e) => !cancelled && setErr(errText(e)))
    return () => { cancelled = true }
  }, [props.id, props.tick, reload])

  useEffect(() => { api.health().then((h) => setSinks(h.sink_list || [])).catch(() => {}) }, [])

  if (err) return <Empty>加载失败：{err}</Empty>
  if (!detail || detail.task.id !== props.id) return <Empty>加载中…</Empty>
  const t = detail.task
  const refresh = () => setReload((x) => x + 1)
  const drafts = (detail.drafts || []).filter((d) => d.kind !== 'admission')
  const active = drafts.filter((d) => ACTIVE_DRAFT.has(d.state))
  const history = drafts.filter((d) => !ACTIVE_DRAFT.has(d.state))

  return (
    <div class="detail">
      <header class="detail-head">
        <div class="dh-title">
          <h2>{t.summary || '（未生成摘要）'}</h2>
          <div class="dh-meta">
            <Badge tone={STATE_TONE[t.state]}>{STATE_LABEL[t.state] || t.state}</Badge>
            {t.intent && <Badge tone="info">{INTENT_LABEL[t.intent] || t.intent} · {Math.round(t.intent_confidence * 100)}%</Badge>}
            <span>{t.chat_name || t.chat_id}</span><span>·</span><span>{t.sender_name || t.sender_id}</span><span>·</span>
            <span>{fmtTime(t.created_at_ms)}</span>
            {detail.route && <span class="muted">· 路由「{detail.route.name}」</span>}
            {t.target_agent && <span class="muted">· {t.executor_id} → {t.target_agent}（{t.dispatch_mode === 'fast' ? '快' : '慢'}模式）</span>}
          </div>
        </div>
        <TaskActions detail={detail} onChanged={refresh} />
      </header>

      {t.admission_rule && <AdmissionPanel detail={detail} onChanged={refresh} />}

      <div class="split">
        <div class="split-left">
          <Card title="原始群消息上下文">
            <div class="question">{t.aggregated_text.split('\n').map((l, i) => <p key={i} class={l.startsWith('【补充') ? 'supp-line' : ''}>{l}</p>)}</div>
            {(t.attachments?.length ?? 0) > 0 && (
              <div class="attachments">
                {t.attachments!.map((a, i) => {
                  const href = a.local_path ? `/api/attachments/${a.local_path.split('/')[0]}/${a.local_path.split('/').pop()}` : ''
                  return a.type === 'image' && href
                    ? <a key={i} href={href} target="_blank"><img src={href} alt={a.name} /></a>
                    : <Badge key={i} tone="muted">📎 {a.name}</Badge>
                })}
              </div>
            )}
            {(t.context?.length ?? 0) > 0 && (
              <ul class="ctx">
                {t.context!.map((m) => (
                  <li key={m.message_id} class={m.is_follow ? 'follow' : ''}>
                    <span class="ctx-who">{m.sender.name || m.sender.user_id}{m.is_follow ? '（追加）' : ''}</span>
                    <span class="ctx-time">{fmtTime(m.created_at)}</span>
                    <div>{m.text}</div>
                  </li>
                ))}
              </ul>
            )}
          </Card>

          <Card title="下游排查轨迹" extra={t.external_task_url && <a href={t.external_task_url} target="_blank" class="link">打开原生任务 {t.external_task_id} ↗</a>}>
            {!t.external_task_id && <Empty>{t.admission_rule && !['passed', 'bypassed', 'timeout'].includes(t.admission_status) ? '准入通过后才会派发给下游执行器' : '尚未派发下游任务'}</Empty>}
            {t.external_task_id && (t.l3_steps?.length ?? 0) === 0 && !t.l3_summary && <Empty>执行器排查中，步骤会实时出现在这里…</Empty>}
            {(t.l3_steps?.length ?? 0) > 0 && (
              <ol class="steps">
                {t.l3_steps!.map((s) => (
                  <li key={s.step_no} class={`step step-${s.status || 'info'}`}>
                    <div class="step-no">{s.step_no}</div>
                    <div>
                      <div class="step-action">{s.action}{s.source && <span class="muted small"> · {s.source}</span>}</div>
                      <div class="step-finding">{s.finding}</div>
                    </div>
                  </li>
                ))}
              </ol>
            )}
            {t.l3_root_cause && <div class="conclusion"><b>根因：</b>{t.l3_root_cause}</div>}
            {t.l3_summary && <div class="conclusion"><b>结论：</b>{t.l3_summary}</div>}
            {t.l3_limitations && <div class="muted small">局限：{t.l3_limitations}</div>}
            {(t.l3_references?.length ?? 0) > 0 && <div class="refs">{t.l3_references!.map((r, i) => <a key={i} class="link" href={r.url} target="_blank">{r.title} ↗</a>)}</div>}
            {t.last_error && <div class="alert alert-danger">执行异常：{t.last_error}</div>}
          </Card>

          <ReportCard detail={detail} sinks={sinks} onChanged={refresh} />
        </div>

        <div class="split-right">
          <Card title="回复草稿与外发" extra={<span class="muted small">脱敏策略：{detail.route?.sanitize_profile || '-'}</span>}>
            {active.length === 0 && <Empty>{t.state === 'CLOSED' ? '任务已关闭' : '暂无待审草稿'}</Empty>}
            {active.map((d) => <DraftEditor key={d.id} draft={d} onChanged={refresh} showStopTracking={d.kind === 'interim'} />)}
          </Card>
          {history.length > 0 && (
            <Card title="草稿历史">
              <ul class="history">
                {history.map((d: Draft) => (
                  <li key={d.id}>
                    <Badge tone="muted">{DRAFT_KIND_LABEL[d.kind] || d.kind}</Badge>
                    <Badge tone={d.state === 'SENT' || d.state === 'COPIED' ? 'ok' : 'muted'}>{DRAFT_STATE_LABEL[d.state] || d.state}</Badge>
                    <span class="muted small">{fmtTime(d.sent_at_ms || d.created_at_ms)}</span>
                    <div class="history-text">{d.current_text}</div>
                    {d.dismiss_reason && <div class="muted small">忽略原因：{d.dismiss_reason}</div>}
                  </li>
                ))}
              </ul>
            </Card>
          )}
        </div>
      </div>
    </div>
  )
}

function TaskActions(props: { detail: TaskDetail; onChanged: () => void }) {
  const t = props.detail.task
  const [promoteOpen, setPromoteOpen] = useState(false)
  const run = async (fn: () => Promise<unknown>, ok: string) => {
    try { await fn(); toast(ok, 'ok'); props.onChanged() } catch (e) { toast(errText(e), 'danger') }
  }
  return (
    <div class="dh-actions">
      {t.state === 'AUTO_IGNORED' && <Button kind="primary" onClick={() => setPromoteOpen(true)}>捞回并派单</Button>}
      {t.state === 'TRACKING' && <Button onClick={() => run(() => api.stopTracking(t.id), '已停止跟踪')}>停止跟踪</Button>}
      {['TRACKING', 'FAILED', 'RESOLVED'].includes(t.state) && t.external_task_id && <Button kind="ghost" onClick={() => run(() => api.recreateIssue(t.id), '已重新建单')}>重新建单</Button>}
      <PromptModal open={promoteOpen} title="捞回并派单" label={`意图（可选：${props.detail.route?.intents.join(' / ')}）`} placeholder={props.detail.route?.intents[0]} confirmText="派单"
        onClose={() => setPromoteOpen(false)} onConfirm={(v) => run(() => api.promote(t.id, v || props.detail.route?.intents[0] || ''), '已派单')} />
    </div>
  )
}

function ReportCard(props: { detail: TaskDetail; sinks: HealthSnapshot['sink_list']; onChanged: () => void }) {
  const t = props.detail.task
  const ro = props.detail.route?.report_output
  const [sink, setSink] = useState(t.report_sink_id || ro?.sink || props.sinks[0]?.id || '')
  useEffect(() => { if (!sink && props.sinks[0]) setSink(props.sinks[0].id) }, [props.sinks])
  const canPublish = (t.l3_steps?.length ?? 0) > 0 || !!t.l3_summary
  return (
    <Card title="过程文档（ReportSink）" extra={<span class="muted small">模式：{{ none: '不输出（停留在原地）', optional: '可选输出', auto: '自动输出' }[t.report_mode || ro?.mode || 'none'] || t.report_mode}</span>}>
      {t.report_url && <div>已输出：<a class="link" href={t.report_url} target="_blank">{t.report_url} ↗</a></div>}
      {t.report_sink_error && <div class="alert alert-warn">上次输出失败（不影响草稿）：{t.report_sink_error}</div>}
      {props.sinks.length === 0
        ? <div class="muted small">未启用任何 ReportSink，排查过程停留在下游原生任务中。</div>
        : (
          <div class="row">
            <select class="input select" value={sink} onChange={(e) => setSink((e.target as HTMLSelectElement).value)}>
              {props.sinks.map((s) => <option key={s.id} value={s.id}>{s.id}（{s.adapter}）</option>)}
            </select>
            <Button disabled={!canPublish || !sink} title={canPublish ? '' : '下游出结论后可输出'}
              onClick={async () => { try { const r = await api.publishReport(t.id, sink); toast('已输出过程文档：' + r.url, 'ok'); props.onChanged() } catch (e) { toast(errText(e), 'danger') } }}>
              {t.report_url ? '更新过程文档' : '输出过程文档'}
            </Button>
          </div>
        )}
    </Card>
  )
}
