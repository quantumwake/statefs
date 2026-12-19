// RulesEditor.jsx: the choices of the limit screens (RFC-0035 §4.7, screen
// 1). The two consoles have the same copy of this file
// (lib/allowedKinds.js).
//
//   DialogBody    a long form that scrolls, with the result and the buttons
//                 always in view (the library's dialog does not scroll)
//   RulesEditor   the switch, the picture, and a choice for each type: one
//                 table, from top to bottom, with one header row
//   Result        the sentence that says what the choices do
//   RulesSummary  the same limits, to read only: the sentence, and the
//                 types on request
import { useId, useState } from 'react'
import { TerminalButton, TerminalInput, TerminalToggle } from '@quantumwake/terminal-ux-components'
import * as Kinds from '../lib/allowedKinds'
import { AllowedPicture, RolesPicture } from './pictures'

const faint = 'text-[13px] leading-relaxed text-studio-faint'

export function DialogBody({ children, footer }) {
  return (
    <div className="flex max-h-[calc(100dvh-8rem)] flex-col">
      <div className="-mr-3 grid min-h-0 flex-1 gap-3 overflow-y-auto pr-3">{children}</div>
      <div className="flex-none pt-3">{footer}</div>
    </div>
  )
}

// Result says what the choices do. Beside the buttons (`pinned`) it is never
// so high that a phone has no room for the choices: then it scrolls.
export function Result({ children, pinned = false }) {
  return (
    <p aria-live="polite" className={`m-0 ${pinned ? 'max-h-32 overflow-y-auto' : ''} bg-studio-ground px-3 py-2.5 text-[13px] leading-relaxed text-studio-text`}>
      <b>Result:</b> {children}
    </p>
  )
}

export function Buttons({ children }) {
  return <div className="flex flex-wrap justify-end gap-2 pt-3">{children}</div>
}

export const Problem = ({ children }) => (children ? <p role="alert" className="m-0 text-[13px] text-studio-danger">{children}</p> : null)

// TypeName: the plain words, then the technical name, small and gray. A
// type that the console does not know has only its technical name.
export function TypeName({ kind }) {
  const words = Kinds.labelOf(kind)
  return (
    <span className="grid min-w-0">
      {words && <span className="text-[13px] text-studio-text">{words}</span>}
      <span className="break-words font-mono text-[11px] text-studio-faint" title={kind}>{kind}</span>
    </span>
  )
}

const CHOICES = [Kinds.EVERYONE, Kinds.CHOSEN, Kinds.NOBODY]

// ORDER: the groups from top to bottom. The asks come just before their one
// answer, so the reader sees the pair. A group that is not named here comes
// after these; the types that the console does not know are last.
const ORDER = ['talk', 'work', 'ask', 'decide', 'instruct', 'goals']

// groupsOf: the rows under their headings, in ORDER.
function groupsOf(kinds) {
  const of = (id) => kinds.filter((k) => Kinds.CATALOGUE.some((c) => c.kind === k.kind && c.group === id))
  const rank = (g) => (ORDER.includes(g.id) ? ORDER.indexOf(g.id) : ORDER.length)
  return [
    ...[...Kinds.GROUPS].sort((a, b) => rank(a) - rank(b)).map((g) => ({ id: g.id, title: Kinds.capital(g.phrase), rows: of(g.id) })),
    { id: 'own', title: 'Other types', rows: kinds.filter((k) => !Kinds.isKnown(k.kind)) },
  ].filter((g) => g.rows.length)
}

// The one answer of the asks has a note under its name, when the asks are
// in the table too. The answer is a single type, not one for each ask.
const ANSWERS_ASKS = 'Answers every ask above.'

