import { useEffect, useMemo, useState } from 'react'
import { TerminalDialog, TerminalInput } from '@quantumwake/terminal-ux-components'
import { DialogActions, muted } from '../TenantsPanel'
import { summarizeAccess, joinCapped } from './shared'

// ConfirmMoveDialog — the real run's gate. The library's
// TerminalDialogConfirmation has no type-to-confirm input (checked:
// TerminalDialogConfirmationProps is isOpen/onClose/title/content/onCancel/
// onAccept only), so this composes TerminalDialog + TerminalInput — wiring,
// not a missing generic component, and deliberately NOT the
// `window.prompt` GroupsPanel uses for its own type-to-confirm.
//
// Cancelling is the default action in every sense: Escape closes it
// (headless-ui's Dialog wires that to onClose), so does the header's ✕ and
// the cancel button, and the only thing that can confirm is the OK button
// — which stays disabled until the typed text is EXACTLY the target
// tenancy's slug. Enter is deliberately conditional for the same reason:
// it confirms only when the slug already matches, so leaning on Enter
// while typing can never start a migration.
export default function ConfirmMoveDialog({ open, fromTenant, toTenant, plan, busy, onClose, onConfirm }) {
  const [typed, setTyped] = useState('')
  // A reopened dialog always starts empty: a slug left in the box from a
  // previous open would make the button live before it was read again.
  useEffect(() => { if (!open) setTyped('') }, [open])
  // The same "who ends up with access" facts DryRunResult leads with,
  // restated short-form here — this dialog is the last screen before the
  // real run, so it is the last chance to catch a wrong seat mapping
  // before it runs. Bounded to
  // this batch and to owner/grant access in the same words, for the same
  // reason (see AccessSummary): a refused plan never reaches this dialog
  // (MoveWizard's readyForRun), so nothing here reads in the conditional.
  const { identities, losesAccess } = useMemo(() => summarizeAccess(plan.namespaces || []), [plan.namespaces])
  const ownersAfter = useMemo(() => identities.filter((i) => i.owns > 0).map((i) => `${i.username} (${i.owns})`), [identities])
  if (!open) return null

  const ready = typed === toTenant && !busy
  const t = plan.totals
  const close = () => { if (!busy) { setTyped(''); onClose() } }

  return (
    <TerminalDialog isOpen onClose={close} title="confirm move" width="34rem">
      <div className="grid gap-3 p-1">
        <p className={muted}>
          Move <span className="font-mono text-midnight-text-body">{fromTenant}</span> → <span className="font-mono text-midnight-text-body">{toTenant}</span>:{' '}
          <span className="text-midnight-text-body">{t.movable.toLocaleString()}</span> namespace{t.movable === 1 ? '' : 's'},{' '}
          <span className="text-midnight-text-body">{t.grants_mapped.toLocaleString()}</span> grant{t.grants_mapped === 1 ? '' : 's'} mapped,{' '}
          <span className={t.grants_dropped > 0 ? 'font-semibold text-midnight-warning-bright' : 'text-midnight-text-body'}>{t.grants_dropped.toLocaleString()}</span> dropped.
        </p>
        {t.grants_dropped > 0 && (
          <p className="border border-midnight-warning/40 bg-midnight-warning/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-warning-bright">
            {t.grants_dropped.toLocaleString()} grant{t.grants_dropped === 1 ? '' : 's'} will be dropped: whoever holds them loses those namespaces the moment this runs.
          </p>
        )}
        {ownersAfter.length > 0 && (
          <p className={muted}>owners after: <span className="text-midnight-text-body">{joinCapped(ownersAfter, 6)}</span></p>
        )}
        {losesAccess.length > 0 && (
          <p className="border border-midnight-danger/40 bg-midnight-danger/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-danger-bright">
            <span className="font-semibold">
              {losesAccess.length} identit{losesAccess.length === 1 ? 'y' : 'ies'} end up owning nothing and holding no grant in
              this batch: {joinCapped(losesAccess, 6)}.
            </span>{' '}
            <span className="text-midnight-text-subdued">Anything outside this batch, and any admin seat in {toTenant}, is untouched.</span>
          </p>
        )}
        <p className={muted}>Only the directory's catalogue line changes — tenant, owner, and the scope's tenant key. No data is copied, moved, or touched.</p>
        <p className={muted}>Type the TARGET tenancy's slug to confirm: <span className="font-mono text-midnight-text-body">{toTenant}</span></p>
        <TerminalInput autoFocus value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={toTenant}
          onKeyDown={(e) => { if (e.key === 'Enter' && ready) onConfirm() }} />
        <DialogActions onCancel={close} onOk={onConfirm} ok={busy ? 'moving…' : 'move namespaces'} disabled={!ready} />
      </div>
    </TerminalDialog>
  )
}
