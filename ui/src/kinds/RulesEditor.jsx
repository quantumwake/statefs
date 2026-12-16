// RulesEditor.jsx: the choices of the limit screens (RFC-0035 §4.7, screen
// 1). The two consoles have the same copy of this file
// (lib/allowedKinds.js).
//
//   DialogBody    a long form that scrolls, with the result and the buttons
//                 always in view (the library's dialog does not scroll)
//   RulesEditor   the switch, the picture, and a choice for each type
//   Result        the sentence that says what the choices do
//   RulesSummary  the same limits, to read only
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
      <span className="break-all font-mono text-[11px] text-studio-faint">{kind}</span>
    </span>
  )
}

const CHOICES = [Kinds.EVERYONE, Kinds.CHOSEN, Kinds.NOBODY]

// ChoiceRow: one type and its three choices. The library has no radio
// button, so this is the browser's own, in the colour of the theme.
function ChoiceRow({ row, name, labels, onChoose }) {
  const words = Kinds.labelOf(row.kind) || row.kind
  return (
    <tr className="border-b border-studio-rule last:border-b-0">
      <th scope="row" className="py-1.5 pr-2 text-left font-normal"><TypeName kind={row.kind} /></th>
      {CHOICES.map((c) => (
        <td key={c} className="p-0 text-center">
          <label className="flex min-h-11 cursor-pointer items-center justify-center hover:bg-studio-selected">
            <input type="radio" name={`${name}-${row.kind}`} checked={row.choice === c} onChange={() => onChoose(row.kind, c)} aria-label={`${words}: ${labels[c]}`}
              className="m-0 h-4 w-4 cursor-pointer" style={{ accentColor: 'var(--studio-accent)' }} />
          </label>
        </td>
      ))}
    </tr>
  )
}

// groupsOf: the rows under their headings. The types that the console does
// not know are last.
function groupsOf(kinds) {
  const of = (id) => kinds.filter((k) => Kinds.CATALOGUE.some((c) => c.kind === k.kind && c.group === id))
  return [
    ...Kinds.GROUPS.map((g) => ({ id: g.id, title: Kinds.capital(g.phrase), rows: of(g.id) })),
    { id: 'own', title: 'Other types', rows: kinds.filter((k) => !Kinds.isKnown(k.kind)) },
  ].filter((g) => g.rows.length)
}

function ChoiceTable({ draft, you, onChoose }) {
  const name = useId()
  const labels = Kinds.choiceLabels(you)
  return (
    <table className="w-full table-fixed border-collapse">
      <colgroup><col />{CHOICES.map((c) => <col key={c} className="w-[4.1rem] sm:w-28" />)}</colgroup>
      <thead>
        <tr>
          <th scope="col" className="sticky top-0 z-10 bg-midnight-surface py-2 pr-2 text-left align-bottom text-xs font-medium text-studio-faint">Type of post</th>
          {CHOICES.map((c) => <th key={c} scope="col" className="sticky top-0 z-10 bg-midnight-surface px-1 py-2 text-center align-bottom text-xs font-medium leading-tight text-studio-faint">{labels[c]}</th>)}
        </tr>
      </thead>
      {groupsOf(draft.kinds).map((g) => (
        <tbody key={g.id}>
          <tr><th scope="rowgroup" colSpan={4} className="bg-studio-ground px-2 py-1.5 text-left text-xs font-semibold text-studio-muted">{g.title}</th></tr>
          {g.rows.map((r) => <ChoiceRow key={r.kind} row={r} name={name} labels={labels} onChoose={onChoose} />)}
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
// alone, for a form where the limits are one option of many.
export function RulesEditor({ draft, onChange, place, channel, you, collapsed = false }) {
  const [how, setHow] = useState(false)
  const set = (kinds) => onChange({ ...draft, kinds })
  return (
    <div className="grid gap-3">
      <TerminalToggle size="small" label="Limit what can be posted here (optional)" checked={draft.on} onChange={(on) => onChange({ ...draft, on })}
        description="Off: everyone who can write here can post anything. On: you choose which types of posts are allowed, and who can post them." />
      {!collapsed && <AllowedPicture place={place} />}
      {!collapsed && <button type="button" aria-expanded={how} onClick={() => setHow(!how)} className="justify-self-start text-[13px] text-studio-link underline-offset-2 hover:underline">{how ? 'Hide “How it works”' : 'How it works'}</button>}
      {how && !collapsed && <RolesPicture place={place} you={you} />}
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

// RulesSummary: the limits to read only: the types under each choice.
export function RulesSummary({ rules, you = false }) {
  if (!rules) return <p className={`m-0 ${faint}`}>No limits. {Kinds.resultOf(null)}</p>
  const labels = Kinds.choiceLabels(false)
  return (
    <div className="grid gap-3">
      <p className="m-0 text-[13px] leading-relaxed text-studio-text">{Kinds.resultOf(rules, { you })}</p>
      {[[Kinds.EVERYONE, rules.everyone], [Kinds.CHOSEN, rules.by_grant]].filter(([, list]) => list.length).map(([c, list]) => (
        <div key={c} className="grid gap-1">
          <span className="text-xs font-medium text-studio-faint">{labels[c]}</span>
          <div className="flex flex-wrap gap-x-3 gap-y-1">{list.map((k) => <span key={k} className="break-all font-mono text-[11px] text-studio-muted" title={Kinds.labelOf(k) || undefined}>{k}</span>)}</div>
        </div>
      ))}
    </div>
  )
}
