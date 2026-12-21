import { useEffect, useMemo, useState } from 'preact/hooks'
import { ApiError, api, type Draft, type SanitizeHit } from '../api'
import { DRAFT_KIND_LABEL, DRAFT_STATE_LABEL, RULE_LABEL, fmtRelative, fmtTime } from '../labels'
import { Badge, Button, PromptModal, errText, toast } from './ui'

const EDITABLE = new Set(['PENDING_REVIEW', 'SEND_FAILED', 'EXPIRED'])

/** Render text with sanitize hits highlighted (hit offsets are rune offsets from Go). */
export function Highlighted(props: { text: string; hits: SanitizeHit[] | null }) {
  const runes = useMemo(() => Array.from(props.text), [props.text])
  const hits = [...(props.hits || [])].sort((a, b) => a.start - b.start)
  const out: preact.JSX.Element[] = []
  let pos = 0
  hits.forEach((h, i) => {
    if (h.start < pos) return
    if (h.start > pos) out.push(<span key={`t${i}`}>{runes.slice(pos, h.start).join('')}</span>)
    out.push(<mark key={`h${i}`} class="hit" title={RULE_LABEL[h.rule] || h.rule}>{runes.slice(h.start, h.end).join('')}</mark>)
    pos = h.end
  })
  if (pos < runes.length) out.push(<span key="tail">{runes.slice(pos).join('')}</span>)
  return <div class="highlighted">{out}</div>
}

export function DraftEditor(props: { draft: Draft; onChanged: () => void; compact?: boolean; showStopTracking?: boolean }) {
  const d = props.draft
  const [text, setText] = useState(d.current_text)
  const [hits, setHits] = useState<SanitizeHit[] | null>(d.sanitize_hits)
  const [confirmHits, setConfirmHits] = useState<SanitizeHit[] | null>(null)
  const [dismissOpen, setDismissOpen] = useState(false)
  const editable = EDITABLE.has(d.state)

  useEffect(() => { setText(d.current_text); setHits(d.sanitize_hits) }, [d.id, d.current_text])

  // Live sanitize preview while editing.
  useEffect(() => {
    if (!editable) return
    const id = window.setTimeout(async () => {
      try {
        const r = await api.previewSanitize(d.id, text)
        setHits(r.hits)
      } catch { /* preview is best-effort */ }
    }, 300)
    return () => window.clearTimeout(id)
  }, [text, d.id, editable])

  const send = async (confirm: boolean) => {
    try {
      const r = await api.sendDraft(d.id, text, confirm)
      toast(r.state === 'SENT' ? '已发送到群聊' : `发送结果：${DRAFT_STATE_LABEL[r.state] || r.state}`, r.state === 'SENT' ? 'ok' : 'danger')
      setConfirmHits(null)
      props.onChanged()
    } catch (e) {
      if (e instanceof ApiError && e.status === 409 && e.body?.error === 'WARN_CONFIRMATION_REQUIRED') {
        setConfirmHits(e.body.hits)
        return
      }
      toast(errText(e), 'danger')
    }
  }

  const copy = async () => {
    try {
      await navigator.clipboard?.writeText(text)
    } catch { /* clipboard may be unavailable; still record */ }
    await api.markCopied(d.id, text)
    toast('已复制，并记录为人工外发', 'ok')
    props.onChanged()
  }

  return (
    <div class={`draft ${props.compact ? 'draft-compact' : ''}`}>
      <div class="draft-head">
        <Badge tone={d.kind === 'admission' ? 'warn' : 'info'}>{DRAFT_KIND_LABEL[d.kind] || d.kind}</Badge>
        <Badge tone={d.state === 'PENDING_REVIEW' ? 'info' : d.state.startsWith('SEND_') ? 'danger' : 'muted'}>{DRAFT_STATE_LABEL[d.state] || d.state}</Badge>
        <span class="muted small">生成于 {fmtTime(d.created_at_ms)}{d.state === 'PENDING_REVIEW' ? ` · ${fmtRelative(d.expires_at_ms)}过期` : ''}</span>
        {d.edited && <span class="muted small">· 已人工修改</span>}
      </div>
      {editable ? (
        <textarea class="input draft-text" rows={props.compact ? 4 : 7} value={text} onInput={(e) => setText((e.target as HTMLTextAreaElement).value)} />
      ) : (
        <div class="draft-readonly">{d.current_text}</div>
      )}
      {(hits?.length ?? 0) > 0 && (
        <div class="risk">
          <div class="risk-title">⚠ 脱敏风控命中 {hits!.length} 处（策略：{d.sanitize_profile}）</div>
          <Highlighted text={text} hits={hits} />
          <div class="risk-tags">
            {hits!.map((h, i) => <Badge key={i} tone="danger">{RULE_LABEL[h.rule] || h.rule}：{h.match}</Badge>)}
          </div>
        </div>
      )}
      {d.send_error && <div class="alert alert-danger">发送错误：{d.send_error}</div>}
      <div class="draft-actions">
        {editable && <Button kind="primary" onClick={() => send(false)} disabled={!text.trim()}>{d.kind === 'admission' ? '发送缺项提醒' : '确认外发'}</Button>}
        {editable && <Button onClick={copy}>复制并标记已外发</Button>}
        {editable && <Button kind="ghost" onClick={() => setDismissOpen(true)}>忽略</Button>}
        {d.state === 'SEND_UNKNOWN' && <Button kind="primary" onClick={async () => { await api.resolveUnknown(d.id, true); props.onChanged() }}>群里已看到，标记已发送</Button>}
        {d.state === 'SEND_UNKNOWN' && <Button onClick={async () => { await api.resolveUnknown(d.id, false); props.onChanged() }}>没发出去，标记失败</Button>}
      </div>

      <PromptModal open={!!confirmHits} title="外发前确认敏感信息" confirmText="我已确认，继续发送" danger onClose={() => setConfirmHits(null)} onConfirm={() => send(true)}>
        <p class="muted">草稿中仍包含以下可能敏感的内容，确认可以发到群里吗？</p>
        <div class="risk-tags">{confirmHits?.map((h, i) => <Badge key={i} tone="danger">{RULE_LABEL[h.rule] || h.rule}：{h.match}</Badge>)}</div>
      </PromptModal>
      <PromptModal open={dismissOpen} title="忽略这条草稿" label="忽略原因（必填）" placeholder="例如：已私聊回复 / 问题已自行解决" required
        onClose={() => setDismissOpen(false)}
        onConfirm={async (reason) => { await api.dismissDraft(d.id, reason, !!props.showStopTracking); toast('已忽略'); props.onChanged() }} />
    </div>
  )
}
