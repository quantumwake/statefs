// indexes.jsx — the namespace inspector's Indexes section: every index the
// namespace declares, with its kind, its field, and each member's state
// and build progress, plus the three changes an owner or admin makes.
// Each change opens a dialog (the console's rule: the reading surface
// stays calm): add asks for a name, a kind and a field picked from the
// namespace's columns; drop and rebuild ask to confirm.
//
// An index added to a namespace that already holds rows is built over
// those rows on every member; a large namespace builds in the background,
// so the section re-reads every two seconds while any index is not ready.
import { useCallback, useEffect, useState } from 'react'
import { TerminalButton, TerminalDialog, TerminalDialogConfirmation, TerminalInput, TerminalMeter, TerminalSelect } from '@quantumwake/terminal-ux-components'
import { Plus, RotateCcw, Trash2 } from 'lucide-react'
import { api } from '../../api'
import { Actions, Empty, ErrorLine, Field, DialogActions, muted } from '../../ui/bits'
import { KINDS, KIND_WORDS, METRICS, columnOptions, definitionError, definitionOf, indexStatus, memberProgress, needsPolling, rowsWord } from '../../lib/indexes'

const POLL_MS = 2000

// useIndexDetail reads the detail, again every POLL_MS while an index is
// building or a member has not reported it, and on `tick`.
function useIndexDetail(namespace, tick) {
  const [detail, setDetail] = useState(null)
  const [error, setError] = useState('')
  useEffect(() => {
    let alive = true
    let timer = null
    const read = async () => {
      try {
        const out = await api.namespaceIndexes(namespace)
        if (!alive) return
        setDetail(out); setError('')
        if (needsPolling(out)) timer = setTimeout(read, POLL_MS)
      } catch (e) {
        if (alive) setError(e.message || String(e))
      }
    }
    read()
    return () => { alive = false; clearTimeout(timer) }
  }, [namespace, tick])
  return { detail, error }
}

const STATUS_WORDS = { ready: 'ready', building: 'building', waiting: 'waiting for members' }
const STATUS_TONE = { ready: 'text-studio-muted', building: 'text-studio-link', waiting: 'text-studio-faint' }

// IndexesSection is the section's content. canManage is the lifecycle
// rule the directory enforces (the owner or an admin); without it the
// section only reads.
export function IndexesSection({ ns, canManage, log }) {
  const [tick, setTick] = useState(0)
  const [adding, setAdding] = useState(false)
  const [confirm, setConfirm] = useState(null) // { verb: 'drop' | 'rebuild', name }
  const { detail, error } = useIndexDetail(ns.namespace, tick)
  const refresh = useCallback(() => setTick((t) => t + 1), [])
  const indexes = detail?.indexes || []

  const act = async () => {
    const { verb, name } = confirm
    setConfirm(null)
    try {
      if (verb === 'drop') await api.dropIndex(ns.namespace, name)
      else await api.rebuildIndex(ns.namespace, name)
      log(verb === 'drop' ? `index ${name} dropped` : `index ${name} rebuilding`)
      refresh()
    } catch (e) { log(`${verb} ${name} failed: ${e.message || e}`) }
  }

  return (
    <>
      {error && <div className="px-4 py-2"><ErrorLine error={error} /></div>}
      {!error && detail && indexes.length === 0 && (
        <Empty title="No indexes">An index finds rows by a field's value without a full scan.{canManage ? ' Add one; it is built over the rows already here.' : ''}</Empty>
      )}
      {indexes.map((row) => (
        <IndexRow key={row.name} row={row} head={detail.head} canManage={canManage}
          onDrop={() => setConfirm({ verb: 'drop', name: row.name })}
          onRebuild={() => setConfirm({ verb: 'rebuild', name: row.name })} />
      ))}
      {canManage && (
        <Actions>
          <TerminalButton size="small" icon={<Plus className="h-4 w-4" />} onClick={() => setAdding(true)}>Add index</TerminalButton>
        </Actions>
      )}
      <AddIndexDialog open={adding} ns={ns} declared={indexes} onClose={() => setAdding(false)}
        onDone={(name) => { setAdding(false); log(`index ${name} added; members build it over the existing rows`); refresh() }} />
      <TerminalDialogConfirmation isOpen={!!confirm} onClose={() => setConfirm(null)}
        title={confirm?.verb === 'drop' ? 'Drop index' : 'Rebuild index'}
        content={confirm?.verb === 'drop'
          ? `Drop ${confirm?.name}? Every member deletes what it built, and lookups on it stop. You can add it again later; it is then built again from the first row.`
          : `Rebuild ${confirm?.name}? Every member deletes what it built and builds it again from the first row. Until it is ready, lookups on it are refused.`}
        acceptLabel={confirm?.verb === 'drop' ? 'Drop index' : 'Rebuild index'} acceptVariant={confirm?.verb === 'drop' ? 'danger' : 'primary'}
        onCancel={() => setConfirm(null)} onAccept={act} />
    </>
  )
}

