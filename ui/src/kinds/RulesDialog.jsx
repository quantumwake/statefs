// RulesDialog.jsx: an administrator sets, changes or turns off the limits of
// one channel (RFC-0035 §4.7, screen 1), in two steps: choose, then check.
// The two consoles have the same copy of this file (lib/allowedKinds.js).
//
// The dialog reads the limits when it opens, and again before the save. If
// another administrator changed them in that time, it saves nothing and
// shows the new limits. So a list on the screen that is old is never saved.
//
// `load` answers {rules, writers, names}; writers = null when the accounts
// could not be read. `save` takes the rules, or null to turn them off. `extra`
// draws more under the choices, from the limits that are stored now.
// `embedded` draws the same steps in the window that is already open, instead
// of a second window. `compact` hides the pictures. `cancelLabel` is the word
// on the button that leaves without saving.
import { useEffect, useState } from 'react'
import { TerminalButton, TerminalDialog, Notice } from '@quantumwake/terminal-ux-components'
import * as Kinds from '../lib/allowedKinds'
import { Buttons, DialogBody, Facts, Problem, Result, RulesEditor, draftResult } from './RulesEditor'

const faint = 'text-[13px] leading-relaxed text-studio-faint'
const CHANGE = {
  on: 'You turn on the limits. Before this, everyone who can write here could post anything.',
  off: 'You turn off the limits. Everyone who can write here can post anything again.',
  less: 'Some accounts can post less than before.',
  more: 'Some accounts can post more than before.',
}
const SAVE = { on: 'Turn on the limits', off: 'Turn off the limits' }

// Losers: the names of the accounts that can post less. Accounts that lose
// the same types are in one sentence.
function Losers({ rows, writers, names }) {
  if (!writers) return <Notice lead="The accounts could not be read.">So this window cannot say who can post less after this change.</Notice>
  if (!rows.length) return null
  return (
    <div className="grid gap-2 bg-studio-ground p-3 text-[13px] text-studio-text">
      <b>These accounts can post less after this change</b>
      <ul className="m-0 grid max-h-48 gap-1.5 overflow-y-auto pl-5" style={{ listStyle: 'disc' }}>
        {rows.map((r) => <li key={r.loses.join()}><b>{r.usernames.map(names).join(', ')}</b> <span className="text-studio-muted">can no longer {Kinds.join(r.loses, 'or')}.</span></li>)}
      </ul>
    </div>
  )
}

// WIDTH: room for the one table of choices: a name and three columns.
const WIDTH = 'min(46rem, calc(100vw - 2rem))'

export function RulesDialog({ open, title, place, channel, you, load, save, extra, onClose, onSaved, embedded = false, compact = false, cancelLabel = 'Cancel' }) {
  const [data, setData] = useState(null) // what load answered
  const [draft, setDraft] = useState(null)
  const [checking, setChecking] = useState(false)
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [tick, setTick] = useState(0)

  const show = (d) => { setData(d); setDraft(Kinds.draftOf(d.rules, channel)); setChecking(false) }
  useEffect(() => {
    if (!open) return undefined
    let alive = true
    setData(null); setDraft(null); setErr(''); setChecking(false); setBusy(false)
    load().then((d) => alive && show(d), (e) => alive && setErr(Kinds.limitErrorWords(e, place)))
    return () => { alive = false }
  }, [open, tick]) // eslint-disable-line react-hooks/exhaustive-deps

  if (!open) return null
  const after = draft && Kinds.rulesFrom(draft)
  const change = data && Kinds.changeOf(data.rules, after)

  const commit = async () => {
    setErr(''); setBusy(true)
    try {
      const now = await load()
      if (!Kinds.sameRules(now.rules, data.rules)) {
        show(now)
        return setErr('Another administrator changed the limits while this window was open. These are the new limits. Nothing of yours is saved.')
      }
      await save(after)
      onSaved(after)
    } catch (e) {
      setErr(`Not saved. ${Kinds.limitErrorWords(e, place)}`)
    } finally { setBusy(false) }
  }

  const cancel = <TerminalButton size="small" variant="ghost" onClick={onClose}>{cancelLabel}</TerminalButton>
  const frame = (footer, body) => {
    if (embedded) {
      return (
        <div className="flex h-full min-h-0 flex-col">
          <div className="min-h-0 flex-1 overflow-y-auto">{body}</div>
          <div className="flex-none">{footer}</div>
        </div>
      )
    }
    return <TerminalDialog isOpen onClose={onClose} title={title} width={WIDTH}><DialogBody footer={footer}>{body}</DialogBody></TerminalDialog>
  }

  // Without the stored limits there is nothing safe to edit.
  if (!data) {
    return frame(<Buttons>{cancel}{err && <TerminalButton size="small" onClick={() => setTick(tick + 1)}>Try again</TerminalButton>}</Buttons>,
      err ? <Problem>{err}</Problem> : <p className={`m-0 ${faint}`} role="status">Reading the limits…</p>)
  }

  if (!checking) {
    const blocked = change === 'same' || !!Kinds.rulesError(after)
    return frame(
      <>
        <Result pinned>{draftResult(draft, you)}</Result>
        <Buttons>{cancel}<TerminalButton size="small" disabled={blocked} onClick={() => { setErr(''); setChecking(true) }}>Continue</TerminalButton></Buttons>
      </>,
      <>
        <Problem>{err}</Problem>
        <RulesEditor draft={draft} onChange={setDraft} place={place} channel={channel} you={you} compact={compact} />
        {extra?.(data.rules)}
      </>)
  }

  const openToAll = after?.everyone.includes(Kinds.DECISION)
  const kept = change === 'off' && (data.writers || []).some((w) => w.kinds.length)
  return frame(
    <>
      <Problem>{err}</Problem>
      <Buttons>
        <TerminalButton size="small" variant="ghost" disabled={busy} onClick={() => { setErr(''); setChecking(false) }}>Back</TerminalButton>
        <TerminalButton size="small" disabled={busy} onClick={commit}>{busy ? 'Saving…' : SAVE[change] || 'Save'}</TerminalButton>
      </Buttons>
    </>,
    <>
      <p className="m-0 text-[13px] leading-relaxed text-studio-text">{CHANGE[change]}</p>
      {change !== 'off' && <Result>{draftResult(draft, you)}</Result>}
      {change !== 'off' && <Losers rows={Kinds.losersOf(data.rules, after, data.writers || [])} writers={data.writers} names={data.names} />}
      {kept && <p className={`m-0 ${faint}`}>The accounts keep the types that were chosen for them. These count again if you turn on the limits later.</p>}
      {openToAll && <Notice lead="Check this.">Everyone who can write here can approve requests. An agent could then approve its own requests.</Notice>}
      <Facts off={change === 'off'} />
    </>)
}
