// grantSteps.jsx: the parts of the window that gives access (GrantDialog.jsx).
//
//   Steps           the three choices, always in view; click one to change it
//   NamespaceStep   one namespace: search by name, tag or id, and the groups
//   PeopleStep      one or more accounts: search, and people/agents/services
//   AccessChoice    read, read and write, or (when it means something) no access
//   ChangeList      for more than one account: what each has now and after
import { useEffect, useMemo, useState } from 'react'
import { TerminalButton, TerminalCheckbox, TerminalInput, TerminalPagedList, FilterChips, ListRow, PersonBadge, initialsOf } from '@quantumwake/terminal-ux-components'
import { Check, Lock, Search, Users, X } from 'lucide-react'
import { api, session } from '../../api'
import { KIND_LOOK, KindTag, Empty, Field, muted, short } from '../../ui/bits'
import { kindOf } from '../../lib/kinds'
import { DEFAULT_GROUP, GROUP_ALL, GROUP_HELP, GROUP_SHARED, classKey, classesOf, groupChips, groupEmpty } from '../../lib/groups'
import { matchesMember, onBehalfOf, personName, personParts } from '../../lib/people'
import { effectiveGrants } from '../../lib/allowedKinds'
import { byNamespace, nowWords, ownerWords, sharedWords } from '../../lib/access'
import { useGroupPage } from './dialogs'

// useSettled: the value after the person stops typing for a moment, so a
// search is one request and not one for each letter.
function useSettled(value, ms = 200) {
  const [settled, setSettled] = useState(value)
  useEffect(() => {
    const t = setTimeout(() => setSettled(value), ms)
    return () => clearTimeout(t)
  }, [value, ms])
  return settled
}

// Steps: namespace, then the seat, then the access. `items` = [{ id, name, value, off }].
// The arrow between them is the order. A finished step shows a check. The
// step you are on keeps its number, so the path stays readable. `order` is
// the sentence. The limits screen leaves it off: that screen must not say
// namespace or seat in a sentence. The step names stay.
export function Steps({ items, step, onStep, order = true }) {
  return (
    <div className="grid flex-none gap-2">
      {order && <p className="m-0 text-xs text-studio-faint">Namespace, then the member, then the access.</p>}
      <ol aria-label="Steps" className="m-0 flex list-none flex-col gap-1 p-0 sm:flex-row sm:items-stretch">
        {items.map((s, i) => {
          const on = s.id === step
          const done = !!s.value && !on
          return (
            <li key={s.id} className="flex min-w-0 flex-1 items-stretch gap-1">
              {i > 0 && <span aria-hidden className="hidden w-4 flex-none items-center justify-center text-sm text-studio-faint sm:flex">→</span>}
              <button type="button" disabled={s.off} aria-current={on ? 'step' : undefined} aria-label={`${s.name}, ${s.value || 'not chosen'}`} onClick={() => onStep(s.id)}
                className={`flex h-full min-w-0 flex-1 items-center gap-2.5 border-l-4 px-3 py-2 text-left ${on ? 'border-studio-accent bg-studio-selected' : 'border-transparent bg-studio-card hover:bg-studio-selected'} disabled:cursor-default disabled:opacity-50 disabled:hover:bg-studio-card`}>
                <span aria-hidden className={`flex h-6 w-6 flex-none items-center justify-center text-xs font-semibold ${on ? 'bg-studio-accent text-studio-ground' : done ? 'bg-studio-accent/20 text-studio-text' : 'bg-studio-ground text-studio-muted'}`}>{done ? <Check className="h-3.5 w-3.5" /> : i + 1}</span>
                <span className="grid min-w-0">
                  <span className={`text-[11px] font-medium uppercase tracking-wide ${on ? 'text-studio-text' : 'text-studio-faint'}`}>{s.name}</span>
                  <span className={`truncate text-[13px] ${s.value ? 'font-medium text-studio-text' : 'text-studio-faint'}`}>{s.value || 'Not chosen'}</span>
                </span>
              </button>
            </li>
          )
        })}
      </ol>
    </div>
  )
}

