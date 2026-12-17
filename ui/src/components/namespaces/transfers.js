// transfers.js — the words and rules of the "Move to another group" screen
// (RFC-0036 §5.3, §5.4, §6). No React here, so each rule has a plain test.

// The steps of a move, in order. `done` is the last one.
export const STEPS = [
  { state: 'checking', label: 'Checking' },
  { state: 'copying', label: 'Copying the files' },
  { state: 'comparing', label: 'Comparing the copies' },
  { state: 'switching', label: 'Switching the owner' },
  { state: 'done', label: 'Done' },
]

export const FINAL_STATES = ['done', 'failed', 'cancelled']
export const isFinal = (state) => FINAL_STATES.includes(state)

// A move can stop until it starts to switch. From `switching` on, the
// directory commits one transaction, so the console offers no Cancel.
export const CANCEL_STATES = ['checking', 'copying', 'comparing']
export const canCancel = (state) => CANCEL_STATES.includes(state)

// The limits of this version (RFC-0036 §6), shown before the operator confirms.
export const LIMITS = [
  'Writes stop from the start to the end of the move. Reads work.',
  'The old copy stays in the old group and still uses its disk. Removing it comes in a later release.',
  'Programs with an older client may need a restart.',
]

// stepStatus: how one step looks for a transfer. `failed` and `cancelled`
// keep every step as "later": the directory does not say which step broke.
export function stepStatus(transfer, step) {
  const at = STEPS.findIndex((s) => s.state === transfer.state)
  if (at < 0) return 'later'
  const mine = STEPS.findIndex((s) => s.state === step)
  if (transfer.state === 'done') return 'passed'
  if (mine < at) return 'passed'
  return mine === at ? 'current' : 'later'
}

export const newestFirst = (transfers) =>
  [...(transfers || [])].sort((a, b) => String(b.created_at).localeCompare(String(a.created_at)))

// The newest transfer that still runs, if any.
export const runningOf = (transfers) => newestFirst(transfers).find((t) => !isFinal(t.state)) || null

// The dialog's state, as a pure reducer. phase:
//   choose   the operator picks a group
//   checking the dry run runs
//   checked  the dry run answered (`check`)
//   starting the real request was sent
//   running  a transfer exists (`transfer`); the dialog polls it
export const initialMove = { phase: 'choose', target: '', check: null, transfer: null, error: '' }

export function moveReducer(s, e) {
  switch (e.type) {
    case 'target': return { ...initialMove, target: e.target }
    case 'check': return { ...s, phase: 'checking', check: null, error: '' }
    case 'checked': return { ...s, phase: 'checked', check: e.check }
    case 'start': return { ...s, phase: 'starting', error: '' }
    case 'transfer': return { ...s, phase: 'running', transfer: e.transfer, error: '' }
    case 'error': return { ...s, phase: s.transfer ? 'running' : s.check ? 'checked' : 'choose', error: e.error }
    default: return s
  }
}

// canConfirm: only a dry run that said ok, for the group that is chosen now.
export const canConfirm = (s) => s.phase === 'checked' && !!s.check && s.check.ok === true && s.check.target_group === s.target

// The dry run's refusal codes (RFC-0036 §5.4) in plain words. The directory
// sends its own text too; this is the fallback for a code that has none.
export const REASON_FALLBACK = {
  same_group: 'The namespace is in this group already.',
  namespace_deleted: 'The namespace is in the trash.',
  transfer_running: 'This namespace has a transfer already.',
  target_unknown: 'The new group does not exist.',
  target_cordoned: 'The new group is cordoned.',
  target_no_leader: 'The new group has no leader.',
  source_no_leader: 'The old group has no leader.',
  target_no_space: 'The new group has not enough free space.',
  target_has_old_copy: 'The new group still has an old copy of this namespace.',
  tickets_off: 'The directory does not mint tickets, so a member could not refuse a write for another group.',
}
export const reasonText = (r) => r.text || REASON_FALLBACK[r.code] || r.code

