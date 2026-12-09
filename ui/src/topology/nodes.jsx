import { StatusDot, studio } from '@quantumwake/terminal-ux-components'
import { ChevronDown, Crown, Database, Network, Server } from 'lucide-react'
import { fmtBytes } from '../components/GroupsPanel'
import { SIZE, compact, lagTone, statusTone } from './model'

// nodes.jsx — the statefs node components of the topology canvas. They are
// domain components (directory, group, member, namespaces), so they live
// here; the canvas, folding, tracing, layouts and edges are kgraph and
// kgraph-extended's.
//
// They draw with the theme's CSS variables (studio.*), so a theme change
// repaints them without a re-render. A node lit by the hover trace gets a
// ring in its trace colour (data.focusColor, from focusGraph).

// The frame's title band. fitGroups leaves this much room above the
// members, so TopologyGraph passes the same number.
export const GROUP_HEADER = 58
export const GROUP_PADDING = 14

const TONE = { ok: studio.success, warn: studio.warning, bad: studio.danger, near: studio.warning, far: studio.danger }
const STATUS_WORD = { ACTIVE: 'Active', DRAINING: 'Draining', SUSPECT: 'Suspect', DOWN: 'Down', DEAD: 'Dead' }
const word = (s) => STATUS_WORD[s] || (s ? s.charAt(0) + s.slice(1).toLowerCase() : 'Unknown')

const ring = (data) => (data.focusColor ? { boxShadow: `0 0 0 2px ${data.focusColor}` } : undefined)

function age(ts) {
  if (!ts) return '—'
  const s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000)
  return s < 60 ? `${s.toFixed(0)}s ago` : s < 3600 ? `${Math.floor(s / 60)}m ago` : `${Math.floor(s / 3600)}h ago`
}

const rate = (r) => (r > 0 ? `${compact(Math.round(r))} rows/s` : 'idle')

export function DirectoryNode({ data }) {
  return (
    <div className="flex h-full items-center gap-3 border border-studio-line bg-studio-card px-3 font-sans" style={{ width: SIZE.directory.width, height: SIZE.directory.height, ...ring(data) }}>
      <span className="grid h-9 w-9 flex-none place-items-center bg-studio-selected text-studio-accent"><Network size={18} aria-hidden /></span>
      <span className="min-w-0">
        <span className="block text-[13px] font-semibold text-studio-text">Directory</span>
        <span className="block truncate text-xs text-studio-faint">
          {data.groups} group{data.groups === 1 ? '' : 's'}
          {data.down > 0 && <span className="text-studio-danger"> · {data.down} not active</span>}
        </span>
      </span>
    </div>
  )
}

// GroupNode: a replication group. Unfolded it is a frame round its members
// (width and height from fitGroups); folded it is a chip with the group's
// numbers, so a 50-group cluster still reads at a glance.
export function GroupNode({ data, width, height }) {
  const tone = statusTone(data.status)
  const lag = lagTone(data.worstLag)
  const header = (
    <div className="pointer-events-auto flex cursor-grab flex-col gap-1 px-3 pt-2 font-sans" style={{ height: data.collapsed ? undefined : GROUP_HEADER - 6 }}>
      <div className="flex items-center gap-2">
        {data.onToggle && (
          <button type="button" aria-label={data.collapsed ? `Unfold ${data.label}` : `Fold ${data.label}`} aria-expanded={!data.collapsed}
            onMouseDown={(e) => e.stopPropagation()} onClick={(e) => { e.stopPropagation(); data.onToggle() }}
            className="grid h-5 w-5 flex-none place-items-center text-studio-faint hover:bg-studio-selected hover:text-studio-text">
            <ChevronDown size={14} aria-hidden style={{ transform: data.collapsed ? 'rotate(-90deg)' : 'none', transition: 'transform 150ms' }} />
          </button>
        )}
        <Server size={14} aria-hidden className="flex-none text-studio-faint" />
        <span className="min-w-0 truncate font-mono text-[13px] font-semibold text-studio-text">{data.label}</span>
        <span className="ml-auto flex-none"><StatusDot color={TONE[tone]} label={word(data.status)} size={7} labelTone="text" /></span>
      </div>
      <div className="flex items-center gap-2 whitespace-nowrap text-[11px] text-studio-faint">
        <span>term {data.term}</span>
        <span>·</span>
        <span>{data.members} member{data.members === 1 ? '' : 's'}</span>
        <span>·</span>
        <span className="font-mono">{compact(data.states)} states</span>
        {data.leaderless && <span className="text-studio-danger">· no primary</span>}
        {!data.leaderless && data.worstLag > 0 && <span style={{ color: TONE[lag] }}>· {compact(data.worstLag)} behind</span>}
      </div>
    </div>
  )

  if (data.collapsed) {
    return (
      <div className="pointer-events-auto border bg-studio-card pb-2" style={{ minWidth: 248, borderColor: TONE[tone], borderLeftWidth: 3, ...ring(data) }}>
        {header}
        <div className="mt-1 flex items-center gap-3 px-3 font-mono text-[11px] text-studio-muted">
          <span>{data.namespaces} ns</span>
          <span>{fmtBytes(data.bytes)}</span>
          <span className="ml-auto text-studio-faint">{rate(data.ingest)}</span>
        </div>
      </div>
    )
  }

  return (
    // The body is see-through: the canvas draws edges under the nodes, so an
    // opaque frame would hide the replication edges between its members.
    <div className="border bg-studio-panel/40" style={{ width, height, borderColor: 'var(--studio-line)', borderTopWidth: 3, borderTopColor: TONE[tone], ...ring(data) }}>
      <div className="bg-studio-panel">{header}</div>
    </div>
  )
}

