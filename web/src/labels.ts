import type { Bucket } from './api'

export const BUCKETS: { key: Bucket; label: string; hint: string }[] = [
  { key: 'admission', label: '待补充信息', hint: '准入未通过 / 待放行' },
  { key: 'review', label: '待审视', hint: '有待审核的回复草稿' },
  { key: 'running', label: '执行中', hint: '下游执行器排查中' },
  { key: 'sent', label: '已发送', hint: '已外发或已复制' },
  { key: 'ignored', label: '已忽略', hint: '自动忽略 / 关闭未外发' },
]

export const STATE_LABEL: Record<string, string> = {
  AGGREGATING: '聚合中', TRIAGING: '分类中', ADMISSION_CHECKING: '准入校验中', AWAITING_INFO: '待补充信息',
  PENDING_ADMISSION: '待人工放行', DISPATCHING: '派单中', RUNNING: '执行中', TRACKING: '跟踪中',
  RESOLVED: '已出结论', FAILED: '排查失败', MANUAL: '待人工回复', AUTO_IGNORED: '已自动忽略', CLOSED: '已关闭',
}

export const STATE_TONE: Record<string, string> = {
  AWAITING_INFO: 'warn', PENDING_ADMISSION: 'warn', ADMISSION_CHECKING: 'info', FAILED: 'danger', MANUAL: 'warn',
  RESOLVED: 'ok', CLOSED: 'muted', AUTO_IGNORED: 'muted', RUNNING: 'info', TRACKING: 'info', DISPATCHING: 'info',
}

export const ADMISSION_LABEL: Record<string, string> = {
  checking: '校验中', missing: '缺项待补充', needs_human: '需人工裁决', passed: '准入通过', bypassed: '已跳过准入', timeout: '等待超时',
}

export const INTENT_LABEL: Record<string, string> = {
  incident_debug: '故障排查', doc_consult: '文档咨询', data_query: '数据查询', other: '其他', no_action: '无需处理',
}

export const DRAFT_KIND_LABEL: Record<string, string> = {
  admission: '缺项提醒', interim: '过渡回复', final: '结论回复', failure: '失败回复', manual: '人工回复',
}

export const DRAFT_STATE_LABEL: Record<string, string> = {
  PENDING_REVIEW: '待审核', SENDING: '发送中', SENT: '已发送', SEND_FAILED: '发送失败', SEND_UNKNOWN: '发送结果未知',
  COPIED: '已复制', DISMISSED: '已忽略', SUPERSEDED: '已替代', EXPIRED: '已过期',
}

export const EVENT_LABEL: Record<string, string> = {
  check: 'AI 准入校验', reminder_drafted: '生成缺项提醒', reminder_sent: '缺项提醒已发出', supplement: '用户补充',
  released: '放行派单', handoff: '转人工', timeout: '等待超时', closed: '已关闭',
}

export const SOURCE_LABEL: Record<string, string> = {
  mention: '群内 @', poll: '群内消息', manual: '审视台补录', system: '系统', human: '人工', send: '审视台发送', copied: '人工复制外发',
}

export const RULE_LABEL: Record<string, string> = {
  private_ip: '内网 IP', secret: '密钥/凭证', sql: 'SQL 语句', stack_trace: '报错堆栈', internal_hostname: '内部域名', db_table: '数据表名',
}

export function fmtTime(ms: number): string {
  if (!ms) return '-'
  const d = new Date(ms)
  const now = new Date()
  const hm = d.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })
  if (d.toDateString() === now.toDateString()) return hm
  return `${d.getMonth() + 1}-${d.getDate()} ${hm}`
}

export function fmtRelative(ms: number): string {
  if (!ms) return '-'
  const diff = ms - Date.now()
  const abs = Math.abs(diff)
  const m = Math.round(abs / 60000)
  const text = m < 1 ? '不到 1 分钟' : m < 60 ? `${m} 分钟` : `${Math.round(m / 60)} 小时`
  return diff >= 0 ? `${text}后` : `${text}前`
}
