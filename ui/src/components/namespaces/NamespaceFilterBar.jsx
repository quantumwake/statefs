import { TerminalSelect } from '@quantumwake/terminal-ux-components'
import { Search } from 'lucide-react'
import { Field, label as labelClass } from '../TenantsPanel'
import LabelChipEditor from './LabelChipEditor'

const ORDER_OPTIONS = [
  { value: '', label: 'name' },
  { value: 'last_append', label: 'last append' },
]

// NamespaceFilterBar — the tab's one filter surface, shared by the plain
// viewer and by move mode's step 1 (RFC-0023 §6.1a: "search namespaces by
// the labels it has"). Every field maps straight onto
// findNamespacesOperator's query params; nothing here does client-side
// filtering — the directory can hold millions of rows, so every narrowing
// has to happen server-side (see useNamespaceListing).
//
// `compact` is the move step's copy: it sits inside the transfer list's
// own header band (which already carries the elevated background) and is
// narrower, so it drops the band chrome and tightens to two columns. The
// TENANCY select is locked there: the source tenancy is what the whole
// move is defined against, and changing it mid-wizard would silently
// re-point a reviewed plan at a different tenancy.
export default function NamespaceFilterBar({
  tenants, groups, members,
  tenant, onTenant, group, onGroup, q, onQ,
  labelPairs, onLabelPairs, owner, onOwner, order, onOrder,
  compact = false,
}) {
  const tenantOptions = [{ value: '', label: 'any tenancy' }, ...tenants.map((t) => ({ value: t.slug, label: t.slug }))]
  const groupOptions = [{ value: '', label: 'any group' }, ...groups.map((g) => ({ value: g.node_id, label: g.node_id }))]
  const ownerOptions = [{ value: '', label: 'any owner' }, ...members.map((m) => ({ value: m.id, label: m.username }))]

  const frame = compact
    ? 'grid grid-cols-2 gap-2 py-1'
    : 'grid grid-cols-2 gap-3 border-b border-midnight-border bg-midnight-elevated/40 p-3 lg:grid-cols-4'

  return (
    <div className={frame}>
      <Field title={compact ? 'tenancy (fixed for this move)' : 'tenancy'}>
        <TerminalSelect size="small" value={tenant} options={tenantOptions} onChange={onTenant} disabled={compact} />
      </Field>
      <Field title="group"><TerminalSelect size="small" value={group} options={groupOptions} onChange={onGroup} /></Field>
      <Field title="name contains">
        <div className="flex items-center gap-1.5 border border-midnight-border bg-midnight-surface px-2">
          <Search size={11} className="shrink-0 text-midnight-text-subdued" />
          <input value={q} onChange={(e) => onQ(e.target.value)} placeholder="q" aria-label="name contains"
            className="w-full min-w-0 bg-transparent py-1 font-mono text-[11px] text-midnight-text-body placeholder:text-midnight-text-hint focus:outline-none" />
        </div>
      </Field>
      <Field title="owner">
        <TerminalSelect size="small" value={owner} options={ownerOptions} onChange={onOwner} disabled={!tenant} />
      </Field>
      <div className="col-span-2"><LabelChipEditor pairs={labelPairs} onChange={onLabelPairs} /></div>
      <Field title="order" className={compact ? 'col-span-2' : ''}>
        <TerminalSelect size="small" value={order} options={ORDER_OPTIONS} onChange={onOrder} />
      </Field>
      {!compact && !tenant && !group && (
        <div className="col-span-2 flex items-end lg:col-span-4">
          <span className={labelClass}>pick a tenancy or a group to browse — the directory is never listed unscoped</span>
        </div>
      )}
    </div>
  )
}
