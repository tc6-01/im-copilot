import { useEffect, useState } from 'preact/hooks'
import { subscribe } from './api'
import { ToastHost } from './components/ui'
import { Inbox } from './views/Inbox'
import { RulesStatus } from './views/RulesStatus'

type Route = { page: 'inbox'; taskId?: string } | { page: 'rules' }

function parseHash(): Route {
  const h = window.location.hash.replace(/^#\/?/, '')
  if (h.startsWith('rules')) return { page: 'rules' }
  const m = h.match(/^tasks\/([\w-]+)/)
  return { page: 'inbox', taskId: m?.[1] }
}

export function App() {
  const [route, setRoute] = useState<Route>(parseHash())
  const [tick, setTick] = useState(0)
  const [live, setLive] = useState(false)

  useEffect(() => {
    const onHash = () => setRoute(parseHash())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])

  // SSE: coalesce bursts of events into one refresh.
  useEffect(() => {
    let timer: number | undefined
    const unsub = subscribe(
      () => {
        window.clearTimeout(timer)
        timer = window.setTimeout(() => setTick((x) => x + 1), 250)
      },
      setLive,
    )
    return () => { unsub(); window.clearTimeout(timer) }
  }, [])

  return (
    <div class="shell">
      <header class="topbar">
        <div class="brand">
          <span class="logo">◎</span> IM Copilot <span class="brand-sub">技术支持副驾 · 审视台</span>
        </div>
        <nav class="nav">
          <a href="#/" class={route.page === 'inbox' ? 'active' : ''}>工作台</a>
          <a href="#/rules" class={route.page === 'rules' ? 'active' : ''}>规则与运行状态</a>
        </nav>
        <div class={`live ${live ? 'on' : 'off'}`} title="SSE 实时推送">
          <span class="dot" /> {live ? '实时同步中' : '连接断开，重连中'}
        </div>
      </header>
      <main class="main">
        {route.page === 'inbox' ? <Inbox selectedId={route.taskId} tick={tick} /> : <RulesStatus tick={tick} />}
      </main>
      <ToastHost />
    </div>
  )
}
