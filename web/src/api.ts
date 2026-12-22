// Typed client for internal/server. Keep in sync with internal/model and internal/server/api_tasks.go.

export type Sender = { user_id: string; name: string }
export type Attachment = { type: string; key: string; name: string; local_path?: string }
export type ContextMessage = { message_id: string; sender: Sender; text: string; created_at: number; is_follow?: boolean; files?: Attachment[] }
export type SanitizeHit = { rule: string; match: string; start: number; end: number }
export type Step = { step_no: number; action: string; source?: string; finding: string; status?: string }
export type Ref = { title: string; url: string }

export type AdmissionItem = { key: string; label: string; required: boolean; status: 'satisfied' | 'partial' | 'missing'; evidence?: string; source?: string }
export type AdmissionCheck = {
  round: number; trigger: string; rule_name: string; passed: boolean; confidence: number
  items: AdmissionItem[]; missing: string[] | null; question?: string; reason?: string; degraded?: boolean
  unrelated_supplement_ids?: string[]; decision: string; created_at_ms: number
}
export type AdmissionEvent = {
  id: string; task_id: string; kind: string; status: string; source: string; message_id?: string
  sender_id?: string; sender_name?: string; text?: string; check?: AdmissionCheck; created_at_ms: number
}

export type Task = {
  id: string; channel_id: string; chat_id: string; chat_name: string; thread_id: string
  sender_id: string; sender_name: string; anchor_message_id: string; route_name: string; state: string
  aggregated_text: string; context: ContextMessage[] | null; attachments: Attachment[] | null
  intent: string; intent_confidence: number; summary: string; keywords: string[] | null
  executor_id: string; target_agent: string; dispatch_mode: string; dedup_decision: string
  external_task_id: string; external_task_url: string
  l3_summary: string; l3_root_cause: string; l3_steps: Step[] | null; l3_limitations: string; l3_references: Ref[] | null
  report_mode: string; report_sink_id: string; report_url: string; report_sink_error: string
  admission_rule: string; admission_status: string; admission_asks: number; admission_round: number
  admission_last?: AdmissionCheck; admission_deadline_ms: number; reminder_message_id: string
  last_error: string; created_at_ms: number; updated_at_ms: number
}
export type DraftStats = { pending: number; risk_hits: number; sent: number; unknown_or_failed: number }
export type TaskListItem = Task & { bucket: Bucket; draft_stats: DraftStats; missing_labels: string[] | null }

export type Draft = {
  id: string; task_id: string; kind: string; state: string; generated_text: string; current_text: string
  sanitize_profile: string; sanitize_hits: SanitizeHit[] | null; edited: boolean; dismiss_reason: string
  sent_message_id: string; sent_at_ms: number; send_error: string; expires_at_ms: number; created_at_ms: number
}

export type AdmissionRequirement = { key: string; label: string; description: string; examples?: string[]; required: boolean | null; satisfied_by_attachment: boolean; patterns?: string[] }
export type AdmissionRule = {
  description: string; items: AdmissionRequirement[]; min_confidence: number; max_rounds: number
  ask_mode: string; on_pass: string; timeout_min: number; on_timeout: string; poll_interval_sec: number
}
export type TaskDetail = {
  task: Task; bucket: Bucket; drafts: Draft[] | null; admission_events: AdmissionEvent[] | null; missing_labels: string[] | null
  admission_rule?: AdmissionRule
  route?: { name: string; sanitize_profile: string; intents: string[]; report_output: { mode: string; sink: string } }
}

export type Health = { ok: boolean; reason?: string }
export type HealthSnapshot = {
  channels: Record<string, Health>; executors: Record<string, Health>; sinks: Record<string, Health>
  sink_list: { id: string; adapter: string }[]; llm: Health
  checkpoints: { channel_id: string; last_event_at_ms: number; health_ok: boolean; health_reason: string; updated_at_ms: number }[] | null
}
export type PluginView = { id: string; adapter: string; enabled: boolean; config_keys: string[] }
export type ConfigView = {
  version: string; defaults: Record<string, unknown>
  channels: PluginView[]; executors: PluginView[]; report_sinks: PluginView[] | null
  sanitize_profiles: Record<string, { warn: string[] | null; allow_hosts: string[] | null }>
  admission_rules: Record<string, AdmissionRule> | null
  routes: { name: string; chats: { channel: string; chat_id: string }[]; sanitize_profile: string; interim_with_task_url: boolean
    intents: { intent: string; executor: string; target_agent: string; mode: string; admission_rule: string; report_mode: string; report_sink: string }[] | null }[]
}