// ChoiceRow: one type and its three choices. The library has no radio
// button, so this is the browser's own, in the colour of the theme.
// On a narrow screen the row is a grid: the name on its own line, then the
// three choices, each with its words under it. So a long technical name
// wraps, and never splits the columns.
function ChoiceRow({ row, name, labels, note, onChoose }) {
  const words = Kinds.labelOf(row.kind) || row.kind
  return (
    <tr className="border-b border-studio-rule max-sm:grid max-sm:grid-cols-3 max-sm:gap-x-1 max-sm:py-1.5">
      <th scope="row" className="py-1.5 pl-2 pr-2 text-left align-middle font-normal max-sm:col-span-3 max-sm:block max-sm:py-0.5">
        <TypeName kind={row.kind} />
        {note && <span className="block text-[11px] leading-snug text-studio-faint">{note}</span>}
      </th>
      {CHOICES.map((c) => (
        <td key={c} className="p-0 align-middle max-sm:block">
          <label className="flex min-h-11 cursor-pointer flex-col items-center justify-center gap-0.5 px-0.5 hover:bg-studio-selected">
            <input type="radio" name={`${name}-${row.kind}`} checked={row.choice === c} onChange={() => onChoose(row.kind, c)} aria-label={`${words}: ${labels[c]}`}
              className="m-0 h-4 w-4 cursor-pointer" style={{ accentColor: 'var(--studio-accent)' }} />
            <span className="text-center text-[11px] leading-tight text-studio-faint sm:hidden" aria-hidden>{labels[c]}</span>
          </label>
        </td>
      ))}
    </tr>
  )
}

// ChoiceTable: one table, from top to bottom. One header row names the
// three choices; it stays at the top while the window scrolls. Each group
// starts with a heading row. Only the window scrolls: the table has no
// scroll of its own. On a narrow screen the header row is hidden, because
// each radio has its words under it.
//
// The header's background is the surface under the table, so the rows do
// not show through it. A group's heading row is one step off that surface.
// A host that draws the table on another surface sets --rules-surface and
// --rules-band (the access window does).
const STICKY = 'sticky top-0 z-10 bg-[var(--rules-surface,var(--m-surface))]'
const BAND = 'bg-[var(--rules-band,var(--studio-ground))]'

function ChoiceTable({ draft, you, onChoose }) {
  const name = useId()
  const labels = Kinds.choiceLabels(you)
  const groups = groupsOf(draft.kinds)
  const asks = groups.some((g) => g.id === 'ask')
  return (
    <table className="w-full table-fixed border-collapse max-sm:block">
      <colgroup><col />{CHOICES.map((c) => <col key={c} className="w-[6.5rem]" />)}</colgroup>
      <thead className="max-sm:hidden">
        <tr>
          <th scope="col" className={`${STICKY} py-2 pl-2 pr-2 text-left align-bottom text-xs font-medium text-studio-faint`}>Type of post</th>
          {CHOICES.map((c) => <th key={c} scope="col" className={`${STICKY} px-1 py-2 text-center align-bottom text-xs font-medium leading-tight text-studio-faint`}>{labels[c]}</th>)}
        </tr>
      </thead>
      {groups.map((g) => (
        <tbody key={g.id} className="max-sm:block">
          <tr className="max-sm:block"><th scope="rowgroup" colSpan={4} className={`${BAND} px-2 py-1.5 text-left text-xs font-semibold text-studio-muted max-sm:block`}>{g.title}</th></tr>
          {g.rows.map((r) => <ChoiceRow key={r.kind} row={r} name={name} labels={labels} onChoose={onChoose} note={g.id === 'decide' && r.kind === Kinds.DECISION && asks ? ANSWERS_ASKS : ''} />)}
        </tbody>
      ))}
    </table>
  )
}

// AddType: a type that is not in the list, by its technical name.
function AddType({ kinds, onAdd }) {
  const [text, setText] = useState('')
  const [err, setErr] = useState('')
  const add = () => {
    const kind = text.trim()
    const problem = Kinds.kindError(kind, kinds)
    setErr(problem)
    if (problem) return
    onAdd(kind)
    setText('')
  }
  return (
    <div className="grid gap-1.5">
      <span className="text-xs font-medium text-studio-faint">Add another type by its technical name</span>
      <div className="flex items-start gap-2">
        <div className="min-w-0 flex-1">
          <TerminalInput size="small" name="add-type" placeholder="post.deploy" value={text} onChange={(e) => { setText(e.target.value); setErr('') }}
            onKeyDown={(e) => { if (e.key !== 'Enter') return; e.preventDefault(); add() }} />
        </div>
        <TerminalButton size="small" variant="secondary" aria-label="Add this type" onClick={add}>Add</TerminalButton>
      </div>
      <Problem>{err}</Problem>
    </div>
  )
}