// GroupLabel: Shared and Private with their icon, then the other groups.
const GROUP_ICON = { shared: Users, private: Lock }
function GroupLabel({ name }) {
  const Icon = GROUP_ICON[name]
  return <span className="inline-flex items-center gap-1 text-[13px] text-studio-muted">{Icon && <Icon className="h-3.5 w-3.5" aria-hidden />}{name.charAt(0).toUpperCase() + name.slice(1)}</span>
}

function NamespaceChoice({ n, grants, members, chosen, active, onPick }) {
  const Icon = KIND_LOOK[kindOf(n.scope)].icon
  const tags = Array.isArray(n.scope?.tags) ? n.scope.tags.filter((t) => typeof t === 'string' && t) : []
  const had = chosen.length === 1 && grants?.find((g) => g.username === chosen[0].username)
  const facts = [ownerWords(n, members, session.username()), sharedWords(n, grants)].filter(Boolean).join(' · ')
  return (
    <ListRow leading={<Icon className="h-4 w-4" />} active={active} tooltip={n.namespace} onClick={() => onPick(n)}
      title={<span className="block whitespace-normal break-words">{n.display_name || <span className="font-mono text-[13px]">{n.namespace}</span>}</span>}
      subtitle={(
        <span className="grid gap-1 whitespace-normal">
          {tags.length > 0 && <span className="flex flex-wrap gap-1.5">{tags.map((t, i) => <span key={i} className="break-all bg-studio-ground px-1.5 text-studio-muted">{t}</span>)}</span>}
          <span>{facts || <span className="font-mono">{short(n.namespace)}</span>}</span>
          {had && <span className="text-studio-notice">{personName(chosen[0])} has access now: {had.access === 'write' ? 'read and write' : 'read'}</span>}
        </span>
      )}
      meta={<span className="flex flex-col items-end gap-1 sm:flex-row sm:items-center sm:gap-3">{classesOf(n.scope).map((c) => <GroupLabel key={c} name={c} />)}<KindTag kind={kindOf(n.scope)} /></span>} />
  )
}

// NamespaceStep: `owner` (a member id) limits the list to what that member
// owns; an administrator has ''. `chosen` = the accounts chosen before.
export function NamespaceStep({ value, owner, members, chosen, onPick }) {
  const [q, setQ] = useState('')
  const text = useSettled(q.trim())
  const [picked, setPicked] = useState('') // the group that the person chose
  const [grants, setGrants] = useState(null) // by namespace, or null: not read
  useEffect(() => {
    let alive = true
    api.grants().then((out) => alive && setGrants(byNamespace(effectiveGrants(out.grants))), () => {})
    return () => { alive = false }
  }, [])
  // Until the person chooses a group, the list starts with the shared ones
  // and a search looks in all of them.
  const group = picked || (text ? GROUP_ALL : DEFAULT_GROUP)
  const { page, counts } = useGroupPage(text, group, { owner })
  // With no shared ones it starts with all, so the first screen is not empty.
  const noShared = !!counts && !text && counts.all > 0 && !(counts.classes || []).some((c) => classKey(c.class) === GROUP_SHARED)
  useEffect(() => { if (!picked && noShared) setPicked(GROUP_ALL) }, [picked, noShared])
  const elsewhere = group !== GROUP_ALL && counts?.all > 0
  return (
    <div className="flex h-full min-h-0 flex-col gap-3">
      <TerminalInput icon={<Search className="h-4 w-4" aria-hidden />} className="pl-9" placeholder="Search by name, tag or id" value={q} onChange={(e) => setQ(e.target.value)} />
      <FilterChips label="Group" items={groupChips(counts, group)} value={group} onChange={setPicked} />
      <div className="-mx-3 min-h-0 flex-1">
        <TerminalPagedList look="studio" page={page} rowKey={(n) => n.namespace} moreLabel="Show more"
          empty={(
            <Empty title={text ? `Nothing here matches “${text}”` : owner ? 'You own no namespaces here' : groupEmpty(group)}
              action={elsewhere ? <TerminalButton size="small" variant="secondary" onClick={() => setPicked(GROUP_ALL)}>Show all groups ({counts.all.toLocaleString()})</TerminalButton> : undefined} />
          )}
          renderRow={(n) => <NamespaceChoice n={n} grants={grants ? grants.get(n.namespace) || [] : undefined} members={members} chosen={chosen} active={n.namespace === value} onPick={onPick} />} />
      </div>
      <p className={`m-0 flex-none ${muted}`}>{owner ? 'You can give access to what you own. ' : ''}{GROUP_HELP}</p>
    </div>
  )
}

