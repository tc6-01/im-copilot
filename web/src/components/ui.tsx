import type { ComponentChildren } from 'preact'
import { useEffect, useState } from 'preact/hooks'

export function Badge(props: { tone?: string; children: ComponentChildren; title?: string }) {
  return <span class={`badge badge-${props.tone || 'muted'}`} title={props.title}>{props.children}</span>
}

export function Button(props: {
  kind?: 'primary' | 'danger' | 'ghost' | 'default'; onClick?: () => unknown | Promise<unknown>
  disabled?: boolean; children: ComponentChildren; title?: string; small?: boolean
}) {
  const [busy, setBusy] = useState(false)
  return (
    <button
      class={`btn btn-${props.kind || 'default'}${props.small ? ' btn-sm' : ''}`}
      disabled={props.disabled || busy}
      title={props.title}
      onClick={async () => {
        if (!props.onClick) return
        setBusy(true)
        try {
          await props.onClick()
        } finally {
          setBusy(false)
        }
      }}
    >
      {busy ? '处理中…' : props.children}
    </button>
  )
}

export function Card(props: { title?: ComponentChildren; extra?: ComponentChildren; children: ComponentChildren; class?: string }) {
  return (
    <section class={`card ${props.class || ''}`}>
      {(props.title || props.extra) && (
        <header class="card-head">
          <h3>{props.title}</h3>
          <div class="card-extra">{props.extra}</div>
        </header>
      )}
      <div class="card-body">{props.children}</div>
    </section>
  )
}

export function Empty(props: { children: ComponentChildren }) {
  return <div class="empty">{props.children}</div>
}

/** Modal prompting for a text value (reason / supplement). */
export function PromptModal(props: {
  open: boolean; title: string; label?: string; placeholder?: string; multiline?: boolean
  confirmText?: string; danger?: boolean; required?: boolean; onConfirm: (v: string) => Promise<unknown> | unknown; onClose: () => void
  children?: ComponentChildren
}) {
  const [v, setV] = useState('')
  useEffect(() => { if (props.open) setV('') }, [props.open])
  if (!props.open) return null
  return (
    <div class="modal-mask" onClick={props.onClose}>
      <div class="modal" onClick={(e) => e.stopPropagation()}>
        <h3>{props.title}</h3>
        {props.children}
        {props.label !== undefined && <label class="field-label">{props.label}</label>}
        {props.label !== undefined && (props.multiline
          ? <textarea class="input" rows={5} value={v} placeholder={props.placeholder} onInput={(e) => setV((e.target as HTMLTextAreaElement).value)} autoFocus />
          : <input class="input" value={v} placeholder={props.placeholder} onInput={(e) => setV((e.target as HTMLInputElement).value)} autoFocus />)}
        <div class="modal-actions">
          <Button kind="ghost" onClick={props.onClose}>取消</Button>
          <Button kind={props.danger ? 'danger' : 'primary'} disabled={props.required && !v.trim()} onClick={async () => { await props.onConfirm(v.trim()); props.onClose() }}>
            {props.confirmText || '确定'}
          </Button>
        </div>
      </div>
    </div>
  )
}

let toastSetter: ((t: { text: string; tone: string } | null) => void) | null = null
export function toast(text: string, tone: 'ok' | 'danger' | 'info' = 'info') {
  toastSetter?.({ text, tone })
}
export function ToastHost() {
  const [t, setT] = useState<{ text: string; tone: string } | null>(null)
  useEffect(() => {
    toastSetter = setT
    return () => { toastSetter = null }
  }, [])
  useEffect(() => {
    if (!t) return
    const id = window.setTimeout(() => setT(null), 3200)
    return () => window.clearTimeout(id)
  }, [t])
  return t ? <div class={`toast toast-${t.tone}`}>{t.text}</div> : null
}

export function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e)
}