// IndexRow: one index — name, kind and field, its overall status, one
// meter per member, and the two actions.
function IndexRow({ row, head, canManage, onDrop, onRebuild }) {
  const status = indexStatus(row)
  return (
    <div className="border-b border-studio-rule px-4 py-3 text-[13px] last:border-b-0">
      <div className="flex items-baseline justify-between gap-3">
        <span className="min-w-0 truncate font-mono text-xs text-studio-text" title={row.name}>{row.name}</span>
        <span className={STATUS_TONE[status]}>{STATUS_WORDS[status]}</span>
      </div>
      <div className={`mt-0.5 ${muted}`}>
        {KIND_WORDS[row.type] || row.type} on <code>{row.column}</code>
        {row.type === 'vector' ? ` · ${row.dimensions} dims · ${row.metric} · ${row.model}` : ''}
      </div>
      <div className="mt-2 grid gap-1.5">
        {(row.members || []).map((m) => <MemberLine key={m.instance_id} member={m} head={head} />)}
        {(row.members || []).length === 0 && <span className={muted}>No member holds this namespace yet.</span>}
      </div>
      {canManage && (
        <div className="mt-2 flex justify-end gap-1.5">
          <TerminalButton size="small" variant="ghost" icon={<RotateCcw className="h-3.5 w-3.5" />} onClick={onRebuild}>Rebuild</TerminalButton>
          <TerminalButton size="small" variant="ghost" icon={<Trash2 className="h-3.5 w-3.5" />} onClick={onDrop}>Drop</TerminalButton>
        </div>
      )}
    </div>
  )
}

// MemberLine: one member's state and how far it has built.
function MemberLine({ member, head }) {
  const p = memberProgress(member, head)
  const who = `${member.instance_id} · ${(member.role || '').toLowerCase()}${p.dead ? ' · down' : ''}`
  if (p.reason) {
    return <div className={muted}>{who}: {p.reason}</div>
  }

  return (
    <div className="grid gap-1">
      <div className="flex items-baseline justify-between gap-3 text-[12px]">
        <span className="min-w-0 truncate text-studio-muted">{who}</span>
        <span className="flex-none text-studio-faint">{p.state} · {rowsWord(p.indexed, head)}</span>
      </div>
      <TerminalMeter size="small" value={p.ratio} />
      {p.error && <span className="text-[12px] text-studio-danger">last build error: {p.error}</span>}
    </div>
  )
}

const BLANK = { name: '', type: 'hash', column: '', dimensions: '', metric: 'cosine', model: '' }

// AddIndexDialog: name, kind, field. The field is picked from the
// namespace's columns (read from a member); a namespace with no rows yet
// has none, and the field is typed instead.
export function AddIndexDialog({ open, ns, declared, onClose, onDone }) {
  const [draft, setDraft] = useState(BLANK)
  const [columns, setColumns] = useState(null) // null: not read yet
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const set = (k) => (v) => setDraft((d) => ({ ...d, [k]: v }))

  useEffect(() => {
    if (!open) return undefined
    let alive = true
    setDraft(BLANK); setErr(''); setColumns(null)
    api.namespaceColumns(ns.namespace)
      .then((out) => alive && setColumns(out.columns || []))
      .catch(() => alive && setColumns([]))
    return () => { alive = false }
  }, [open, ns.namespace])

  const add = async () => {
    const problem = definitionError(draft, declared)
    if (problem) return setErr(problem)
    setErr(''); setBusy(true)
    try {
      const definition = definitionOf(draft)
      await api.addIndex(ns.namespace, definition)
      onDone(definition.name)
    } catch (e) {
      setErr(e.message || String(e))
    } finally { setBusy(false) }
  }

  const options = columnOptions(columns, draft.type)
  return (
    <TerminalDialog isOpen={open} onClose={onClose} title={`Add an index to ${ns.display_name || 'this namespace'}`} width="32rem">
      <div className="grid gap-3">
        <Field title="Name"><TerminalInput placeholder="by_user" value={draft.name} onChange={(e) => set('name')(e.target.value)} /></Field>
        <Field title="Kind"><TerminalSelect value={draft.type} options={KINDS} onChange={set('type')} /></Field>
        <Field title="Field (a top-level column of each row)">
          {options.length > 0
            ? <TerminalSelect value={draft.column} options={[{ value: '', label: 'choose a field' }, ...options]} onChange={set('column')} />
            : <TerminalInput placeholder={columns === null ? 'reading the columns…' : 'user'} value={draft.column} onChange={(e) => set('column')(e.target.value)} />}
        </Field>
        {draft.type === 'vector' && (
          <div className="grid grid-cols-3 gap-2">
            <Field title="Dimensions"><TerminalInput placeholder="1536" value={draft.dimensions} onChange={(e) => set('dimensions')(e.target.value.replace(/[^0-9]/g, ''))} /></Field>
            <Field title="Metric"><TerminalSelect value={draft.metric} options={METRICS} onChange={set('metric')} /></Field>
            <Field title="Model"><TerminalInput placeholder="text-embedding-3-small" value={draft.model} onChange={(e) => set('model')(e.target.value)} /></Field>
          </div>
        )}
        <p className={`m-0 ${muted}`}>
          Every member builds the index over the rows already in the namespace, then keeps it current as rows arrive.
          A large namespace builds in the background; appends go on, and lookups on the index wait until it is ready.
        </p>
        <ErrorLine error={err} />
        <DialogActions onCancel={onClose} onOk={add} ok={busy ? 'Adding…' : 'Add index'} disabled={busy} />
      </div>
    </TerminalDialog>
  )
}
