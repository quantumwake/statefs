import { useMemo, useState } from 'react'
import { TerminalTable, TerminalToggle } from '@quantumwake/terminal-ux-components'
import { Card, Chip, label as labelClass } from '../TenantsPanel'
import { MOVE_REFUSAL_TEXT, canReadAfter, summarizeAccess, joinCapped } from './shared'

function Stat({ label, value, tone }) {
  return (
    <div className="flex flex-col items-center gap-0.5 px-3">
      <span className={`font-mono text-lg tabular-nums ${tone || 'text-midnight-text-primary'}`}>{value.toLocaleString()}</span>
      <span className="text-[9px] uppercase tracking-wider text-midnight-text-subdued">{label}</span>
    </div>
  )
}

// SeatCell shows the identity AND its tenancy on both sides of a mapping:
// one username may hold a seat in the source and the target both, and the
// username alone does not say which is meant (RFC-0023 §1 — the reason
// SeatRef carries a tenant at all).
//
// `role` distinguishes the OLD owner slot, where a plan's SeatRef carries
// two DIFFERENT null-ish states that must never read the same way: no
// SeatRef at all (the namespace was never owned) versus a SeatRef with an
// empty username (owner_membership_id still on the pin, but that seat was
// removed since — postgres.seatRefOf's no-rows branch). Neither may print
// as a blank name: the operator has to tell them apart to choose a default
// owner.
function SeatCell({ seat, role }) {
  if (!seat) {
    return role === 'old'
      ? <span className="italic text-midnight-text-subdued">unowned</span>
      : <span className="text-midnight-text-subdued">—</span>
  }
  if (role === 'old' && !seat.username) {
    return (
      <span className="italic text-midnight-warning-bright" title="the pin still names an owner seat, but that membership was removed">
        orphaned (owner seat removed)
      </span>
    )
  }
  return (
    <span className="block max-w-[20ch] truncate font-mono text-midnight-text-body" title={`${seat.username} @${seat.tenant}`}>
      {seat.username}<span className="text-midnight-text-subdued"> @{seat.tenant}</span>
    </span>
  )
}

function GrantsCell({ grants }) {
  if (!grants || grants.length === 0) return <span className="text-midnight-text-subdued">—</span>
  const dropped = grants.filter((g) => g.dropped)
  const mapped = grants.filter((g) => !g.dropped)
  return (
    <div className="flex max-w-[30ch] flex-col gap-0.5 whitespace-normal break-words">
      {/* The usual case is an identity keeping its own name across the two
          tenancies. `alice (write) → alice` reads as a change that isn't
          one, so an unchanged username prints as just the name — the seat
          it resolves to is in the "can read after" column either way. */}
      {mapped.length > 0 && (
        <span className="text-midnight-text-body">
          {mapped.map((g) => (g.mapped_to?.username === g.username
            ? `${g.username} (${g.access})`
            : `${g.username} (${g.access}) → ${g.mapped_to?.username ?? '?'}`)).join(', ')}
        </span>
      )}
      {dropped.length > 0 && (
        <span className="font-semibold text-midnight-danger-bright"
          title="no live seat of this name in the target tenancy, so the grant is not carried over — they lose THIS namespace, not whatever else they hold">
          loses this namespace: {dropped.map((g) => `${g.username} (${g.access})`).join(', ')}
        </span>
      )}
    </div>
  )
}

// CanReadCell — the column that answers "after this move, WHO can read
// this namespace?" The new owner (marked
// `owner`), then every un-dropped grant under its mapped seat, deduped
// against the owner (canReadAfter), plus the fixed reminder that a
// tenant's admins can always read everything in it — never itself listed
// per grant, so it must not be implied away by an empty grants list.
function CanReadCell({ item }) {
  if (item.refusal) return <span className="text-midnight-text-subdued">—</span>
  const { owner, grantees } = canReadAfter(item)
  return (
    <div className="flex max-w-[24ch] flex-col gap-0.5 whitespace-normal break-words font-mono">
      {owner
        ? <span className="text-midnight-text-body">{owner} <span className="text-midnight-text-subdued">(owner)</span></span>
        : <span className="font-semibold text-midnight-warning-bright">no owner</span>}
      {grantees.map((g) => (
        <span key={g.username} className="text-midnight-text-body">{g.username} <span className="text-midnight-text-subdued">({g.access})</span></span>
      ))}
      <span className="text-[10px] italic text-midnight-text-subdued">+ tenant admins</span>
    </div>
  )
}