// MemberNode: one instance of a group.
export function MemberNode({ data }) {
  const primary = data.role === 'PRIMARY'
  const tone = statusTone(data.status)
  return (
    <div className="flex flex-col justify-between border bg-studio-card px-2.5 py-1.5 font-sans"
      style={{ width: SIZE.member.width, height: SIZE.member.height, borderColor: primary ? 'var(--studio-accent)' : 'var(--studio-line)', ...ring(data) }}
      title={`${data.id} — ${data.role} ${data.status}`}>
      <div className="flex items-center gap-1.5">
        {primary && <Crown size={12} aria-hidden className="flex-none text-studio-accent" />}
        <span className="min-w-0 truncate font-mono text-xs font-semibold text-studio-text">{data.id.split('.').pop()}</span>
        <span className="ml-auto flex-none"><StatusDot color={TONE[tone]} label={word(data.status)} size={6} labelTone="text" /></span>
      </div>
      <div className="flex items-baseline justify-between gap-2 text-[11px]">
        <span className={primary ? 'font-semibold text-studio-accent' : 'text-studio-faint'}>{primary ? 'Primary' : 'Replica'}</span>
        <span className="font-mono text-studio-muted">{compact(data.rows)} rows</span>
      </div>
      <div className="flex items-baseline justify-between gap-2 text-[11px] text-studio-faint">
        <span>hb {age(data.heartbeat)}</span>
        {primary
          ? <span className="font-mono">{rate(data.rate)}</span>
          : <span className="font-mono" style={{ color: data.lag > 0 ? TONE[lagTone(data.lag)] : undefined }}>{data.lag > 0 ? `${compact(data.lag)} behind` : 'caught up'}</span>}
      </div>
    </div>
  )
}

// NamespacesNode: the namespace layer of a group — where the data is.
export function NamespacesNode({ data, width, height }) {
  const more = (data.count || 0) - data.top.length
  return (
    <div className="flex flex-col border border-dashed border-studio-dashed bg-studio-ground px-2.5 py-1.5 font-sans" style={{ width, height, ...ring(data) }}>
      <div className="mb-1 flex items-center gap-1.5 text-[11px] font-semibold uppercase tracking-[0.06em] text-studio-quiet">
        <Database size={12} aria-hidden /> Namespaces · {compact(data.count)}
      </div>
      {data.top.length === 0 && <div className="text-[11px] text-studio-faint">None on this group</div>}
      {data.top.map((n) => (
        <div key={n.namespace} className="flex h-5 items-center justify-between gap-2 text-[11px]" title={n.namespace}>
          <span className="min-w-0 truncate font-mono text-studio-muted">{n.label}</span>
          <span className="flex-none font-mono text-studio-faint">{fmtBytes(n.bytes)}</span>
        </div>
      ))}
      {more > 0 && <div className="text-[11px] text-studio-faint">and {compact(more)} more</div>}
    </div>
  )
}

export const nodeTypes = { directory: DirectoryNode, group: GroupNode, member: MemberNode, namespaces: NamespacesNode }
