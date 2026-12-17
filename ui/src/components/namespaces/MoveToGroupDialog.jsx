import { useEffect, useReducer, useRef, useState } from 'react'
import { TerminalButton, TerminalDialog, TerminalSelect, TerminalTable, KeyValueList, Notice, Callout } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import { muted, fmtShort } from '../TenantsPanel'
import {
  STEPS, LIMITS, canCancel, canConfirm, fmtBytes, groupChoices, initialMove, isFinal, moveReducer,
  newestFirst, pollTransfer, reasonText, runningOf, stepStatus, watchAway,
} from './transfers'

// MoveToGroupDialog — RFC-0036 step 4. The operator moves one namespace to
// another node group: choose the group, check, confirm, watch, and read the
// history. Same shape as the RFC-0023 org move (dry run, confirm, result,
// history), in one dialog. The rules and the words are in transfers.js.
//
// The row listing does not say that a transfer runs, so this dialog asks for
// the transfers of ONE namespace when it opens, and never polls the list.

export function Reasons({ reasons }) {
  if (!reasons?.length) return null
  return (
    <div className="grid gap-1 border border-midnight-danger/40 bg-midnight-danger/10 px-3 py-2 text-[13px] text-midnight-danger-bright">
      <b>The move cannot start</b>
      <ul className="m-0 grid gap-0.5 pl-5" style={{ listStyle: 'disc' }}>
        {reasons.map((r) => <li key={r.code} data-code={r.code}>{reasonText(r)}</li>)}
      </ul>
    </div>
  )
}

export function CheckResult({ check }) {
  if (!check) return null
  return (
    <div className="grid gap-2">
      <KeyValueList items={[
        { label: 'From', value: check.source_group, mono: true },
        { label: 'To', value: check.target_group, mono: true },
        { label: 'Size', value: fmtBytes(check.bytes) },
        { label: 'Needed in the new group (size + 20%)', value: fmtBytes(check.needed_bytes) },
        { label: 'Free space in the new group', value: check.target_free_bytes == null ? 'unknown' : fmtBytes(check.target_free_bytes) },
      ]} />
      {check.gaps?.length > 0 && (
        <ul className={`m-0 grid gap-0.5 pl-5 ${muted}`} style={{ listStyle: 'disc' }} data-gaps>
          {check.gaps.map((g) => <li key={g}>{g}</li>)}
        </ul>
      )}
      {check.ok ? <p className={`m-0 ${muted}`}>The check passed. You can start the move.</p> : <Reasons reasons={check.reasons} />}
    </div>
  )
}

export function Limits() {
  return (
    <Callout title="What a move does">
      <ul className="m-0 grid gap-0.5 pl-5" style={{ listStyle: 'disc' }}>
        {LIMITS.map((l) => <li key={l}>{l}</li>)}
      </ul>
    </Callout>
  )
}

const MARK = { passed: '✓', current: '●', later: '○' }
const TONE = { passed: 'text-midnight-text-body', current: 'font-semibold text-midnight-info-bright', later: 'text-midnight-text-subdued' }

export function Progress({ transfer }) {
  return (
    <div className="grid gap-2">
      <p className={`m-0 ${muted}`}>
        Moving to <span className="font-mono text-midnight-text-body">{transfer.target_group}</span> from <span className="font-mono text-midnight-text-body">{transfer.source_group}</span>.
      </p>
      <ol className="m-0 grid list-none gap-1 p-0" data-state={transfer.state}>
        {STEPS.map((s) => {
          const st = stepStatus(transfer, s.state)
          return <li key={s.state} data-step={s.state} data-status={st} className={`text-[13px] ${TONE[st]}`}><span className="inline-block w-5" aria-hidden>{MARK[st]}</span>{s.label}</li>
        })}
      </ol>
      {transfer.state === 'failed' && <Notice lead="The move failed.">{transfer.error || 'The directory gave no reason.'} The namespace stays in {transfer.source_group}.</Notice>}
      {transfer.state === 'cancelled' && <Notice lead="The move was cancelled.">The namespace stays in {transfer.source_group}.</Notice>}
      {!!transfer.release_owed?.length && <Notice lead="Releasing the old group.">The directory still asks {transfer.release_owed.length} member{transfer.release_owed.length === 1 ? '' : 's'} to accept writes again, and tries again until it works.</Notice>}
      {transfer.state === 'done' && <p className={`m-0 ${muted}`}>The namespace is now in {transfer.target_group}. The old copy is still in {transfer.source_group}.</p>}
    </div>
  )
}

