import { ArrowRightLeft, ListTree, SlidersHorizontal, Lock, Unlock, Trash2 } from 'lucide-react'
import { TerminalButton } from '@quantumwake/terminal-ux-components'
import { Chip, RAISED_ON_GROUND } from '../TenantsPanel'
import { indexSummaryCell, MovingBadge } from './namespaceColumns'
import { fmtRelative, fmtAbsolute, scopeChips } from './shared'
import { rulesOf, resultOf } from '../../lib/allowedKinds'

// NamespaceDetails is what a namespace shows when its row is open in the
// Namespaces table: what the row's columns hold, whole (the full id, the
// tenancy, the group, the owner, the labels, the limits in a sentence), and
// the actions as buttons. A change opens its dialog (cordon, delete, move,
// limits), and the indexes open their own dialog: the long parts stay one
// click deeper. The cards are one step up from the open row.
//
// `actions` is the set the table's action column uses (NamespaceViewerTable).

function Fact({ k, children, wide = false }) {
  return (
    <div className={`${RAISED_ON_GROUND} px-3 py-2 ${wide ? 'sm:col-span-2' : ''}`}>
      <div className="text-[11px] font-semibold uppercase tracking-[0.06em] text-studio-quiet">{k}</div>
      <div className="mt-0.5 min-w-0 break-words font-mono text-[13px] text-studio-text">{children}</div>
    </div>
  )
}

const dash = <span className="text-studio-faint">—</span>

export default function NamespaceDetails({ row, actions }) {
  const chips = scopeChips(row.scope)
  const rules = rulesOf(row)
  const name = row.display_name || row.namespace
  return (
    <div className="grid gap-3 text-left">
      <div className="flex flex-wrap items-center gap-2">
        <TerminalButton size="small" variant="secondary" icon={<ListTree className="h-3 w-3" />} onClick={() => actions.onIndexes(row)}>Indexes…</TerminalButton>
        <TerminalButton size="small" variant="secondary" icon={<SlidersHorizontal className="h-3 w-3" />} aria-label={`What can be posted in ${name}`} onClick={() => actions.onLimits(row)}>What can be posted…</TerminalButton>
        <TerminalButton size="small" variant="secondary" icon={<ArrowRightLeft className="h-3 w-3" />} aria-label={`Move ${name} to another group`} onClick={() => actions.onMove(row)}>Move to another group…</TerminalButton>
        {row.cordoned
          ? <TerminalButton size="small" variant="secondary" icon={<Unlock className="h-3 w-3" />} onClick={() => actions.onUncordon(row)}>Uncordon…</TerminalButton>
          : <TerminalButton size="small" variant="secondary" icon={<Lock className="h-3 w-3" />} onClick={() => actions.onCordon(row)}>Cordon…</TerminalButton>}
        <TerminalButton size="small" variant="danger" icon={<Trash2 className="h-3 w-3" />} onClick={() => actions.onDelete(row)}>Delete everywhere…</TerminalButton>
        <MovingBadge row={row} moving={actions.moving} onOpen={actions.onMove} />
      </div>

      <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3">
        <Fact k="Namespace" wide>{row.namespace}</Fact>
        <Fact k="Tenancy">{row.tenant_slug || dash}</Fact>
        <Fact k="Group">{row.node_id || dash}</Fact>
        <Fact k="Owner">{row.owner_username || <span className="text-studio-faint">unowned</span>}</Fact>
        <Fact k="Rows">{row.head == null ? dash : Number(row.head).toLocaleString()}</Fact>
        <Fact k="Last append"><span title={fmtAbsolute(row.last_append_at)}>{fmtRelative(row.last_append_at)}</span></Fact>
        <Fact k="State">
          {row.cordoned ? <span className="text-studio-warning">cordoned (writes are frozen)</span> : 'open for writes'}
          {row.application_created ? ' · made by an application' : ''}
        </Fact>
        <Fact k="Indexes">{(row.indexes || []).length === 0 ? dash : (row.index_summary ? indexSummaryCell(row.index_summary) : `${row.indexes.length} · —`)}</Fact>
        <Fact k="Labels" wide>
          {chips.length === 0 ? dash : <span className="flex flex-wrap gap-1">{chips.map((c) => <Chip key={c.key} color="#a78bfa">{c.key}={c.value}</Chip>)}</span>}
        </Fact>
        <Fact k="Limits" wide><span className="font-sans text-[13px]">{resultOf(rules)}</span></Fact>
      </div>
    </div>
  )
}