export type Bucket = 'admission' | 'review' | 'running' | 'sent' | 'ignored'

export class ApiError extends Error {
  constructor(public status: number, public body: any) {
    super(body?.error || `HTTP ${status}`)
  }
}

async function req<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: body !== undefined ? { 'Content-Type': 'application/json' } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  })
  const text = await res.text()
  const data = text ? JSON.parse(text) : null
  if (!res.ok) throw new ApiError(res.status, data)
  return data as T
}

export const api = {
  listTasks: (bucket: string, q: string) =>
    req<{ tasks: TaskListItem[]; counts: Record<Bucket, number> }>('GET', `/api/tasks?bucket=${encodeURIComponent(bucket)}&q=${encodeURIComponent(q)}`),
  getTask: (id: string) => req<TaskDetail>('GET', `/api/tasks/${id}`),
  supplement: (id: string, text: string) => req<Task>('POST', `/api/tasks/${id}/admission/supplement`, { text, operator: '审视台' }),
  recheck: (id: string) => req<Task>('POST', `/api/tasks/${id}/admission/recheck`, {}),
  release: (id: string, mode: 'approve' | 'bypass', reason: string) => req<Task>('POST', `/api/tasks/${id}/admission/release`, { mode, reason }),
  closeTask: (id: string, reason: string) => req<Task>('POST', `/api/tasks/${id}/close`, { reason }),
  promote: (id: string, intent: string) => req<Task>('POST', `/api/tasks/${id}/promote`, { intent }),
  recreateIssue: (id: string) => req<Task>('POST', `/api/tasks/${id}/recreate-issue`, {}),
  stopTracking: (id: string) => req<Task>('POST', `/api/tasks/${id}/stop-tracking`, {}),
  publishReport: (id: string, sinkId: string) => req<{ url: string }>('POST', `/api/tasks/${id}/publish-report`, { sink_id: sinkId }),
  previewSanitize: (draftId: string, text: string) => req<{ hits: SanitizeHit[] | null }>('POST', `/api/drafts/${draftId}/preview-sanitize`, { text }),
  sendDraft: (draftId: string, text: string, confirmWarn: boolean) => req<Draft>('POST', `/api/drafts/${draftId}/send`, { text, confirm_warn: confirmWarn }),
  markCopied: (draftId: string, text: string) => req<Draft>('POST', `/api/drafts/${draftId}/mark-copied`, { text }),
  dismissDraft: (draftId: string, reason: string, stopTracking: boolean) => req<Draft>('POST', `/api/drafts/${draftId}/dismiss`, { reason, stop_tracking: stopTracking }),
  resolveUnknown: (draftId: string, markSent: boolean) => req<Draft>('POST', `/api/drafts/${draftId}/resolve-unknown`, { mark_sent: markSent }),
  health: () => req<HealthSnapshot>('GET', '/api/health'),
  config: () => req<ConfigView>('GET', '/api/config'),
  dryRun: (rule: string, text: string) => req<{ check: AdmissionCheck; decision: string }>('POST', '/api/admission/dry-run', { rule, text }),
}

/** Subscribe to server-sent events; returns an unsubscribe function. Reconnects automatically. */
export function subscribe(onEvent: (type: string) => void, onStatus: (connected: boolean) => void): () => void {
  let es: EventSource | null = null
  let closed = false
  let retry: number | undefined
  const connect = () => {
    es = new EventSource('/api/events')
    es.addEventListener('connected', () => onStatus(true))
    for (const t of ['task_upserted', 'draft_upserted', 'admission_updated', 'health_changed']) {
      es.addEventListener(t, () => onEvent(t))
    }
    es.onerror = () => {
      onStatus(false)
      es?.close()
      if (!closed) retry = window.setTimeout(connect, 3000)
    }
  }
  connect()
  return () => {
    closed = true
    window.clearTimeout(retry)
    es?.close()
  }
}