const KINDS = [['person', 'People'], ['agent', 'Agents'], ['service', 'Services']]

// PeopleStep: `value` = the chosen usernames; `now(member)` = what the
// account has in the chosen namespace, or '' while there is none;
// `needs(member)` = it has no access without a grant, so "Choose all" takes
// it.
export function PeopleStep({ members, value, now, needs, onChange }) {
  const [q, setQ] = useState('')
  const [kind, setKind] = useState('all')
  const found = useMemo(() => members.filter((m) => matchesMember(m, q)), [members, q])
  const rows = kind === 'all' ? found : found.filter((m) => m.kind === kind)
  const chips = [{ key: 'all', name: 'All', count: found.length }, ...KINDS.map(([key, name]) => ({ key, name, count: found.filter((m) => m.kind === key).length }))]
  const toggle = (u, on) => onChange(on ? [...value, u] : value.filter((x) => x !== u))
  const rest = rows.filter((m) => !value.includes(m.username) && needs(m))
  const chosen = value.map((u) => members.find((m) => m.username === u) || { username: u })
  // An older directory gives no list: then the username is typed.
  if (!members.length) {
    return (
      <div className="grid content-start gap-2">
        <Field title="Username">
          <TerminalInput placeholder="acct-name-1a2b3c4d5e6f or org.name" value={value[0] || ''} onChange={(e) => onChange(e.target.value.trim() ? [e.target.value.trim()] : [])} />
        </Field>
        <p className={`m-0 ${muted}`}>The statefs username, as the members page shows it, not the name at the identity provider.</p>
      </div>
    )
  }
  return (
    <div className="flex h-full min-h-0 flex-col gap-3">
      <TerminalInput icon={<Search className="h-4 w-4" aria-hidden />} className="pl-9" placeholder="Search by name, email or username" value={q} onChange={(e) => setQ(e.target.value)} />
      <div className="flex flex-wrap items-center justify-between gap-2">
        <FilterChips label="Type of account" items={chips} value={kind} onChange={setKind} />
        {rest.length > 1 && <button type="button" className="text-[13px] text-studio-link" title="All in this list, without the accounts that have access already as the owner or an administrator" onClick={() => onChange([...value, ...rest.map((m) => m.username)])}>Choose all ({rest.length})</button>}
      </div>
      {chosen.length > 0 && (
        <div role="group" aria-label="Chosen" className="flex max-h-20 flex-none flex-wrap items-center gap-1.5 overflow-y-auto">
          {chosen.map((m) => (
            <button key={m.username} type="button" onClick={() => toggle(m.username, false)} aria-label={`Remove ${personName(m)}`} title={m.username}
              className="inline-flex max-w-full items-center gap-1.5 bg-studio-selected px-2 py-1 text-[13px] text-studio-text"><span className="truncate">{personName(m)}</span><X className="h-3.5 w-3.5 flex-none text-studio-faint" aria-hidden /></button>
          ))}
          {chosen.length > 1 && <button type="button" className="px-1 text-[13px] text-studio-link" onClick={() => onChange([])}>Clear</button>}
        </div>
      )}
      <div className="min-h-0 flex-1 overflow-y-auto border-t border-studio-rule">
        {rows.length === 0 ? <Empty title={q.trim() ? `No member matches “${q.trim()}”` : 'No members here'} /> : rows.map((m) => <PersonChoice key={m.username} m={m} note={onBehalfOf(m, members)} now={now(m)} on={value.includes(m.username)} onSet={(on) => toggle(m.username, on)} />)}
      </div>
    </div>
  )
}

