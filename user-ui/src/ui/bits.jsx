// bits.jsx — the small, app-specific pieces every screen shares: a page
// frame, a field label, a hint, an empty state, dialog buttons, a property
// row. They are arrangements of the library's components and its theme
// variables (studio-* resolve to --studio-*, midnight-* to --m-*), nothing
// more; anything with behaviour of its own belongs in
// @quantumwake/terminal-ux-components (docs/STYLE-GUIDE.md there).
//
// The look: IBM Plex Sans for what a person reads,
// Mono only for machine text (ids, usernames, code); sentence-case labels
// and buttons; rows with room and a step of depth.
import { TerminalButton, TerminalToggle, StatusDot, PageHeader, EmptyState, ListRow, studio } from '@quantumwake/terminal-ux-components'
import { Database, MessagesSquare, ScrollText, Copy } from 'lucide-react'
import { kindOf, KIND_LABELS, KIND_CHANNEL, KIND_LOG, KIND_DATA } from '../lib/kinds'
import { personParts } from '../lib/people'
import { classesOf } from '../lib/groups'

// A Go zero time (0001-01-01) is "not known", like an absent one.
const known = (s) => !!s && new Date(s).getUTCFullYear() > 1970
export const fmtDate = (s) => (known(s) ? new Date(s).toLocaleString() : '—')
export const fmtDay = (s) => (known(s) ? new Date(s).toLocaleDateString() : '—')
export const short = (id) => (id ? id.slice(0, 8) + '…' : '')
// label: a field's caption (App v2's Field: 12px, faint, sentence case).
export const label = 'text-xs font-medium text-studio-faint'
// muted: a sentence of help under or beside a control.
export const muted = 'text-[13px] leading-relaxed text-studio-faint'
export const CAP_HELP = { read: 'list · scan · query · find', write: 'create · append', own: 'delete · re-scope · share what I own', manage: 'the tenant plane: members · keys · any namespace (admins)' }
export const nsLabel = (n) => (n ? n.display_name || short(n.namespace) : '')
export const errText = (e) => String((e && e.message) || e)

// Page: one page of the organization — the library's PageHeader (title,
// one sentence, the actions), an optional toolbar (filters), then the
// content 24px from the edges. `fill` lets the content take the rest of
// the height (a list that scrolls inside itself).
export function Page({ title, description, actions, toolbar, children, fill = false }) {
  return (
    <div className={`flex min-h-full flex-col ${fill ? 'h-full' : ''}`}>
      <PageHeader title={title} description={description} actions={actions} />
      {toolbar && <div className="flex flex-wrap items-center gap-2 px-6 pb-1 pt-3">{toolbar}</div>}
      <div className={`flex min-h-0 flex-col gap-4 px-6 pb-6 pt-3 max-sm:px-4 ${fill ? 'flex-1' : ''}`}>{children}</div>
    </div>
  )
}

// Section: a titled block inside a page (a heading, a sentence, then the
// rows), App v2's "WAITING ON YOU · 3" headings.
export function Section({ title, count, actions, children }) {
  return (
    <section className="flex min-w-0 flex-col gap-2.5">
      <div className="flex items-center justify-between gap-3">
        <h2 className="m-0 text-xs font-semibold uppercase tracking-[0.06em] text-studio-muted">{title}{count !== undefined ? ` · ${count}` : ''}</h2>
        {actions}
      </div>
      {children}
    </section>
  )
}

export function Field({ title, children, className = '' }) {
  return (
    <label className={`flex flex-col gap-1.5 ${className}`}>
      <span className={label}>{title}</span>
      {children}
    </label>
  )
}

export function Hint({ children }) {
  return <p className={`m-0 px-4 py-3 ${muted}`}>{children}</p>
}

// Empty: nothing to show — the library's EmptyState. `title` names what
// is missing; the children say what to do (or, alone, are the title).
export function Empty({ title, children, action, plain = false }) {
  return (
    <div className="m-3">
      <EmptyState title={title || children} description={title ? children : undefined} action={action} plain={plain} />
    </div>
  )
}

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

// Prop: one property of the thing inspected — the name faint at the left,
// the value at the right; `mono` for an id or a handle.
export function Prop({ k, v, mono = false }) {
  return (
    <div className="flex items-baseline justify-between gap-4 border-b border-studio-rule px-4 py-2 text-[13px] last:border-b-0">
      <span className="flex-none text-studio-faint">{k}</span>
      <span className={`min-w-0 truncate text-right text-studio-text ${mono ? 'font-mono text-xs' : ''}`} title={typeof v === 'string' ? v : undefined}>{v}</span>
    </div>
  )
}

export const Actions = ({ children }) => <div className="flex flex-wrap gap-2 px-4 py-3">{children}</div>

// Link: an in-text button that reads as a link.
export const Link = ({ onClick, children, title }) => <button type="button" title={title} onClick={onClick} className="text-left text-studio-link underline-offset-2 hover:underline">{children}</button>

// CapsPicker: what a new credential may do — defaults to read + write;
// manage is opt-in so a leaked notebook key cannot wipe data. One row per
// capability, stacked: the name with its help under it at the left, the
// switch at the right — so every switch stands in one vertical line.
export function CapsPicker({ caps, onChange }) {
  const toggle = (c) => onChange(caps.includes(c) ? caps.filter((x) => x !== c) : [...caps, c])
  return (
    <div role="group" aria-label="Capabilities" className="flex flex-col gap-1.5">
      <span className={label}>Capabilities</span>
      <div className="flex flex-col divide-y divide-studio-rule border border-midnight-border">
        {Object.entries(CAP_HELP).map(([c, what]) => (
          <TerminalToggle key={c} size="small" className="px-3 py-2.5" label={c} description={what} checked={caps.includes(c)} onChange={() => toggle(c)} />
        ))}
      </div>
    </div>
  )
}