export function fmtBytes(n) {
  if (n == null || Number.isNaN(Number(n))) return 'unknown'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let v = Number(n)
  let i = 0
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++ }
  return `${i === 0 ? v : v.toFixed(v >= 100 ? 0 : 1)} ${units[i]}`
}

// groupChoices: the groups an operator can pick, without the current one.
// `groups` maps a group id to its instances (the console's own view).
export function groupChoices(nodes, groups, current) {
  return (nodes || []).filter((n) => n.node_id !== current).map((n) => {
    const members = groups?.[n.node_id]?.instances || []
    const leader = members.find((m) => m.role === 'PRIMARY' && m.status !== 'DEAD')
    const parts = [`${members.length} member${members.length === 1 ? '' : 's'}`, leader ? `leader ${leader.instance_id}` : 'no leader']
    if (n.status && n.status !== 'ACTIVE') parts.push(n.status.toLowerCase())
    return { value: n.node_id, label: `${n.node_id} — ${parts.join(', ')}` }
  })
}

// toCheck maps the directory's dry-run answer ({dry_run, check: {ok,
// refusals[{code,message}], size_bytes, target_free_bytes?, ...}}) to the
// shape this screen reads. One place owns the wire names, so the dialog
// never reads a field the directory does not send.
export function toCheck(out) {
  const c = out?.check || out || {}
  return {
    ok: c.ok === true,
    namespace: c.namespace,
    source_group: c.source_group,
    target_group: c.target_group,
    // size_known is false when the source leader reported no size: the size
    // is then unknown (null), not 0, and the disk test was not run.
    bytes: c.size_known === false ? null : (c.size_bytes ?? 0),
    needed_bytes: c.size_known === false ? null : (c.needed_bytes ?? null),
    gaps: c.gaps || [],
    target_free_bytes: c.target_free_bytes ?? null,
    reasons: (c.refusals || []).map((r) => ({ code: r.code, text: r.message })),
  }
}

// refusedText: one line for a start the directory refused (409 with the
// check), so the operator sees why instead of a bare status.
export function refusedText(out) {
  const reasons = toCheck(out).reasons
  if (!reasons.length) return out?.error || 'The directory refused the move.'
  return reasons.map(reasonText).join(' ')
}

// pollTransfer asks for one transfer every `every` ms until it is final, and
// answers a stop function. An error is passed to onError and the poll goes
// on: a short break in the connection must not end it, and the next good
// answer clears the error. It does not depend on the state: it keeps asking
// while the state stays the same (a long copy is `copying` for minutes).
// STOP: an onError that answers it ends the poll (a transfer that is gone).
export const STOP = 'stop'

export function pollTransfer({ id, load, onTransfer, onError, every = POLL_MS }) {
  let alive = true
  let timer = null
  const arm = () => {
    timer = setTimeout(async () => {
      try {
        const t = await load(id)
        if (!alive) return
        onTransfer(t)
        if (isFinal(t.state)) return
      } catch (e) {
        if (!alive) return
        if (onError(e) === STOP) return
      }
      arm()
    }, every)
  }
  arm()
  return () => { alive = false; clearTimeout(timer) }
}

// watchAway keeps asking for a transfer whose dialog was left (the operator
// opened the dialog of another namespace while it ran), and calls onEnded
// once, when it is final. Without it the "moving" mark of that namespace
// would stay for ever. Answers a stop function.
export function watchAway({ transfer, load, onEnded, every }) {
  return pollTransfer({
    id: transfer.id, load, every,
    onTransfer: (t) => { if (isFinal(t.state)) onEnded(t) },
    // A transfer the directory no longer knows ends the watch, and its mark.
    onError: (e) => { if (e?.status !== 404) return undefined; onEnded({ ...transfer, state: 'gone' }); return STOP },
  })
}

export const POLL_MS = 2000
