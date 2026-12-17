import { useState } from 'react'
import { TerminalDialog, TerminalDialogConfirmation, TerminalInput } from '@quantumwake/terminal-ux-components'
import { api } from '../../api'
import { DialogActions, muted } from '../TenantsPanel'

// NamespaceDangerDialogs — cordon/uncordon/delete for the namespaces tab,
// through api.cordonNamespace / api.deleteNamespace. Delete is a
// TerminalDialog + TerminalInput type-to-confirm and cordon is the
// library's TerminalDialogConfirmation: this console's rules (every
// mutation in a dialog, no window.prompt/confirm/alert) forbid the native
// prompt the group card's old namespace list used.
export default function NamespaceDangerDialogs({ pending, onClose, onDone, onToast }) {
  const [typed, setTyped] = useState('')
  if (!pending) return null
  const { kind, row } = pending // kind: 'cordon' | 'uncordon' | 'delete'
  const ns = row.display_name || row.namespace

  const finish = (msg) => { onToast(msg); setTyped(''); onClose(); onDone() }
  const fail = (msg, e) => onToast(`${msg} failed: ${e.message || e}`)

  if (kind === 'delete') {
    const ready = typed === row.namespace
    const destroy = async () => {
      if (!ready) return
      try { await api.deleteNamespace(row.namespace); finish(`${ns} deleted and unpinned`) }
      catch (e) { fail('delete', e) }
    }
    return (
      <TerminalDialog isOpen onClose={() => { setTyped(''); onClose() }} title="delete namespace" width="30rem">
        <div className="grid gap-3 p-1">
          <p className={muted}>Deletes <span className="font-mono text-midnight-text-body">{ns}</span> and ALL its data on every member, then releases the pin. This cannot be undone.</p>
          <p className={muted}>Type the namespace id to confirm: <span className="font-mono text-midnight-text-body">{row.namespace}</span></p>
          <TerminalInput value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={row.namespace} onKeyDown={(e) => e.key === 'Enter' && destroy()} />
          <DialogActions onCancel={() => { setTyped(''); onClose() }} onOk={destroy} ok="delete" disabled={!ready} />
        </div>
      </TerminalDialog>
    )
  }

  const cordoning = kind === 'cordon'
  const act = async () => {
    try { await api.cordonNamespace(row.namespace, cordoning); finish(`${ns} ${cordoning ? 'cordoned (writes frozen)' : 'uncordoned'}`) }
    catch (e) { fail(cordoning ? 'cordon' : 'uncordon', e) }
  }
  return (
    <TerminalDialogConfirmation isOpen onClose={onClose} title={cordoning ? 'cordon namespace' : 'uncordon namespace'}
      content={cordoning
        ? `Freeze writes on ${ns}? Reads are unaffected; new writer resolves are refused until it is uncordoned.`
        : `Thaw writes on ${ns}?`}
      onCancel={onClose} onAccept={act} />
  )
}
