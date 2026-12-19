import { useEffect, useState } from 'react'
import { TerminalButton, StatusDot, studio } from '@quantumwake/terminal-ux-components'
import { api } from '../api'
import { GroupCard, fmtBytes } from '../components/GroupsPanel'
import GroupInsights from '../components/GroupInsights'

// Inspectors.jsx — what the console shows for the cluster and for one
// replication group. The cluster has its own window (move, resize, minimize,
// maximize, Escape: the library's Window; App.jsx opens it). A group is a
// row of the Groups table on the Health page: it opens under its row, and
// GroupDetails is what it shows.
//
// The open row is one step down the background ladder (the table's
// `ground`), so the cards in it stand one step up (`panel`, with a line).
//
// The group inspector reads the group's primary from the LIVE group view
// (App's 2s refresh), not the one-shot fetch that opened it: a number that
// stops moving while the window is open reads as a stall that is not there.
// Em dash when the group has no primary, no `resources` block, or a block
// from an older member build without the field (RFC-0020 amendment
// finding 9: absent is absent, never a zero).
//
//   gc pause p99   CUMULATIVE over the process lifetime: it never drops, it
//                  rises when a slower pause enters the histogram. The
//                  label says so.
//   gc cpu share   a share of the process's own CPU over the last sample gap.
//   tcp conns      "est / close_wait", this member's OWN sockets (RFC-0020
//                  §15 amendment). A rising close_wait means the member is
//                  not closing sockets its peers already closed.
//
// There is deliberately no "oom kills" figure (RFC-0020 amendment §14,
// finding 8): a killed member restarts with a fresh counter reading 0, so a
// figure here would read "never killed" right after a kill. The event log
// (the Health page) shows a memory_oom_kill with its time.
//
// Every action opens a confirmation dialog (App.jsx): the inspector shows
// state, and a mutation is a decision.

const STATUS = { ACTIVE: [studio.success, 'Active'], DRAINING: [studio.warning, 'Draining (cordoned)'], DOWN: [studio.danger, 'Down'] }

// RAISED is a card inside an open group row: one step up from the row.
const RAISED = 'border border-studio-line bg-studio-panel'

function Fact({ k, v, title, raised = false }) {
  return (
    <div className={`${raised ? RAISED : 'bg-studio-card'} px-3 py-2`} title={title}>
      <div className="text-[11px] font-semibold uppercase tracking-[0.06em] text-studio-quiet">{k}</div>
      <div className="mt-0.5 font-mono text-sm text-studio-text">{v}</div>
    </div>
  )
}

function Heading({ children }) {
  return <h3 className="m-0 mb-2 mt-5 text-[11px] font-semibold uppercase tracking-[0.06em] text-studio-quiet">{children}</h3>
}

export function GroupInspector({ id, detail, instances, onCordon, onUncordon, onEvict, onToast, onOpenNamespaces }) {
  const n = detail?.node
  const rep = detail?.reported || {}
  const res = (instances || []).find((i) => i.role === 'PRIMARY' && i.status !== 'DEAD')?.resources
  const [color, label] = STATUS[n?.status] || [studio.danger, n?.status || 'Unknown']

  if (detail?.error) return <div className="text-sm text-studio-danger">{detail.error}</div>
  if (!n) return <div className="skeleton h-24" aria-label="Loading" />

  return (
    <div>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <StatusDot color={color} label={label} size={8} labelTone="text" />
        <span className="min-w-0 truncate font-mono text-xs text-studio-faint">{n.base_url}</span>
      </div>
      <div className="mt-3 flex flex-wrap gap-2">
        {n.status === 'DRAINING'
          ? <TerminalButton size="small" variant="secondary" onClick={() => onUncordon(id)}>Uncordon…</TerminalButton>
          : <TerminalButton size="small" variant="secondary" onClick={() => onCordon(id)}>Cordon…</TerminalButton>}
        <TerminalButton size="small" variant="danger" onClick={() => onEvict(id)}>Evict…</TerminalButton>
      </div>

      <Heading>Primary</Heading>
      <div className="grid grid-cols-2 gap-1.5">
        <Fact raised k="Pinned states" v={Number(detail.pinned_states || 0).toLocaleString()} />
        <Fact raised k="Appends" v={rep.appends != null ? Number(rep.appends).toLocaleString() : '—'} />
        <Fact raised k="Memory" v={res ? fmtBytes(res.heap_alloc_bytes) : '—'} />
        <Fact raised k="Goroutines" v={res?.goroutines ?? '—'} />
        <Fact raised k="GC pause p99 (lifetime)" v={res?.gc_pause_p99_ns != null ? `${(res.gc_pause_p99_ns / 1e6).toFixed(1)} ms` : '—'} />
        <Fact raised k="GC CPU share" v={res?.gc_cpu_share != null ? `${(res.gc_cpu_share * 100).toFixed(1)}%` : '—'} />
        <Fact raised k="TCP conns (est / close_wait)"
          title="This member's own sockets. A rising close_wait means this member is not closing what its peers already closed."
          v={`${res?.tcp_sockets_established_own ?? '—'} / ${res?.tcp_sockets_close_wait ?? '—'}`} />
      </div>

      <Heading>Members</Heading>
      <GroupCard groupId={id} onToast={onToast} onOpenNamespaces={onOpenNamespaces} />

      <GroupInsights groupId={id} sizes={detail.primary_sizes || {}} instances={instances} />

      <Heading>Recent events</Heading>
      <div className={`max-h-72 overflow-auto ${RAISED} font-mono text-[11px]`}>
        {(detail.recent_events || []).length === 0 && <div className="px-3 py-3 text-studio-faint">None</div>}
        {(detail.recent_events || []).map((e, i) => (
          <div key={i} className="border-t border-studio-rule px-3 py-1 first:border-t-0">
            <span className="text-studio-faint">{new Date(e.time).toLocaleTimeString()} </span>
            <span className="text-studio-warning">{e.kind}</span> <span className="text-studio-body">{e.message}</span>
          </div>
        ))}
      </div>
    </div>
  )
}

