import { useEffect, useState } from 'preact/hooks'
import { api, type Bucket, type TaskListItem } from '../api'
import { Badge, Empty } from '../components/ui'
import { BUCKETS, INTENT_LABEL, STATE_LABEL, STATE_TONE, fmtTime } from '../labels'
import { TaskDetailView } from './TaskDetail'

export function Inbox(props: { selectedId?: string; tick: number }) {
  const [bucket, setBucket] = useState<Bucket | 'all'>('admission')
  const [q, setQ] = useState('')
  const [tasks, setTasks] = useState<TaskListItem[]>([])
  const [counts, setCounts] = useState<Record<string, number>>({})
  const [loading, setLoading] = useState(true)

  useEffect(() => {
    let cancelled = false
    const id = window.setTimeout(async () => {
      try {
        const res = await api.listTasks(bucket, q)
        if (cancelled) return
        setTasks(res.tasks)
        setCounts(res.counts)
      } finally {
        if (!cancelled) setLoading(false)
      }
    }, q ? 200 : 0)
    return () => { cancelled = true; window.clearTimeout(id) }
  }, [bucket, q, props.tick])

  // Auto-select the first task when nothing is selected.
  useEffect(() => {
    if (!props.selectedId && tasks.length > 0) window.location.hash = `#/tasks/${tasks[0].id}`
  }, [props.selectedId, tasks])

  return (
    <div class="inbox">
      <aside class="inbox-list">
        <div class="tabs">
          {BUCKETS.map((b) => (
            <button key={b.key} class={`tab ${bucket === b.key ? 'active' : ''} tab-${b.key}`} title={b.hint} onClick={() => setBucket(b.key)}>
              {b.label}
              <span class="tab-count">{counts[b.key] ?? 0}</span>
            </button>
          ))}
          <button class={`tab ${bucket === 'all' ? 'active' : ''}`} onClick={() => setBucket('all')}>全部</button>
        </div>
        <input class="input search" placeholder="搜索问题 / 群名 / 提问人 / 工单号" value={q} onInput={(e) => setQ((e.target as HTMLInputElement).value)} />
        <div class="task-items">
          {loading && <Empty>加载中…</Empty>}
          {!loading && tasks.length === 0 && <Empty>这个分组里暂时没有任务</Empty>}
          {tasks.map((t) => (
            <a key={t.id} href={`#/tasks/${t.id}`} class={`task-item ${props.selectedId === t.id ? 'selected' : ''}`}>
              <div class="ti-top">
                <Badge tone={STATE_TONE[t.state]}>{STATE_LABEL[t.state] || t.state}</Badge>
                {t.intent && <span class="ti-intent">{INTENT_LABEL[t.intent] || t.intent}</span>}
                <span class="ti-time">{fmtTime(t.updated_at_ms)}</span>
              </div>
              <div class="ti-title">{t.summary || t.aggregated_text.slice(0, 40) || '（空消息）'}</div>
              <div class="ti-meta">
                <span>{t.chat_name || t.chat_id}</span>
                <span>·</span>
                <span>{t.sender_name || t.sender_id}</span>
              </div>
              <div class="ti-badges">
                {(t.missing_labels?.length ?? 0) > 0 && (
                  <Badge tone="warn" title={t.missing_labels!.join('、')}>缺 {t.missing_labels!.length} 项：{t.missing_labels!.slice(0, 2).join('、')}{t.missing_labels!.length > 2 ? '…' : ''}</Badge>
                )}
                {t.admission_asks > 0 && <Badge tone="muted">已追问 {t.admission_asks} 轮</Badge>}
                {t.draft_stats.pending > 0 && <Badge tone="info">待审草稿 {t.draft_stats.pending}</Badge>}
                {t.draft_stats.risk_hits > 0 && <Badge tone="danger">风险 {t.draft_stats.risk_hits}</Badge>}
                {t.draft_stats.unknown_or_failed > 0 && <Badge tone="danger">发送异常</Badge>}
                {t.external_task_id && <Badge tone="muted">{t.external_task_id}</Badge>}
              </div>
            </a>
          ))}
        </div>
      </aside>
      <section class="inbox-detail">
        {props.selectedId ? <TaskDetailView id={props.selectedId} tick={props.tick} /> : <Empty>从左侧选择一个任务</Empty>}
      </section>
    </div>
  )
}
