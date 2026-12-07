import { useCallback, useEffect, useMemo, useState } from 'react'
import { TerminalTable, TerminalButton, TerminalDialog, TerminalInput } from '@quantumwake/terminal-ux-components'
import { RefreshCw } from 'lucide-react'
import { api } from '../../api'
import { Panel, Empty, Chip, DialogActions, muted } from '../TenantsPanel'
import { REVERSAL_REFUSAL_TEXT, CONSOLE_ERROR_TEXT, MAX_NOTE_LEN, fmtAbsolute, fmtRelative } from './shared'

// batchesFrom groups the audit's PER-NAMESPACE rows into per-BATCH
// summaries — ListNamespaceMoves answers one row per moved namespace
// (cluster/pkg/postgres/namespacemove.go), but a move is a batch and the
// history is a list of moves. A batch's rows share from/to tenant,
// moved_at and note (executeNamespaceMove writes them in one pass), and
// reversal is all-or-nothing per batch (ReverseNamespaceMove refuses the
// whole thing on any item refusal), so "reversed" is true only when every
// row in the batch carries a reversed_at.
function batchesFrom(audits) {
  const byBatch = new Map()
  for (const a of audits) {
    const b = byBatch.get(a.batch_id) || {
      batch_id: a.batch_id, from: a.from_tenant_slug, to: a.to_tenant_slug,
      moved_at: a.moved_at, moved_by: a.moved_by, note: a.note, rows: [],
    }
    b.rows.push(a)
    byBatch.set(a.batch_id, b)
  }
  return [...byBatch.values()]
    .map((b) => ({
      ...b,
      count: b.rows.length,
      reversed: b.rows.every((r) => r.reversed_at),
      reversed_at: b.rows.find((r) => r.reversed_at)?.reversed_at || null,
      reversed_note: b.rows.find((r) => r.reversed_note)?.reversed_note || '',
    }))
    .sort((a, b) => new Date(b.moved_at) - new Date(a.moved_at))
}

// consoleProblem: the credential gate's answers in one plain sentence.
// The console never presents a token itself (its nginx injects one), so a
// 401 or a 403 console_only is a deployment fault rather than anything an
// operator did, and says so instead of showing a bare status.
function consoleProblem(status, data) {
  const code = data?.code || (status === 503 ? 'console_credential_unset' : 'console_only')
  return CONSOLE_ERROR_TEXT[code] ||
    'The console is not allowed to do this: check the console credential this deployment injects.'
}

function ReverseDialog({ batch, onClose, onDone, onToast }) {
  const [typed, setTyped] = useState('')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [refusals, setRefusals] = useState(null) // the 409 body's per-namespace items
  const [error, setError] = useState(null)
  if (!batch) return null
  const ready = typed === batch.from && !busy

  const close = () => { if (!busy) { setTyped(''); setNote(''); setRefusals(null); setError(null); onClose() } }

  const reverse = async () => {
    if (!ready) return // the double-submit guard, alongside the disabled button
    setBusy(true)
    setError(null)
    const { status, data, transportError } = await api.namespaceMoveReverse(batch.batch_id, note)
    setBusy(false)
    if (status === 200) {
      onToast(`batch ${batch.batch_id} reversed — ${batch.count} namespace${batch.count === 1 ? '' : 's'} restored to ${batch.from}`)
      onDone(); close()
      return
    }
    if (status === 409) { setRefusals((data?.namespaces || []).filter((n) => n.refusal)); return }
    if (status === 404) { setError('the directory no longer knows this batch — reload the history.'); return }
    if (status === 503 || status === 403 || status === 401) { setError(consoleProblem(status, data)); return }
    if (status === 0) {
      setError('The answer never arrived, but the reversal may still have committed — reload the history before trying again. ' + transportError)
      return
    }
    setError(data?.error || `reverse failed (HTTP ${status}) — reload the history before trying again; it may still have committed.`)
  }

  return (
    <TerminalDialog isOpen onClose={close} title="reverse move" width="32rem">
      <div className="grid gap-3 p-1">
        <p className={muted}>
          Restores {batch.count} namespace{batch.count === 1 ? '' : 's'} to <span className="font-mono text-midnight-text-body">{batch.from}</span>{' '}
          exactly as they were before this batch — tenant, owner, scope and grants. Refused as a whole if any old owner's seat is gone,
          any namespace moved again since, or a display name now collides back in {batch.from}.
        </p>
        <p className={muted}>Type the SOURCE tenancy's slug to confirm: <span className="font-mono text-midnight-text-body">{batch.from}</span></p>
        <TerminalInput autoFocus value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={batch.from}
          onKeyDown={(e) => { if (e.key === 'Enter' && ready) reverse() }} />
        <TerminalInput value={note} onChange={(e) => setNote(e.target.value.slice(0, MAX_NOTE_LEN))}
          placeholder={`why this is being reversed (optional, ≤${MAX_NOTE_LEN})`} />
        {error && <div className="border border-midnight-danger/40 bg-midnight-danger/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-danger-bright">{error}</div>}
        {refusals && (
          <div className="grid max-h-48 gap-1 overflow-auto">
            <span className="text-[11px] text-midnight-danger-bright">Refused — nothing was written:</span>
            {refusals.map((n) => (
              <div key={n.namespace} className="border border-midnight-danger/40 bg-midnight-danger/10 px-2 py-1 text-[11px]">
                <span className="font-mono text-midnight-text-body">{n.namespace}</span>:{' '}
                <span className="text-midnight-danger-bright">{REVERSAL_REFUSAL_TEXT[n.refusal] || n.refusal}</span>
                {n.dropped_grantees?.length > 0 && (
                  <span className="text-midnight-text-subdued"> (grants not restored for: {n.dropped_grantees.join(', ')})</span>
                )}
              </div>
            ))}
          </div>
        )}
        <DialogActions onCancel={close} onOk={reverse} ok={busy ? 'reversing…' : 'reverse'} disabled={!ready} />
      </div>
    </TerminalDialog>
  )
}

