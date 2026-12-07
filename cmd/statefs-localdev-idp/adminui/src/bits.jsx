// bits.jsx — the small pieces every screen shares, as user-ui/src/ui/
// bits.jsx draws them: a page frame, a field label, a state tag, dialog
// buttons, an error line. They are arrangements of
// @quantumwake/terminal-ux-components and its theme variables, nothing
// more; anything with behaviour of its own belongs in that library.
import { TerminalButton, PageHeader, StatusDot, studio } from '@quantumwake/terminal-ux-components'
import { errText } from './api'

export const label = 'text-xs font-medium text-studio-faint'
export const muted = 'text-[13px] leading-relaxed text-studio-faint'

// Page: the library's PageHeader, an optional toolbar, then the content.
export function Page({ title, description, actions, toolbar, children }) {
  return (
    <div className="flex min-h-full flex-col">
      <PageHeader title={title} description={description} actions={actions} />
      {toolbar && <div className="flex flex-wrap items-center gap-2 px-6 pb-1 pt-3 max-sm:px-4">{toolbar}</div>}
      <div className="flex min-h-0 flex-col gap-4 px-6 pb-6 pt-3 max-sm:px-4">{children}</div>
    </div>
  )
}

export function Field({ title, hint, children, className = '' }) {
  return (
    <label className={`flex flex-col gap-1.5 ${className}`}>
      <span className={label}>{title}</span>
      {children}
      {hint && <span className="text-xs text-studio-quiet">{hint}</span>}
    </label>
  )
}

// Tag: a state as a dot AND a word (colour is never the only signal).
const TONE = { ok: studio.success, warn: studio.warning, bad: studio.danger, info: studio.info, faint: studio.textFaint, dim: undefined }
export const Tag = ({ tone = 'dim', children }) => <StatusDot color={TONE[tone]} label={children} size={7} labelTone="text" />

export function ErrorLine({ error }) {
  if (!error) return null
  return <div className="text-[13px] text-studio-danger" role="alert">{errText(error)}</div>
}

export function DialogActions({ onCancel, onOk, ok, disabled, danger = false }) {
  return (
    <div className="flex justify-end gap-2 pt-2">
      <TerminalButton size="small" variant="ghost" onClick={onCancel}>Cancel</TerminalButton>
      <TerminalButton size="small" variant={danger ? 'danger' : 'primary'} disabled={disabled} onClick={onOk}>{ok}</TerminalButton>
    </div>
  )
}

// Section: a titled block inside a page.
export function Section({ title, children }) {
  return (
    <section className="flex min-w-0 flex-col gap-2.5">
      <h2 className="m-0 text-xs font-semibold uppercase tracking-[0.06em] text-studio-muted">{title}</h2>
      {children}
    </section>
  )
}