// RulesEditor edits a draft (Kinds.draftOf). `you` = the person is the
// administrator who also chooses the accounts. `collapsed` shows the switch
// alone, for a form where the limits are one option of many. `compact` hides
// the pictures, for a window that already shows the choices beside other work.
export function RulesEditor({ draft, onChange, place, channel, you, collapsed = false, compact = false }) {
  const [how, setHow] = useState(false)
  const set = (kinds) => onChange({ ...draft, kinds })
  return (
    <div className="grid gap-3">
      <TerminalToggle size="small" label="Limit what can be posted here (optional)" checked={draft.on} onChange={(on) => onChange({ ...draft, on })}
        description="Off: everyone who can write here can post anything. On: you choose which types of posts are allowed, and who can post them." />
      {!collapsed && !compact && <AllowedPicture place={place} />}
      {!collapsed && !compact && <button type="button" aria-expanded={how} onClick={() => setHow(!how)} className="justify-self-start text-[13px] text-studio-link underline-offset-2 hover:underline">{how ? 'Hide “How it works”' : 'How it works'}</button>}
      {how && !collapsed && !compact && <RolesPicture place={place} you={you} />}
      {draft.on && (
        <>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <p className={`m-0 ${faint}`}>For each type of post, choose who can post it.</p>
            <TerminalButton size="small" variant="ghost" onClick={() => set([...Kinds.recommended(), ...draft.kinds.filter((k) => !Kinds.isKnown(k.kind))])}>{channel ? 'Use the recommended choices' : 'Add the types of a channel'}</TerminalButton>
          </div>
          {draft.kinds.length === 0 && <p className={`m-0 ${faint}`}>There are no types in the list yet. Add each type of post that is allowed.</p>}
          {draft.kinds.length > 0 && <ChoiceTable draft={draft} you={you} onChoose={(kind, c) => onChange(Kinds.choose(draft, kind, c))} />}
          <AddType kinds={draft.kinds.map((k) => k.kind)} onAdd={(kind) => onChange(Kinds.addKind(draft, kind))} />
          {!you && <p className={`m-0 ${faint}`}>An administrator of the organization chooses the accounts, in the home console.</p>}
        </>
      )}
      <Problem>{Kinds.rulesError(Kinds.rulesFrom(draft))}</Problem>
    </div>
  )
}

export const draftResult = (draft, you) => Kinds.resultOf(Kinds.rulesFrom(draft), { you, nobody: Kinds.nobodyIn(draft) })

// Facts: what each administrator must know before the save.
export function Facts({ off = false }) {
  const facts = ['This applies to new posts only. Older posts stay.', 'It can take a few minutes.', off ? 'You can turn the limits on again at any time.' : 'You can turn this off at any time.']
  return <ul className={`m-0 grid gap-0.5 pl-5 ${faint}`} style={{ listStyle: 'disc' }}>{facts.map((f) => <li key={f}>{f}</li>)}</ul>
}

// RulesSummary: the limits to read only. First the sentence. The types
// follow on request, one under the other: the words, then the technical
// name, under each choice. The sentence says it all for most readers, so the
// list starts closed and the section stays short.
export function RulesSummary({ rules, you = false }) {
  const [open, setOpen] = useState(false)
  if (!rules) return <p className={`m-0 ${faint}`}>No limits. {Kinds.resultOf(null)}</p>
  const labels = Kinds.choiceLabels(false)
  const lists = [[Kinds.EVERYONE, rules.everyone], [Kinds.CHOSEN, rules.by_grant]].filter(([, list]) => list.length)
  const count = rules.everyone.length + rules.by_grant.length
  return (
    <div className="grid gap-2">
      <p className="m-0 text-[13px] leading-relaxed text-studio-text">{Kinds.resultOf(rules, { you })}</p>
      {count > 0 && <button type="button" aria-expanded={open} onClick={() => setOpen(!open)} className="justify-self-start text-[13px] text-studio-link underline-offset-2 hover:underline">{open ? 'Hide the types' : `Show the types (${count})`}</button>}
      {open && lists.map(([c, list]) => (
        <div key={c} className="grid gap-1">
          <span className="text-xs font-medium text-studio-faint">{labels[c]}</span>
          <ul className="m-0 grid gap-1 p-0" style={{ listStyle: 'none' }}>{list.map((k) => <li key={k}><TypeName kind={k} /></li>)}</ul>
        </div>
      ))}
    </div>
  )
}
