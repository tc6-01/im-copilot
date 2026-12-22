import { useEffect, useState } from 'preact/hooks'
import { api, type AdmissionCheck, type ConfigView, type Health, type HealthSnapshot } from '../api'
import { Badge, Button, Card, Empty, errText } from '../components/ui'
import { INTENT_LABEL, RULE_LABEL, fmtTime } from '../labels'

function HealthRow(props: { name: string; adapter?: string; h?: Health }) {
  const ok = props.h?.ok
  return (
    <li class="hrow">
      <span class={`hdot ${ok ? 'ok' : props.h ? 'bad' : 'unknown'}`} />
      <b>{props.name}</b>
      {props.adapter && <span class="muted small">{props.adapter}</span>}
      <span class="hreason">{ok ? '正常' : props.h ? props.h.reason || '异常' : '未检查'}</span>
    </li>
  )
}

export function RulesStatus(props: { tick: number }) {
  const [cfg, setCfg] = useState<ConfigView | null>(null)
  const [health, setHealth] = useState<HealthSnapshot | null>(null)
  const [checking, setChecking] = useState(false)
  const [err, setErr] = useState('')

  const runDoctor = async () => {
    setChecking(true)
    try { setHealth(await api.health()) } catch (e) { setErr(errText(e)) } finally { setChecking(false) }
  }
  useEffect(() => { api.config().then(setCfg).catch((e) => setErr(errText(e))) }, [])
  useEffect(() => { runDoctor() }, [props.tick === 0])

  if (err) return <Empty>加载失败：{err}</Empty>
  if (!cfg) return <Empty>加载中…</Empty>
  const adapterOf = (list: { id: string; adapter: string }[] | null, id: string) => list?.find((x) => x.id === id)?.adapter

  return (
    <div class="rules">
      <Card title="运行体检（doctor）" extra={<Button small onClick={runDoctor} disabled={checking}>{checking ? '检查中…' : '重新体检'}</Button>}>
        <div class="health-grid">
          <div><div class="section-title">IM 通道</div><ul>{cfg.channels.map((c) => <HealthRow key={c.id} name={c.id} adapter={c.adapter} h={health?.channels[c.id]} />)}</ul></div>
          <div><div class="section-title">下游执行器</div><ul>{cfg.executors.map((c) => <HealthRow key={c.id} name={c.id} adapter={c.adapter} h={health?.executors[c.id]} />)}</ul></div>
          <div><div class="section-title">过程文档 ReportSink</div>
            {(cfg.report_sinks?.length ?? 0) === 0 ? <div class="muted small">未配置</div> : <ul>{cfg.report_sinks!.map((c) => <HealthRow key={c.id} name={c.id} adapter={c.adapter + (c.enabled ? '' : '（未启用）')} h={health?.sinks[c.id]} />)}</ul>}
          </div>
          <div><div class="section-title">LLM</div><ul><HealthRow name="triage / admission / rewrite" h={health?.llm} /></ul></div>
        </div>
        {(health?.checkpoints?.length ?? 0) > 0 && (
          <div class="checkpoints muted small">
            渠道断点：{health!.checkpoints!.map((c) => `${c.channel_id} 最后事件 ${fmtTime(c.last_event_at_ms)}`).join('；')}
          </div>
        )}
      </Card>

      <Card title="群路由与意图分发" extra={<span class="muted small">配置版本 {cfg.version} · 全局默认准入规则：{String(cfg.defaults.admission_rule || '无')}</span>}>
        <table class="table">
          <thead><tr><th>路由</th><th>群</th><th>意图</th><th>执行器 → Agent</th><th>模式</th><th>准入规则</th><th>过程文档</th><th>脱敏</th></tr></thead>
          <tbody>
            {cfg.routes.map((r) => (r.intents || [{ intent: '-', executor: '-', target_agent: '-', mode: '-', admission_rule: '', report_mode: '-', report_sink: '' }]).map((d, i) => (
              <tr key={r.name + d.intent}>
                {i === 0 && <td rowSpan={r.intents?.length || 1}><b>{r.name}</b></td>}
                {i === 0 && <td rowSpan={r.intents?.length || 1}>{r.chats.map((c) => <div key={c.chat_id} class="small"><span class="muted">{c.channel}</span> {c.chat_id}</div>)}</td>}
                <td>{INTENT_LABEL[d.intent] || d.intent}</td>
                <td>{d.executor} <span class="muted">→</span> {d.target_agent} <span class="muted small">{adapterOf(cfg.executors, d.executor)}</span></td>
                <td>{d.mode === 'fast' ? '快' : '慢'}</td>
                <td>{d.admission_rule ? <Badge tone="warn">{d.admission_rule}</Badge> : <span class="muted">不校验</span>}</td>
                <td>{d.report_mode}{d.report_sink ? ` · ${d.report_sink}` : ''}</td>
                {i === 0 && <td rowSpan={r.intents?.length || 1}>{r.sanitize_profile}</td>}
              </tr>
            )))}
          </tbody>
        </table>
      </Card>

      <div class="rule-cards">
        {Object.entries(cfg.admission_rules || {}).map(([name, rule]) => (
          <Card key={name} title={<>准入规则 <code class="rule-name">{name}</code></>} extra={<span class="muted small">{rule.description}</span>}>
            <div class="rule-policy">
              <span>最多追问 <b>{rule.max_rounds}</b> 轮</span>
              <span>追问方式 <b>{rule.ask_mode === 'auto' ? '自动发群' : '审视台确认后发'}</b></span>
              <span>通过后 <b>{rule.on_pass === 'auto' ? '自动派单' : '人工确认放行'}</b></span>
              <span>置信度阈值 <b>{Math.round(rule.min_confidence * 100)}%</b></span>
              <span>超时 <b>{rule.timeout_min} 分钟</b> → <b>{{ manual: '转人工', dispatch: '带缺项派单', close: '关闭' }[rule.on_timeout]}</b></span>
              <span>补充拉取间隔 <b>{rule.poll_interval_sec}s</b></span>
            </div>
            <table class="table table-compact">
              <thead><tr><th>要素</th><th>必填</th><th>判定说明</th><th>快速通道</th></tr></thead>
              <tbody>
                {rule.items.map((it) => (
                  <tr key={it.key}>
                    <td><b>{it.label}</b> <span class="muted small">{it.key}</span></td>
                    <td>{it.required === false ? '选填' : '必填'}</td>
                    <td>{it.description}{it.examples?.length ? <div class="muted small">例：{it.examples.join(' / ')}</div> : null}</td>
                    <td class="small">{it.satisfied_by_attachment && <Badge tone="muted">有附件即满足</Badge>}{it.patterns?.map((p) => <code key={p} class="pattern">{p}</code>)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </Card>
        ))}
      </div>

      {Object.keys(cfg.admission_rules || {}).length > 0 && <DryRun rules={Object.keys(cfg.admission_rules || {})} />}

      <Card title="脱敏策略">
        <div class="profiles">
          {Object.entries(cfg.sanitize_profiles).map(([name, p]) => (
            <div key={name}><b>{name}</b>：{(p.warn || []).map((w) => <Badge key={w} tone="danger">{RULE_LABEL[w] || w}</Badge>)}
              {(p.allow_hosts?.length ?? 0) > 0 && <span class="muted small"> 白名单域名：{p.allow_hosts!.join('、')}</span>}</div>
          ))}
        </div>
        <div class="muted small config-hint">配置以 <code>routing.yaml</code> 为唯一来源（含密钥引用），审视台只读展示；修改后执行 <code>im-copilot validate</code> 再重启服务。插件 config 仅展示键名，不回显值。</div>
      </Card>
    </div>
  )
}

function DryRun(props: { rules: string[] }) {
  const [rule, setRule] = useState(props.rules[0])
  const [text, setText] = useState('企业空间上传文件一直报 507，帮忙看看')
  const [res, setRes] = useState<{ check: AdmissionCheck; decision: string } | null>(null)
  const [err, setErr] = useState('')
  return (
    <Card title="准入规则试跑" extra={<span class="muted small">输入一段群消息，查看 AI 准入判定与追问话术（不落库、不发群）</span>}>
      <div class="row">
        <select class="input select" value={rule} onChange={(e) => setRule((e.target as HTMLSelectElement).value)}>
          {props.rules.map((r) => <option key={r} value={r}>{r}</option>)}
        </select>
        <Button kind="primary" onClick={async () => { try { setErr(''); setRes(await api.dryRun(rule, text)) } catch (e) { setErr(errText(e)) } }}>试跑</Button>
      </div>
      <textarea class="input" rows={3} value={text} onInput={(e) => setText((e.target as HTMLTextAreaElement).value)} />
      {err && <div class="alert alert-danger">{err}</div>}
      {res && (
        <div class="dry-result">
          <div>结论：<Badge tone={res.check.passed ? 'ok' : 'warn'}>{res.check.passed ? '满足准入' : '不满足'}</Badge> 下一步：<b>{{ dispatch: '自动派单', confirm: '人工确认放行', ask: '追问', handoff: '转人工' }[res.decision]}</b>
            {res.check.degraded && <span class="muted"> · {res.check.reason}</span>}</div>
          <ul class="checklist">{res.check.items.map((it) => <li key={it.key} class={`ci ci-${it.status}`}><span class="ci-icon">{{ satisfied: '✓', partial: '△', missing: '✗' }[it.status]}</span><div class="ci-main"><div class="ci-label">{it.label}</div>{it.evidence && <div class="ci-evidence">“{it.evidence}”</div>}</div></li>)}</ul>
          {res.check.question && <div class="question-preview"><div class="section-title">追问话术</div>{res.check.question}</div>}
        </div>
      )}
    </Card>
  )
}