// KIND_LOOK: how each namespace kind (lib/kinds.js) is drawn — its icon
// and its badge's tone.
export const KIND_LOOK = {
  [KIND_CHANNEL]: { icon: MessagesSquare, tone: 'info' },
  [KIND_LOG]: { icon: ScrollText, tone: 'warn' },
  [KIND_DATA]: { icon: Database, tone: 'faint' },
}

// KindTag: a namespace's kind as a badge — a dot and the word.
export function KindTag({ kind }) {
  return <Tag tone={KIND_LOOK[kind].tone}>{KIND_LABELS[kind]}</Tag>
}

// ClassTags: a namespace's classes (lib/groups.js) as small badges — the
// groups it appears in on the Namespaces list. A label, not a permission,
// so every class wears the same quiet tone.
export function ClassTags({ scope }) {
  const classes = classesOf(scope)
  if (!classes.length) return null
  return <span className="flex items-center gap-2 max-sm:hidden" aria-label="Groups">{classes.map((c) => <Tag key={c} tone="faint">{c}</Tag>)}</span>
}

// NamespaceRow: one namespace in any list — the library's ListRow: its
// kind's icon, its name (or its id, in mono), its tags under it, its
// classes and kind as badges, and the day it was made. A list that says
// something else about the namespace (a team's grant: the access, the kinds)
// gives `subtitle` and `meta` in place of those, and `trailing` for its
// buttons; `tone="panel"` is for a row on a card. `expanded` and `details` make
// it a row that opens in place (the page owns the state). `phone`: on a phone these
// words take the second line in place of `meta`, so the name has the width.
export function NamespaceRow({ n, onClick, active = false, subtitle, meta, phone, trailing, tone, expanded, details, id }) {
  const named = !!n.display_name
  const kind = kindOf(n.scope)
  const Icon = KIND_LOOK[kind].icon
  const own = <span className="flex items-center gap-3"><ClassTags scope={n.scope} /><KindTag kind={kind} /><span className="max-sm:hidden">{fmtDay(n.pinned_at)}</span></span>
  const second = subtitle ?? ((n.scope?.tags || []).join(' · ') || (named ? <span className="font-mono">{short(n.namespace)}</span> : ''))
  return (
    <ListRow leading={<Icon className="h-4 w-4" />} title={named ? n.display_name : short(n.namespace)} titleMono={!named}
      subtitle={phone ? <><span className="sm:hidden">{phone}</span><span className="max-sm:hidden">{second}</span></> : second}
      meta={phone ? <span className="max-sm:hidden">{meta ?? own}</span> : meta ?? own} trailing={trailing} tone={tone}
      onClick={onClick} active={active} tooltip={n.namespace} id={id} expanded={expanded} details={details} />
  )
}

// Tag: a state as a dot AND a word (the style guide's rule: colour is
// never the only signal), drawn by the library's StatusDot: the dot in the
// theme's state colour, the word in text colour.
const TONE = { ok: studio.success, warn: studio.warning, bad: studio.danger, info: studio.info, faint: studio.textFaint, dim: undefined }
export const Tag = ({ tone = 'dim', children }) => <StatusDot color={TONE[tone]} label={children} size={7} labelTone="text" />

// Person: a member as a row shows them — the name,
// then the email, then the username in muted monospace; each only when it
// says something new. `note` follows the name (e.g. "on behalf of …",
// "(you)"); `inline` lays the three out on one line.
export function Person({ m, note, inline = false }) {
  const { name, email, username } = personParts(m)
  return (
    <span className={`flex min-w-0 ${inline ? 'flex-wrap items-baseline gap-x-2' : 'flex-col'}`}>
      <span className="truncate">
        <b className="font-semibold text-studio-text">{name}</b>
        {note ? <span className="text-studio-faint"> {note}</span> : null}
      </span>
      {email && <span className="truncate text-xs text-studio-muted">{email}</span>}
      {username && <span className="truncate font-mono text-xs text-studio-faint">{username}</span>}
    </span>
  )
}

// CodeLine: one line to paste somewhere else (a shell, a notebook) with a
// copy button; `label` names where it goes ("Python:", "Shell:").
export function CodeLine({ label, code, onCopied }) {
  const copy = () => { navigator.clipboard?.writeText(code); onCopied && onCopied() }
  return (
    <div className={`flex items-start gap-1.5 px-4 py-2 ${muted}`}>
      {label && <span className="flex-none">{label}</span>}
      <code className="min-w-0 break-all text-studio-text">{code}</code>
      <button type="button" onClick={copy} title="Copy" aria-label={`Copy ${code}`} className="flex-none"><Copy className="h-4 w-4 text-studio-link" /></button>
    </div>
  )
}

// shellWord quotes a word for a POSIX shell when it needs it.
export const shellWord = (w) => (/^[\w.@:/-]+$/.test(w) ? w : `'${String(w).replace(/'/g, "'\\''")}'`)

// LoginLine: the one command that uses an enrollment link on another machine. It
// makes the key there and enrolls it, and works with every version of statefs that
// people have (`statefs enroll` before v0.7.7 fails on a new machine). It also
// changes who the statefs command is there, so it says that, and the way back.
// A directory that sends a bare token gives no line: the command needs the link.
export function LoginLine({ link, name, onCopied }) {
  if (!link?.includes('://')) return null
  return (
    <div>
      <CodeLine code={`statefs login ${shellWord(link)} --username ${shellWord(name)}`} onCopied={onCopied} />
      <p className={`m-0 px-4 pb-2 ${muted}`}>That computer then uses {name} for the <code>statefs</code> command. To go back to another sign-in there, run <code>statefs context use</code>.</p>
    </div>
  )
}