// ClusterInspector: the deployment's configuration and the backing store's
// structure (backend and tables; the same view will describe etcd prefixes
// or DynamoDB tables when the referee moves).
export function ClusterInspector({ detail }) {
  const cfg = detail?.config || {}
  const store = detail?.store
  if (detail?.error) return <div className="p-4 text-sm text-studio-danger">{detail.error}</div>
  if (!detail) return <div className="skeleton m-4 h-24" aria-label="Loading" />
  return (
    <div className="p-4">
      <Heading>Configuration</Heading>
      <div className="grid grid-cols-2 gap-1.5">
        {Object.entries(cfg).map(([k, v]) => <Fact key={k} k={k.replaceAll('_', ' ')} v={String(v)} />)}
      </div>
      {store && (
        <>
          <Heading>Backing store · {store.backend}</Heading>
          <div className="flex flex-col gap-1.5">
            {(store.tables || []).map((t) => (
              <div key={t.name} className="bg-studio-card">
                <div className="border-b border-studio-rule px-3 py-1.5 font-mono text-xs font-semibold text-studio-text">{t.name}</div>
                <div className="px-3 py-1.5 font-mono text-[11px] leading-relaxed text-studio-faint">
                  {(t.columns || []).map((c) => <div key={c}>{c}</div>)}
                </div>
              </div>
            ))}
          </div>
        </>
      )}
    </div>
  )
}

// loadGroupDetail reads what a group's row needs: the member's record and
// the primary's sizes for the footprint chart. NOT the group's namespace
// listing: a group holds tens of thousands, so the row links to the
// Namespaces page, which searches and pages them on the server.
export async function loadGroupDetail(id) {
  const [d, gv] = await Promise.all([api.nodeDetail(id), api.group(id).catch(() => null)])
  const primary = gv && (gv.instances || []).find((i) => i.role === 'PRIMARY' && i.status !== 'DEAD')
  return { ...d, primary_sizes: primary ? primary.sizes : {} }
}

// GroupDetails is the open row of a group: it reads the group's record when
// the row opens, and again when the group's status changes (a cordon, an
// uncordon), so the buttons follow the state. `status` is the table's own
// live value; `instances` come from the console's 2 s read.
export function GroupDetails({ id, status, instances, onCordon, onUncordon, onEvict, onToast, onOpenNamespaces }) {
  const [detail, setDetail] = useState(null)
  useEffect(() => {
    let live = true
    loadGroupDetail(id)
      .then((d) => { if (live) setDetail(d) })
      .catch((e) => { if (live) setDetail({ error: String(e.message || e) }) })
    return () => { live = false }
  }, [id, status])
  return (
    <div className="pt-1 text-left">
      <GroupInspector id={id} detail={detail} instances={instances} onCordon={onCordon} onUncordon={onUncordon} onEvict={onEvict} onToast={onToast} onOpenNamespaces={onOpenNamespaces} />
    </div>
  )
}
