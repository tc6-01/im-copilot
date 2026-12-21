import { useState } from 'preact/hooks'
import { api, type AdmissionEvent, type Draft, type TaskDetail } from '../api'
import { DraftEditor } from '../components/DraftEditor'
import { Badge, Button, Card, PromptModal, errText, toast } from '../components/ui'
import { ADMISSION_LABEL, EVENT_LABEL, SOURCE_LABEL, fmtRelative, fmtTime } from '../labels'

const ITEM_ICON: Record<string, string> = { satisfied: '✓', partial: '△', missing: '✗' }
const ITEM_TEXT: Record<string, string> = { satisfied: '已满足', partial: '不够具体', missing: '缺失' }
const DECISION_TEXT: Record<string, string> = { dispatch: '自动派单', confirm: '待人工确认放行', ask: '追问缺失信息', handoff: '转人工处理' }

export function AdmissionPanel(props: { detail: TaskDetail; onChanged: () => void }) {
  const { task, admission_rule: rule } = props.detail
  const chk = task.admission_last
  const events = props.detail.admission_events || []
  const reminder: Draft | undefined = (props.detail.drafts || []).find((d) => d.kind === 'admission' && ['PENDING_REVIEW', 'SEND_FAILED', 'SEND_UNKNOWN', 'EXPIRED'].includes(d.state))
  const gated = ['AWAITING_INFO', 'PENDING_ADMISSION'].includes(task.state)
  const checking = task.state === 'ADMISSION_CHECKING'
  const [modal, setModal] = useState<'' | 'supplement' | 'bypass' | 'approve' | 'close'>('')

  const run = async (fn: () => Promise<unknown>, ok: string) => {
    try {
      await fn()
      toast(ok, 'ok')
      props.onChanged()
    } catch (e) {
      toast(errText(e), 'danger')
    }
  }

  const statusTone = task.admission_status === 'passed' || task.admission_status === 'bypassed' ? 'ok' : task.admission_status === 'checking' ? 'info' : 'warn'

  return (
    <Card
      class="admission"
      title={<>准入规则校验 <code class="rule-name">{task.admission_rule}</code></>}
      extra={<>
        <Badge tone={statusTone}>{ADMISSION_LABEL[task.admission_status] || '—'}</Badge>
        {rule && <span class="muted small">追问 {task.admission_asks}/{rule.max_rounds} 轮 · 校验 {task.admission_round} 次</span>}
        {task.state === 'AWAITING_INFO' && task.admission_deadline_ms > 0 && <span class="muted small">· {fmtRelative(task.admission_deadline_ms)}超时</span>}
      </>}
    >
      {checking && <div class="alert alert-info">AI 正在根据最新上下文重新校验…</div>}
      {chk?.degraded && <div class="alert alert-warn">AI 准入校验不可用，已转人工：{chk.reason}</div>}
      {chk && !chk.degraded && (
        <div class="adm-summary">
          <span>第 {chk.round} 轮校验（{chk.trigger === 'initial' ? '初次' : chk.trigger === 'manual_supplement' ? '人工补录后' : chk.trigger === 'supplement' ? '用户补充后' : '重新校验'}）</span>
          <span>置信度 <b>{Math.round(chk.confidence * 100)}%</b>{rule && chk.confidence < rule.min_confidence ? <Badge tone="warn">低于阈值 {Math.round(rule.min_confidence * 100)}%</Badge> : null}</span>
          <span>结论：<b>{DECISION_TEXT[chk.decision] || chk.decision}</b></span>
          {chk.reason && <span class="muted">· {chk.reason}</span>}
        </div>
      )}

      {chk && (
        <ul class="checklist">
          {chk.items.map((it) => (
            <li key={it.key} class={`ci ci-${it.status}`}>
              <span class="ci-icon">{ITEM_ICON[it.status]}</span>
              <div class="ci-main">
                <div class="ci-label">
                  {it.label} {!it.required && <span class="muted small">（选填）</span>}
                  <span class={`ci-status ci-status-${it.status}`}>{ITEM_TEXT[it.status]}</span>
                  {it.source && it.source !== 'llm' && <Badge tone="muted">{it.source === 'pattern' ? '规则命中' : it.source === 'attachment' ? '附件' : it.source}</Badge>}
                </div>
                {it.evidence
                  ? <div class="ci-evidence">“{it.evidence}”</div>
                  : <div class="ci-hint muted small">{rule?.items.find((r) => r.key === it.key)?.description || '未在消息中找到'}</div>}
              </div>
            </li>
          ))}
        </ul>
      )}

      {reminder && (
        <div class="adm-reminder">
          <div class="section-title">缺项提醒草稿 <span class="muted small">{rule?.ask_mode === 'auto' ? '（自动追问未成功，需人工确认）' : '（确认后发到群里，引用原消息）'}</span></div>
          <DraftEditor draft={reminder} compact onChanged={props.onChanged} />
        </div>
      )}

      {(gated || checking) && (
        <div class="adm-actions">
          <Button onClick={() => setModal('supplement')} disabled={checking}>人工补录并重检</Button>
          <Button kind="ghost" onClick={() => run(() => api.recheck(task.id), '已触发重新校验')} disabled={checking}>重新校验</Button>
          {task.state === 'PENDING_ADMISSION' && chk?.passed && <Button kind="primary" onClick={() => setModal('approve')}>确认准入，放行派单</Button>}
          <Button kind="danger" onClick={() => setModal('bypass')} disabled={checking}>跳过准入直接派单</Button>
          <Button kind="ghost" onClick={() => setModal('close')}>关闭任务</Button>
        </div>
      )}

      <div class="section-title">追问与补充记录</div>
      <Timeline events={events} />

      <PromptModal open={modal === 'supplement'} title="人工补录上下文" multiline label="补录内容（例如私聊中拿到的版本、文件链接等）" required
        placeholder="版本 co-1.8-delivery；复现：打开文件 → 导出 PDF；报错 ERR_EXPORT_TIMEOUT" confirmText="补录并重新校验"
        onClose={() => setModal('')} onConfirm={(v) => run(() => api.supplement(task.id, v), '已补录，正在重新校验')} />
      <PromptModal open={modal === 'bypass'} title="跳过准入直接派单" label="原因（会写入下游任务）" placeholder="例如：客户紧急，先派单边查边补" danger confirmText="跳过并派单"
        onClose={() => setModal('')} onConfirm={(v) => run(() => api.release(task.id, 'bypass', v), '已跳过准入并派单')}>
        {(task.admission_last?.missing?.length ?? 0) > 0 && <p class="muted">仍缺：{props.detail.missing_labels?.join('、')}。下游任务会标注这些缺项。</p>}
      </PromptModal>
      <PromptModal open={modal === 'approve'} title="确认准入通过" label="备注（可选）" confirmText="放行派单"
        onClose={() => setModal('')} onConfirm={(v) => run(() => api.release(task.id, 'approve', v), '已放行派单')} />
      <PromptModal open={modal === 'close'} title="关闭任务" label="原因" placeholder="例如：用户已自行解决" danger confirmText="关闭"
        onClose={() => setModal('')} onConfirm={(v) => run(() => api.closeTask(task.id, v), '任务已关闭')} />
    </Card>
  )
}