function PersonChoice({ m, note, now, on, onSet }) {
  const { name, email, username } = personParts(m)
  const word = { agent: 'Agent', service: 'Service' }[m.kind]
  return (
    <TerminalCheckbox className={`w-full border-b border-studio-rule px-3 py-2.5 hover:bg-studio-selected [&>span:last-child]:min-w-0 [&>span:last-child]:flex-1 ${on ? 'bg-studio-selected' : ''}`} checked={on} onChange={(e) => onSet(e.target.checked)} aria-label={[name, word, note, email, username !== name && username, now].filter(Boolean).join(', ')}
      label={(
        <span className="flex min-w-0 items-center gap-3">
          <PersonBadge glyph={initialsOf(name)} size={28} />
          <span className="grid min-w-0 flex-1">
            <span className="break-words"><b className="font-medium text-studio-text">{name}</b>{(word || note) && <span className="text-studio-faint"> · {[word, note].filter(Boolean).join(', ')}</span>}</span>
            <span className="break-all text-xs text-studio-faint">{[email, username].filter(Boolean).join(' · ')}</span>
          </span>
          {now && <span className="w-32 flex-none text-right text-xs text-studio-muted sm:w-auto">{now}</span>}
        </span>
      )} />
  )
}

export const ACCESS = [['read', 'Read', 'Open it, search it and query it.'], ['write', 'Read and write', 'Also add to it: posts, rows, files.']]
// NONE: a direct grant that takes the seat out of its teams' access. The
// window offers it only when it means something (GrantDialog.jsx, offersNone).
const NONE = ['none', 'No access (overrides team grants)', "Takes this member out of what the teams give here. Revoke the grant to give the teams' access back."]

// AccessChoice: the library has no radio button, so this is the browser's
// own, in the colour of the theme (as kinds/RulesEditor.jsx).
// `choices` ([id, name, what]) replaces them, for the window "Change access".
export function AccessChoice({ value, onChange, noneOffered = false, choices = noneOffered ? [...ACCESS, NONE] : ACCESS }) {
  return (
    <div role="radiogroup" aria-label="Access" className={`grid flex-none gap-2 ${choices.length === 3 ? 'sm:grid-cols-3' : 'sm:grid-cols-2'}`}>
      {choices.map(([id, name, what]) => (
        <label key={id} className={`flex cursor-pointer items-start gap-3 px-3 py-2.5 ${value === id ? 'bg-studio-selected' : 'bg-studio-card hover:bg-studio-selected'}`}>
          <input type="radio" name="grant-access" value={id} checked={value === id} onChange={() => onChange(id)} aria-label={name} className="mt-0.5 h-4 w-4 flex-none cursor-pointer" style={{ accentColor: 'var(--studio-accent)' }} />
          <span className="grid"><span className="text-sm font-medium text-studio-text">{name}</span><span className="text-[13px] text-studio-faint">{what}</span></span>
        </label>
      ))}
    </div>
  )
}

// ChangeList: `rows` = [{ who, now, after, warn }].
export function ChangeList({ rows }) {
  return (
    <table className="w-full border-collapse text-[13px]">
      <thead><tr className="text-left text-xs text-studio-faint">{['Account', 'Now', 'After'].map((h) => <th key={h} scope="col" className="border-b border-studio-rule py-1.5 pr-3 font-medium">{h}</th>)}</tr></thead>
      <tbody>
        {rows.map((r) => (
          <tr key={r.username} className="border-b border-studio-rule align-top last:border-b-0">
            <th scope="row" className="break-words py-1.5 pr-3 text-left font-medium text-studio-text">{r.who}</th>
            <td className="py-1.5 pr-3 text-studio-muted">{r.now}</td>
            <td className="py-1.5 text-studio-text">{r.after}{r.warn && <span className="block text-studio-notice">{r.warn}</span>}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}

// TeamAction: a change to a team in a window: its name, who it changes, and the
// button that asks.
export function TeamAction({ name, what, ok, label, onClick }) {
  return (
    <div className="flex flex-wrap items-center gap-3 border-b border-studio-rule px-3 py-2.5 last:border-b-0">
      <div className="min-w-0 flex-1 break-words max-sm:basis-full">
        <div className="text-sm text-studio-text">{name}</div>
        <div className="text-[13px] text-studio-faint">{what}</div>
      </div>
      <TerminalButton size="small" variant="ghost" aria-label={label} onClick={onClick}>{ok}</TerminalButton>
    </div>
  )
}