// historyColumns: one row for each transfer.
export const historyColumns = () => [
  { key: 'created_at', label: 'started', render: (t) => <span title={t.created_at}>{fmtShort(t.created_at)}</span> },
  { key: 'route', label: 'move', render: (t) => <span className="font-mono">{t.source_group} → {t.target_group}</span> },
  { key: 'state', label: 'state', render: (t) => <span className={t.state === 'failed' ? 'text-midnight-danger-bright' : t.state === 'done' ? 'text-midnight-text-body' : 'text-midnight-text-subdued'}>{t.state}</span> },
  { key: 'error', label: 'note', render: (t) => <span className="block max-w-[24ch] truncate" title={t.error || ''}>{t.error || '—'}</span> },
  { key: 'created_by', label: 'by', render: (t) => t.created_by || '—' },
]

export function TransferHistory({ transfers }) {
  const rows = newestFirst(transfers)
  if (!rows.length) return <p className={`m-0 ${muted}`}>No transfers of this namespace yet.</p>
  return <TerminalTable columns={historyColumns()} rows={rows} rowKey={(t) => t.id} />
}

// MoveActions: the buttons. "move now" shows only after a check that passed
// for the group that is chosen now; "cancel the move" only before switching.
export function MoveActions({ s, busy, running, onClose, onCheck, onConfirm, onCancel }) {
  const state = s.transfer?.state
  const ended = s.transfer && isFinal(state)
  return (
    <div className="flex justify-end gap-2 pt-1">
      <TerminalButton size="small" variant="ghost" onClick={onClose}>{ended ? 'close' : running ? 'close (the move goes on)' : 'cancel'}</TerminalButton>
      {s.transfer && canCancel(state) && <TerminalButton size="small" variant="ghost" disabled={!!s.transfer.cancel_requested} onClick={onCancel}>{s.transfer.cancel_requested ? 'cancelling…' : 'cancel the move'}</TerminalButton>}
      {!running && !s.transfer && <TerminalButton size="small" variant="ghost" disabled={!s.target || busy} onClick={onCheck}>{s.phase === 'checking' ? 'checking…' : 'check'}</TerminalButton>}
      {!running && !s.transfer && canConfirm(s) && <TerminalButton size="small" onClick={onConfirm}>move now</TerminalButton>}
    </div>
  )
}

const errorText = (e) => e?.message || String(e)