// HistoryPanel — the audit history, one row per BATCH, newest first, with
// the reversal each un-reversed batch still allows. It is also where an
// operator is sent whenever a move's outcome is unknown (a 504 from the
// console's nginx, a dropped connection): this list is the only honest
// answer to "did it commit?".
export default function HistoryPanel({ onToast }) {
  const [audits, setAudits] = useState(null)
  const [problem, setProblem] = useState(null)
  const [reversing, setReversing] = useState(null)

  const refresh = useCallback(async () => {
    const { status, data, transportError } = await api.namespaceMoves(500)
    if (status === 200) { setProblem(null); setAudits(data.moves || []); return }
    if (status === 503 || status === 403 || status === 401) { setProblem(consoleProblem(status, data)); setAudits([]); return }
    setProblem(status === 0 ? 'could not reach the directory: ' + transportError : (data?.error || `history load failed (HTTP ${status})`))
    setAudits([])
  }, [])
  useEffect(() => { refresh() }, [refresh])

  const batches = useMemo(() => batchesFrom(audits || []), [audits])

  const body = () => {
    if (audits === null) return <Empty>loading…</Empty>
    if (problem) return <Empty>{problem}</Empty>
    if (batches.length === 0) return <Empty>no moves yet</Empty>
    return (
      <TerminalTable
        className="h-full"
        stickyHeader
        columns={[
          { key: 'batch_id', label: 'batch', render: (b) => (
            <span className="font-mono text-[11px] text-midnight-text-subdued" title={b.batch_id}>{b.batch_id.slice(0, 8)}…</span>
          ) },
          { key: 'moved_at', label: 'when', align: 'right', render: (b) => (
            <span className="tabular-nums" title={fmtAbsolute(b.moved_at)}>{fmtRelative(b.moved_at)}</span>
          ) },
          { key: 'route', label: 'from → to', render: (b) => (
            <span className="font-mono text-midnight-text-body">{b.from} → {b.to}</span>
          ) },
          { key: 'count', label: 'namespaces', align: 'right', render: (b) => <span className="tabular-nums">{b.count.toLocaleString()}</span> },
          { key: 'moved_by', label: 'by', render: (b) => <span className="text-midnight-text-subdued">{b.moved_by}</span> },
          { key: 'note', label: 'note', render: (b) => (
            <span className="block max-w-[28ch] truncate" title={b.note || ''}>{b.note || <span className="text-midnight-text-subdued">—</span>}</span>
          ) },
          { key: 'reversed', label: 'reversed', render: (b) => b.reversed ? (
            // items-start, or the Chip stretches to the whole column: it is
            // an inline-flex badge inside a flex COLUMN, which stretches
            // its children across the cross axis by default.
            <span className="flex flex-col items-start gap-0.5">
              <Chip color="#f59e0b">reversed</Chip>
              <span className="text-[10px] text-midnight-text-subdued" title={fmtAbsolute(b.reversed_at)}>{fmtRelative(b.reversed_at)}{b.reversed_note ? ` · ${b.reversed_note}` : ''}</span>
            </span>
          ) : <span className="text-midnight-text-subdued">no</span> },
          { key: 'actions', label: '', align: 'right', render: (b) => !b.reversed && (
            <TerminalButton size="small" variant="ghost" onClick={() => setReversing(b)}>reverse</TerminalButton>
          ) },
        ]}
        rows={batches}
        rowKey={(b) => b.batch_id}
      />
    )
  }

  return (
    <div className="h-full min-h-0 p-3">
      <Panel title="Move history" count={batches.length || undefined}
        action={<TerminalButton size="small" variant="ghost" icon={<RefreshCw className="h-3 w-3" />} onClick={refresh}>refresh</TerminalButton>}
        className="h-full">
        {body()}
      </Panel>
      <ReverseDialog batch={reversing} onClose={() => setReversing(null)} onDone={refresh} onToast={onToast} />
    </div>
  )
}
