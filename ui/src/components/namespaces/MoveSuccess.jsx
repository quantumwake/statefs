import { TerminalButton } from '@quantumwake/terminal-ux-components'
import { Card, muted } from '../TenantsPanel'

// MoveSuccess — a completed real run. The "what to do next" steps keep
// the order that keeps a batch reversible: verify, re-point clients,
// settle, and only then remove the old seats. Remove the SEAT, never the
// identity: a reversal restores ownership to the membership ids the audit
// row recorded, so the old seats must survive until verification.
export default function MoveSuccess({ plan, onStartAnother, onViewHistory }) {
  const t = plan.totals
  return (
    <Card className="grid gap-3 p-4">
      <div className="flex flex-wrap items-center gap-2">
        <span className="h-2 w-2 flex-none bg-midnight-success-bright" />
        <span className="font-mono text-sm text-midnight-text-primary">move complete</span>
        <span className="font-mono text-[11px] text-midnight-text-subdued">batch {plan.batch_id}</span>
      </div>
      <p className={muted}>
        {t.movable.toLocaleString()} namespace{t.movable === 1 ? '' : 's'} moved from{' '}
        <span className="font-mono text-midnight-text-body">{plan.from_tenant}</span> to{' '}
        <span className="font-mono text-midnight-text-body">{plan.to_tenant}</span>;{' '}
        {t.grants_mapped.toLocaleString()} grant{t.grants_mapped === 1 ? '' : 's'} mapped,{' '}
        <span className={t.grants_dropped > 0 ? 'font-semibold text-midnight-warning-bright' : ''}>{t.grants_dropped.toLocaleString()} dropped</span>.
        Nothing was copied or restarted — same machines, same rows, same positions.
      </p>
      <div className="border-t border-midnight-border pt-3">
        <div className="mb-1 text-[10px] uppercase tracking-wider text-midnight-text-subdued">what to do next</div>
        <ol className="list-decimal space-y-1.5 pl-4 text-[11px] leading-relaxed text-midnight-text-body">
          <li>Verify against the NEW identity before anything else: read, post, cursors and search in the target tenancy actually work.</li>
          <li>Tell the users of the moved namespaces to select the new identity and tenant in their client, then reconnect. Remove any pin to the old tenant.</li>
          <li>Settle with the old tenancy's seats STILL IN PLACE. They hold nothing now that ownership and grants have moved, and their presence is what keeps this batch reversible.</li>
          <li>
            Only then remove the old seats — <code>DELETE /api/v1/tenant/members/&#123;name&#125;?tenant={plan.from_tenant}</code> — one at a time.{' '}
            <strong>Never delete the identity</strong>: <code>statefs_membership.identity_id</code> cascades, so deleting an identity takes every seat it
            holds in every tenant, including the target seat this move just handed the namespaces to.
          </li>
          <li>That last step is destructive and irreversible — it ends the ability to reverse this batch (a reversal then refuses <code>old_owner_gone</code>). Do it only after the users have confirmed that everything works.</li>
        </ol>
      </div>
      <div className="flex flex-wrap gap-2 pt-1">
        <TerminalButton size="small" onClick={onStartAnother}>start another move</TerminalButton>
        <TerminalButton size="small" variant="ghost" onClick={onViewHistory}>view history</TerminalButton>
      </div>
    </Card>
  )
}