// AccessSummary — "who ends up with access": the thing the operator is meant
// to read BEFORE confirming, not reconstruct afterwards from 158 rows of
// old→new owner pairs. Identity
// counts and the loss list come from summarizeAccess (shared.js); this
// component only formats and caps them.
//
// Every sentence here is bounded to THIS BATCH and to owner/grant access
// alone. It never says an identity "loses access", full stop: they may own
// namespaces this batch does not name, and an admin seat in the target
// tenancy reaches everything in that tenancy with no grant at all
// (cluster/pkg/api/namespaces.go:820). And when the plan carries a refusal
// it describes nothing that will happen — a batch is all or nothing (I-4),
// so the whole block reads in the conditional instead.
function AccessSummary({ plan }) {
  const { identities, losesAccess, orphanedCount } = useMemo(
    () => summarizeAccess(plan.namespaces || []), [plan.namespaces])
  const [expanded, setExpanded] = useState(false)

  if (identities.length === 0 && losesAccess.length === 0 && orphanedCount === 0) return null

  const refused = plan.totals.refused > 0
  const shown = expanded ? identities : identities.slice(0, 8)

  return (
    <Card className="flex-none p-2">
      <span className={labelClass}>
        {refused ? 'who WOULD end up with access — this batch is refused, so none of it runs' : 'who ends up with access'}
      </span>
      <p className="mt-1 text-[10px] leading-snug text-midnight-text-subdued">
        Ownership and grants on the {plan.totals.movable.toLocaleString()} movable namespace{plan.totals.movable === 1 ? '' : 's'} in
        this batch only. Admins of <span className="font-mono">{plan.to_tenant}</span> reach every namespace in it regardless.
      </p>
      {/* The identity list is the one part of this block that grows without
          bound, and this block is PINNED above a table that must keep rows
          on screen (the console is a fixed-height workbench): it scrolls
          inside itself instead, so expanding it can never squeeze the plan
          out of view. The two conclusions below it never scroll away. */}
      <div className="mt-1 flex max-h-20 flex-col gap-0.5 overflow-auto font-mono text-[11px] text-midnight-text-body">
        {shown.map((r) => (
          <span key={r.username}>
            {r.username} — {[
              r.owns ? `owns ${r.owns}` : null,
              r.write ? `write on ${r.write}` : null,
              r.read ? `read on ${r.read}` : null,
            ].filter(Boolean).join(', ')}
          </span>
        ))}
        {identities.length > 8 && (
          <button type="button" onClick={() => setExpanded((e) => !e)}
            className="w-fit text-left text-midnight-text-subdued underline decoration-dotted hover:text-midnight-text-body">
            {expanded ? 'show fewer' : `and ${identities.length - 8} more — show all`}
          </button>
        )}
      </div>
      {losesAccess.length > 0 && (
        <p className="mt-2 border-t border-midnight-border-subtle pt-1.5 text-[11px] leading-relaxed text-midnight-danger-bright">
          <span className="font-semibold">
            {losesAccess.length} identit{losesAccess.length === 1 ? 'y' : 'ies'} {refused ? 'would end' : 'end'} up owning nothing
            and holding no grant in this batch: {joinCapped(losesAccess)}.
          </span>{' '}
          <span className="text-midnight-text-subdued">Anything they hold outside this batch is untouched.</span>
        </p>
      )}
      {orphanedCount > 0 && (
        <p className="mt-1 text-[11px] leading-relaxed text-midnight-warning-bright">
          {orphanedCount.toLocaleString()} namespace{orphanedCount === 1 ? "'s owner seat has" : "s' owner seats have"} already been
          removed, so there is no owner to map — each row below shows where it lands, or why it is refused.
        </p>
      )}
    </Card>
  )
}

