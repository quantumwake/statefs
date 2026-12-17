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
      <span className="break-words font-mono text-[11px] text-studio-faint" title={kind}>{kind}</span>
    </span>
  )
}

const CHOICES = [Kinds.EVERYONE, Kinds.CHOSEN, Kinds.NOBODY]

// ChoiceRow: one type and its three choices. The library has no radio
// button, so this is the browser's own, in the colour of the theme.
// On a narrow screen the three choices sit under the name, each with its
// words, so a long name is never split to make room for the columns.
function ChoiceRow({ row, name, labels, onChoose }) {
  const words = Kinds.labelOf(row.kind) || row.kind
  return (
    <div className="grid gap-1 border-b border-studio-rule py-1.5 last:border-b-0 sm:grid-cols-[minmax(0,1.3fr)_repeat(3,minmax(4.75rem,1fr))] sm:items-center sm:gap-1">
      <div className="min-w-0 text-left font-normal"><TypeName kind={row.kind} /></div>
      <div className="grid grid-cols-3 gap-1 sm:col-span-3 sm:col-start-2">
        {CHOICES.map((c) => (
          <label key={c} className="flex min-h-11 cursor-pointer flex-col items-center justify-center gap-0.5 px-0.5 hover:bg-studio-selected">
            <input type="radio" name={`${name}-${row.kind}`} checked={row.choice === c} onChange={() => onChoose(row.kind, c)} aria-label={`${words}: ${labels[c]}`}
              className="m-0 h-4 w-4 cursor-pointer" style={{ accentColor: 'var(--studio-accent)' }} />
            <span className="text-center text-[11px] leading-tight text-studio-faint sm:hidden">{labels[c]}</span>
          </label>
        ))}
      </div>
    </div>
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

// GroupTable: one heading's types. Wide screens keep the three choices in
// columns under one heading. Narrow screens repeat the words under each
// radio, so the heading is not the only place they appear.
function GroupTable({ rows, name, labels, onChoose }) {
  return (
    <div className="grid">
      <div className="hidden grid-cols-[minmax(0,1.3fr)_repeat(3,minmax(4.75rem,1fr))] gap-1 sm:grid" aria-hidden>
        <span className="py-1 pr-2 text-xs font-medium text-studio-faint">Type of post</span>
        {CHOICES.map((c) => <span key={c} title={labels[c]} className="px-1 py-1 text-center text-xs font-medium leading-tight text-studio-faint">{labels[c]}</span>)}
      </div>
      {rows.map((r) => <ChoiceRow key={r.kind} row={r} name={name} labels={labels} onChoose={onChoose} />)}
    </div>
  )
}

// sectionsOf keeps every group, and puts the asks and their one answer in
// one section. The answer is a single type. It is not one approve for each ask.
function sectionsOf(groups) {
  const ask = groups.find((g) => g.id === 'ask')
  const decide = groups.find((g) => g.id === 'decide')
  const out = []
  let placed = false
  for (const g of groups) {
    if (g.id === 'ask' || g.id === 'decide') {
      if (!placed) {
        out.push({ id: 'decisions', ask, decide })
        placed = true
      }
      continue
    }
    out.push(g)
  }
  return out
}

function answerName(answers) {
  const kind = answers[0]?.kind || Kinds.DECISION
  return Kinds.labelOf(kind) || kind
}

function decisionCopy(asks, answers, name) {
  const covers = 'That answer covers an approval, a merge, a release and a delete. The post names which ask it answers.'
  if (asks.length && answers.length) return `An ask and its answer are a pair. Each ask on the left is its own type. They share the one answer on the right, ${name}. ${covers}`
  if (asks.length) return `Each ask is its own type. They share one answer, ${name}. ${covers}`
  return `The answer is ${name}. The post names which ask it answers.`
}

function DecisionSection({ ask, decide, name, labels, onChoose }) {
  const asks = ask?.rows || []
  const answers = decide?.rows || []
  const called = answerName(answers)
  return (
    <section aria-label="Decisions" className="grid gap-3 border border-studio-rule p-3 md:col-span-2">
      <div className="grid gap-1">
        <h3 className="m-0 text-xs font-semibold text-studio-muted">Decisions</h3>
        <p className={`m-0 ${faint}`}>{decisionCopy(asks, answers, called)}</p>
      </div>
      <div className="grid items-start gap-4 md:grid-cols-2">
        {asks.length > 0 && (
          <div className="grid gap-2">
            <h4 className="m-0 text-xs font-medium text-studio-faint">Asks, one type each</h4>
            <GroupTable rows={asks} name={name} labels={labels} onChoose={onChoose} />
          </div>
        )}
        {answers.length > 0 && (
          <div className="grid gap-2 border border-studio-rule bg-studio-ground p-3">
            <h4 className="m-0 text-xs font-medium text-studio-faint">One answer for every ask</h4>
            <GroupTable rows={answers} name={name} labels={labels} onChoose={onChoose} />
            {asks.length > 0 && (
              <ul className="m-0 grid gap-1 border-t border-studio-rule pt-2" style={{ listStyle: 'none', padding: 0 }}>
                {asks.map((r) => <li key={r.kind} className="text-[13px] text-studio-muted">{Kinds.labelOf(r.kind)} → {called}</li>)}
              </ul>
            )}
          </div>
        )}
      </div>
    </section>
  )
}

function ChoiceTable({ draft, you, onChoose }) {
  const name = useId()
  const labels = Kinds.choiceLabels(you)
  return (
    <div className="grid items-start gap-3 md:grid-cols-2">
      {sectionsOf(groupsOf(draft.kinds)).map((g) => (g.id === 'decisions'
        ? <DecisionSection key="decisions" ask={g.ask} decide={g.decide} name={name} labels={labels} onChoose={onChoose} />
        : (
          <section key={g.id} aria-label={g.title} className="min-w-0 border border-studio-rule p-3">
            <h3 className="m-0 mb-1 text-xs font-semibold text-studio-muted">{g.title}</h3>
            <GroupTable rows={g.rows} name={name} labels={labels} onChoose={onChoose} />
          </section>
        )))}
    </div>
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