function Timeline(props: { events: AdmissionEvent[] }) {
  if (props.events.length === 0) return <div class="muted small">暂无记录</div>
  return (
    <ol class="timeline">
      {props.events.map((e) => (
        <li key={e.id} class={`tl tl-${e.kind}`}>
          <span class="tl-dot" />
          <div class="tl-body">
            <div class="tl-head">
              <b>{EVENT_LABEL[e.kind] || e.kind}</b>
              {e.kind === 'supplement' && <span>· {e.sender_name || e.sender_id}（{SOURCE_LABEL[e.source] || e.source}）</span>}
              {e.kind !== 'supplement' && e.source && e.source !== 'system' && <span class="muted">· {SOURCE_LABEL[e.source] || e.source}</span>}
              {e.kind === 'supplement' && <Badge tone={e.status === 'merged' ? 'ok' : e.status === 'pending' ? 'info' : 'muted'}>
                {{ merged: '已合并', pending: '待校验', ignored: '与原问题无关，已忽略', detached: '判定为新问题，已拆出' }[e.status] || e.status}
              </Badge>}
              <span class="tl-time">{fmtTime(e.created_at_ms)}</span>
            </div>
            {e.check && (
              <div class="tl-check">
                第 {e.check.round} 轮：{e.check.passed ? <Badge tone="ok">满足</Badge> : <Badge tone="warn">缺 {e.check.missing?.length ?? 0} 项</Badge>}
                {!e.check.passed && <span class="muted"> {e.check.items.filter((i) => i.required && i.status !== 'satisfied').map((i) => i.label).join('、')}</span>}
                <span class="muted"> · 置信度 {Math.round(e.check.confidence * 100)}%</span>
              </div>
            )}
            {e.text && <div class="tl-text">{e.text}</div>}
          </div>
        </li>
      ))}
    </ol>
  )
}