// DryRunResult — the plan a dry run (or a refused real run's 409) answers.
// Refused rows sort first and read loud (RFC-0023 §6.2's dry-run answer
// shape); dropped grants are just as loud, wherever they appear.
//
// It fills the step and scrolls its TABLE, never the page: the header
// (totals, the loud banners, the filter toggle) stays pinned so the
// numbers an operator is deciding on cannot scroll away from them.
export default function DryRunResult({ plan, stale }) {
  const [refusedOnly, setRefusedOnly] = useState(false)
  // `namespaces` carries no omitempty but IS a nil slice when the plan
  // found nothing, so it arrives as JSON `null`, not `[]`. Every optional
  // key on these bodies (refusal, grants, old_owner, display_name) is read
  // the same defensive way.
  const all = plan.namespaces || []
  const items = useMemo(() => {
    const sorted = [...all].sort((a, b) => {
      if (!!a.refusal === !!b.refusal) return a.namespace.localeCompare(b.namespace)
      return a.refusal ? -1 : 1
    })
    return refusedOnly ? sorted.filter((i) => i.refusal) : sorted
  }, [all, refusedOnly])

  const t = plan.totals
  return (
    <div className={`flex min-h-0 flex-1 flex-col gap-3 ${stale ? 'opacity-60' : ''}`}>
      <Card className="flex flex-none flex-wrap items-center justify-around gap-y-2 py-2">
        <Stat label="namespaces" value={t.namespaces} />
        <Stat label="movable" value={t.movable} tone="text-midnight-success-bright" />
        <Stat label="refused" value={t.refused} tone={t.refused > 0 ? 'text-midnight-danger-bright' : undefined} />
        <Stat label="grants mapped" value={t.grants_mapped} />
        <Stat label="grants dropped" value={t.grants_dropped} tone={t.grants_dropped > 0 ? 'text-midnight-warning-bright' : undefined} />
      </Card>

      <AccessSummary plan={plan} />

      {t.refused > 0 && (
        <p className="flex-none border border-midnight-danger/40 bg-midnight-danger/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-danger-bright">
          {t.refused.toLocaleString()} namespace{t.refused === 1 ? '' : 's'} refused — {plan.dry_run
            ? 'the real run stays blocked until this list is empty. A batch is all or nothing.'
            : 'nothing was written. A batch is all or nothing.'}
        </p>
      )}

      {t.grants_dropped > 0 && (
        <p className="flex-none border border-midnight-warning/40 bg-midnight-warning/10 px-2 py-1.5 text-[11px] leading-relaxed text-midnight-warning-bright">
          {/* Short on purpose: who loses what is the summary's job above,
              and every line this pinned header spends is a row of the plan
              the operator cannot see. This says only the MECHANISM. */}
          {t.grants_dropped.toLocaleString()} grant{t.grants_dropped === 1 ? '' : 's'} will be DROPPED — no live seat of that name in
          the target tenancy. Marked in the grants column below.
        </p>
      )}

      <div className="flex flex-none items-center justify-between gap-3">
        <span className="whitespace-nowrap font-mono text-[11px] text-midnight-text-subdued">
          showing {items.length.toLocaleString()} of {all.length.toLocaleString()} rows
        </span>
        <div className="w-40 shrink-0">
          <TerminalToggle size="small" label="refused only" checked={refusedOnly} onChange={setRefusedOnly} />
        </div>
      </div>

      <TerminalTable
        className="min-h-0 flex-1"
        stickyHeader
        columns={[
          { key: 'namespace', label: 'namespace', render: (i) => (
            <span className="flex w-[22ch] min-w-0 flex-col">
              <span className={`truncate ${i.refusal ? 'text-midnight-danger-bright' : 'text-midnight-text-primary'}`}
                title={i.display_name || i.namespace}>{i.display_name || i.namespace}</span>
              <span className="truncate text-[10px] text-midnight-text-subdued" title={i.namespace}>{i.namespace}</span>
            </span>
          ) },
          { key: 'owner', label: 'old owner → new owner', render: (i) => (
            <span className="flex items-center gap-1.5"><SeatCell seat={i.old_owner} role="old" /><span className="text-midnight-text-subdued">→</span><SeatCell seat={i.new_owner} role="new" /></span>
          ) },
          { key: 'grants', label: 'grants', render: (i) => <GrantsCell grants={i.grants} /> },
          { key: 'can_read', label: 'can read after the move', render: (i) => <CanReadCell item={i} /> },
          { key: 'flags', label: 'flags', render: (i) => (
            <span className="flex flex-wrap gap-1">
              {i.cordoned && <Chip color="#fbbf24">cordoned</Chip>}
              {i.application_created && <Chip color="#a78bfa">app-created</Chip>}
            </span>
          ) },
          { key: 'refusal', label: 'refusal', render: (i) => i.refusal ? (
            <span className="flex flex-col gap-0.5" title={MOVE_REFUSAL_TEXT[i.refusal] || i.refusal}>
              <span className="font-mono text-[10px] font-semibold text-midnight-danger-bright">{i.refusal}</span>
              <span className="block max-w-[34ch] whitespace-normal text-[10px] leading-snug text-midnight-text-subdued">{MOVE_REFUSAL_TEXT[i.refusal] || 'unrecognised refusal code'}</span>
            </span>
          ) : <span className="text-midnight-success-bright">movable</span> },
        ]}
        rows={items}
        rowKey={(i) => i.namespace}
        rowClassName={(i) => i.refusal ? 'bg-midnight-danger/5' : ''}
        empty="nothing to show"
      />
    </div>
  )
}
