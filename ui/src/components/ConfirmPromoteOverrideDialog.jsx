import { useEffect, useRef, useState } from 'react'
import { TerminalButton, TerminalDialog, TerminalInput } from '@quantumwake/terminal-ux-components'
import { DialogActions, muted } from './TenantsPanel'

// WIDTH is a CLASS, not a length. TerminalDialog's `width` prop is
// interpolated straight into the panel's className (its default is
// "w-full max-w-md"), so the "34rem" the console's other dialogs pass is
// an invalid class that silently drops the constraint and lets the panel
// stretch to the viewport — 1,300px lines of 11px text on the one dialog
// that must be read before it is confirmed. Tailwind generates this
// arbitrary value because it appears here, in a file the content globs
// scan (tailwind.config.js).
const WIDTH = 'w-full max-w-[34rem]'

// ConfirmPromoteOverrideDialog — the OVERRIDE path (RFC-0005 §14, D4-13).
// Shown ONLY when a group's view carries `promotion_blocked` and has no
// live primary: the reaper already found no replica clearing the
// freshness floor and promoted nobody, and clicking "promote" on ANY
// member row in that state is the operator overruling that refusal.
// `window.confirm` (or the plain drain-time dialog GroupsPanel now uses
// for an ordinary switchover) is not enough ceremony for a click that can
// discard rows already acknowledged to writers — same reasoning as
// ConfirmMoveDialog for a batch that drops grants.
//
// Same construction as ConfirmMoveDialog: TerminalDialog + TerminalInput,
// composed rather than a hand-rolled generic dialog (the library's
// TerminalDialogConfirmation has no type-to-confirm input). The typed
// value here is the CANDIDATE's own instance id — the one fact that pins
// down which replica this promote means, on a dialog reused for any
// member's row in the group — not the group id (already named throughout
// the dialog) and not a tenant slug (nothing to do with tenancy here).
//
// ── what this dialog may and may NOT claim ──────────────────────────────
//
// `block` is the group's `promotion_blocked` — {best_candidate, namespace,
// primary_written, candidate_written} — and it is a FLOOR, not an
// inventory of the loss. Two things bound what it knows, both from the Go
// that computes it (cluster.FloorShortfall / promotionBlockedReason):
//
//   1. FloorShortfall RETURNS AT THE FIRST namespace (sorted by name)
//      where the candidate falls short. Namespaces after it are never
//      examined, so "N rows short" is a lower bound on ONE namespace, and
//      other namespaces the dead leader held may be behind too, by an
//      amount nobody computed. Hence "at least", always.
//   2. The block always describes the BEST candidate the directory found
//      — the first one short in written_total DESC order. The operator may
//      be promoting a DIFFERENT replica, whose own position was never
//      compared against the dead leader at all.
//
// So the wording states the shortfall as a floor, names whose shortfall it
// is, and says plainly what is not known. It must never read as "these are
// the rows you will lose".
//
// `healed` is the other honesty guard: the group can stop being blocked
// between opening this dialog and confirming it (the ex-primary's process
// comes back and confirms its position, or a lagging replica catches up —
// RFC-0005 §14 point 4). GroupsPanel re-reads the group view on open and
// again on confirm; when the block is gone this dialog says so and sends
// NOTHING, because an override reason on an unblocked group would label
// an ordinary promotion as a floor bypass in the term ledger forever.
export default function ConfirmPromoteOverrideDialog({ open, groupId, instanceId, block, healed, checking, busy, onClose, onConfirm }) {
  const [typed, setTyped] = useState('')
  const box = useRef(null)
  // A reopened dialog always starts empty — see ConfirmMoveDialog.
  useEffect(() => { if (!open) setTyped('') }, [open])
  // ...and focus lands in the box, so the operator can type the id without
  // reaching for the mouse.
  //
  // `autoFocus` does not do it — TerminalInput (v0.3.13) destructures a
  // FIXED prop list (variant/size/disabled/type/name/value/onChange/
  // onKeyDown/onFocus/onBlur/placeholder/icon/className) and forwards no
  // ref, so both `autoFocus` and `ref` are dropped on the floor before
  // they reach the <input> (ConfirmMoveDialog's `autoFocus` has never
  // worked either — verified in the browser: focus lands on headless-ui's
  // DialogPanel div). Focusing the rendered input through a wrapper is
  // wiring around a library gap, not a hand-rolled input; the fix belongs
  // in terminal-ux-components (autoFocus, or a forwarded ref).
  useEffect(() => {
    if (!open) return
    const t = setTimeout(() => box.current?.querySelector('input')?.focus(), 0)
    return () => clearTimeout(t)
  }, [open, healed])
  if (!open) return null

  const close = () => { if (!busy) { setTyped(''); onClose() } }

  // Healed: the facts below no longer hold, so none of them are shown.
  // The only action is to close — clicking "promote" again asks the group
  // as it is NOW, and gets whichever confirmation that state calls for.
  if (healed || !block) {
    return (
      <TerminalDialog isOpen onClose={close} title="no longer blocked" width={WIDTH}>
        <div className="grid gap-3 p-1">
          <p className="border border-midnight-info/40 bg-midnight-info/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-info-bright">
            <span className="font-mono">{groupId}</span> is no longer held back by the promotion floor: a candidate now
            holds everything the dead leader last reported, or the group has a leader again.
          </p>
          <p className={muted}>
            Nothing was promoted and no override was recorded. Close this, then click promote again if you still want to
            change the leader — it will ask for whatever this group's state now calls for.
          </p>
          {/* One action, not DialogActions' cancel+confirm pair: there is
              nothing here to cancel or to accept — the promotion did not
              happen and this dialog only carries the news. */}
          <div className="flex justify-end gap-2 pt-1">
            <TerminalButton size="small" onClick={close}>close</TerminalButton>
          </div>
        </div>
      </TerminalDialog>
    )
  }

  const ready = typed === instanceId && !busy && !checking
  const shortfall = block.primary_written - block.candidate_written
  const isBestCandidate = instanceId === block.best_candidate

  return (
    <TerminalDialog isOpen onClose={close} title="override promotion floor" width={WIDTH}>
      <div className="grid gap-3 p-1">
        <p className={muted}>
          <span className="font-mono text-midnight-text-body">{groupId}</span> has no leader: no replica holds
          everything the dead leader last reported, so the directory promoted nobody.
        </p>
        <p className="border border-midnight-danger/40 bg-midnight-danger/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-danger-bright">
          On <span className="font-mono">{block.namespace}</span>, the dead leader last reported{' '}
          <span className="font-semibold">{block.primary_written.toLocaleString()}</span> rows written;{' '}
          <span className="font-mono text-midnight-text-body">{block.best_candidate}</span> holds{' '}
          <span className="font-semibold">{block.candidate_written.toLocaleString()}</span> —{' '}
          <span className="font-semibold">at least {shortfall.toLocaleString()} row{shortfall === 1 ? '' : 's'} short</span>,
          all of them acknowledged to writers.{' '}
          <span className="text-midnight-text-subdued">
            That is a floor, not the total: the check stops at the first namespace that falls short, so other namespaces
            the dead leader held may be behind too — by how much is not known here.
          </span>
        </p>
        {!isBestCandidate && (
          <p className="border border-midnight-warning/40 bg-midnight-warning/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-warning-bright">
            You are promoting <span className="font-mono text-midnight-text-body">{instanceId}</span>, not{' '}
            <span className="font-mono">{block.best_candidate}</span>. The shortfall above is{' '}
            <span className="font-mono">{block.best_candidate}</span>'s — the best-placed candidate the directory found.{' '}
            <span className="font-mono text-midnight-text-body">{instanceId}</span>'s own position was never compared
            against the dead leader: it may be further behind, on this namespace and on others.
          </p>
        )}
        <p className={muted}>
          Confirming makes <span className="font-mono text-midnight-text-body">{instanceId}</span> the leader at a new
          term. Whatever it is missing is gone: when the old leader returns it rejoins behind that term and its rows past
          the fork are archived. The term ledger records this as <span className="font-mono text-midnight-text-body">FLOOR OVERRIDDEN</span>.
        </p>
        <p className={muted}>The alternative: wait for the old leader to return. It leads again with nothing lost.</p>
        <p className={muted}>
          Type the candidate's instance id to confirm: <span className="font-mono text-midnight-text-body">{instanceId}</span>
        </p>
        <div ref={box}>
          <TerminalInput value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={instanceId}
            onKeyDown={(e) => { if (e.key === 'Enter' && ready) onConfirm() }} />
        </div>
        <DialogActions onCancel={close} onOk={onConfirm} ok={busy ? 'overriding…' : 'override & promote'} disabled={!ready} />
      </div>
    </TerminalDialog>
  )
}