export default function MoveToGroupDialog({ row, nodes, groups, onClose, onChanged, onToast, onMoving }) {
  const [s, dispatch] = useReducer(moveReducer, initialMove)
  const [history, setHistory] = useState(null)
  // The dialog stays mounted when the operator closes it while the move goes
  // on (row becomes null), and the poll and the end of the move still need the
  // namespace. `open` is the row's namespace; `ns` falls back to the one the
  // transfer names, and `label` keeps the display name from the last row.
  const open = row?.namespace
  const ns = open ?? s.transfer?.namespace
  const labelRef = useRef('')
  if (row) labelRef.current = row.display_name || ''
  const label = labelRef.current || ns

  // Watches of moves whose dialog was left (see the open effect); all stop on unmount.
  const away = useRef([])
  useEffect(() => () => { away.current.forEach((stop) => stop()); away.current = [] }, [])

  const loadHistory = () => api.namespaceTransfers(ns).then((out) => { setHistory(out.transfers || []); return out.transfers || [] })

  // On open: read the history. A transfer that still runs is shown at once.
  useEffect(() => {
    if (!open) return undefined
    let alive = true
    // The dialog of another namespace is open now while this one's move runs:
    // keep watching it, so its mark clears when it ends.
    const left = s.transfer
    if (left && !isFinal(left.state) && left.namespace && left.namespace !== open) {
      away.current.push(watchAway({
        transfer: left, load: api.transfer,
        onEnded: () => { onMoving?.(left.namespace, false); onChanged?.() },
      }))
    }

    setHistory(null)
    dispatch({ type: 'target', target: '' })
    api.namespaceTransfers(open).then((out) => {
      if (!alive) return
      const list = out.transfers || []
      setHistory(list)
      const live = runningOf(list)
      onMoving?.(open, !!live) // the mark follows what the directory says
      if (live) dispatch({ type: 'transfer', transfer: live })
    }, (e) => alive && dispatch({ type: 'error', error: errorText(e) }))
    return () => { alive = false }
  }, [open])

  const id = s.transfer?.id
  const state = s.transfer?.state
  const final = isFinal(state)
  // Poll the transfer every 2 s until it ends (pollTransfer). The effect
  // depends on the id and on "final" only, NOT on the state: a copy stays in
  // one state for minutes, and the poll must go on. An error is shown and the
  // poll goes on; the next good answer clears it.
  useEffect(() => {
    if (!id || final) return undefined
    return pollTransfer({
      id, load: api.transfer,
      onTransfer: (t) => dispatch({ type: 'transfer', transfer: t }),
      onError: (e) => dispatch({ type: 'error', error: errorText(e) }),
    })
  }, [id, final])

  // Tell the table whether this namespace is moving, and refresh at the end.
  useEffect(() => {
    if (!id || !ns) return
    onMoving?.(ns, !isFinal(state))
    if (!isFinal(state)) return
    loadHistory().catch(() => {})
    onChanged?.()
    if (state === 'done') onToast?.(`${label} moved to ${s.transfer.target_group}`)
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, state])

  if (!row) return null
  const choices = groupChoices(nodes, groups, row.node_id)
  const running = s.phase === 'running' || s.phase === 'starting'
  const busy = s.phase === 'checking' || s.phase === 'starting'

  const check = async () => {
    dispatch({ type: 'check' })
    try { dispatch({ type: 'checked', check: await api.checkMove(ns, s.target) }) }
    catch (e) { dispatch({ type: 'error', error: errorText(e) }) }
  }
  const confirm = async () => {
    dispatch({ type: 'start' })
    try { dispatch({ type: 'transfer', transfer: await api.startMove(ns, s.target) }) }
    catch (e) { dispatch({ type: 'error', error: errorText(e) }) }
  }
  const cancel = async () => {
    try { dispatch({ type: 'transfer', transfer: await api.cancelTransfer(id) }) }
    catch (e) { dispatch({ type: 'error', error: errorText(e) }) }
  }

  return (
    <TerminalDialog isOpen onClose={onClose} title="move to another group" width="40rem">
      <div className="grid gap-3 p-1">
        <p className={`m-0 ${muted}`}>
          <span className="font-mono text-midnight-text-body">{row.display_name || ns}</span> is in <span className="font-mono text-midnight-text-body">{row.node_id}</span>.
        </p>
        {!running && !isFinal(state) && (
          <>
            <label className="grid gap-1 text-[13px] text-studio-faint">
              Move it to this group
              <TerminalSelect value={s.target} onChange={(v) => dispatch({ type: 'target', target: v })} disabled={busy}
                options={[{ value: '', label: 'choose a group…' }, ...choices]} />
            </label>
            <Limits />
            <CheckResult check={s.check} />
          </>
        )}
        {s.transfer && <Progress transfer={s.transfer} />}
        {s.error && <p role="alert" className="m-0 text-[13px] text-midnight-danger-bright">{s.error}</p>}
        <MoveActions s={s} busy={busy} running={running} onClose={onClose} onCheck={check} onConfirm={confirm} onCancel={cancel} />
        <div className="grid gap-1.5 border-t border-midnight-accent/20 pt-2">
          <span className="text-xs font-medium text-studio-faint">Transfers of this namespace</span>
          {history ? <TransferHistory transfers={history} /> : <p className={`m-0 ${muted}`}>loading…</p>}
        </div>
      </div>
    </TerminalDialog>
  )
}
