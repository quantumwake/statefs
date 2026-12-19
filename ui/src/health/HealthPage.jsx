import { useState } from 'react'
import { PageHeader, PanelGrid, ContentPanel, StatTile, TerminalButton, TerminalInput, TerminalTable, StatusDot, studio } from '@quantumwake/terminal-ux-components'
import { SparklineView } from '@quantumwake/terminal-ux-dashboard-components'
import { api } from '../api'
import ErrorBoundary from '../components/ErrorBoundary'
import EventsPanel from '../components/EventsPanel'
import ConnectivityPanel from '../components/ConnectivityPanel'
import { fmtBytes } from '../components/GroupsPanel'
import { GroupDetails } from '../inspect/Inspectors'
import { useOpenRows, useReveal, rowId } from '../lib/openRows'
import { usePalette } from '../graphkit/theme'

// HealthPage — the cluster's numbers, one page: the headline tiles, the
// control-path charts (ConnectivityPanel), every group's registration and
// load, a state lookup, and the event log. It was the "details" drawer
// under the graph; it is a page of its own now, so the topology keeps the
// whole height and these panels get room.
//
// The table's mem/go columns read RFC-0020's resource sample on a group's
// LIVE primary (primaryInstance). A "node" row IS a replication group, so
// the figure is one member's, never an aggregate; a leaderless group gets
// an em dash rather than an arbitrary member's heap. Per-member readings
// are in the group's open row. Nothing here polls on its own: it all rides
// App's 2s refresh (ConnectivityPanel reads the directory's history).
//
// A group's row opens in place (a click, Enter or Space; several can be open):
// its status, cordon and evict, the primary's figures, its members and their
// promote, and its events. A link (#/health/<group>) opens one; the topology's
// click on a group is such a link.

const STATUS = { ACTIVE: [studio.success, 'Active'], DRAINING: [studio.warning, 'Draining'] }
const status = (s) => { const [c, w] = STATUS[s] || [studio.danger, s ? s.charAt(0) + s.slice(1).toLowerCase() : 'Unknown']; return <StatusDot color={c} label={w} size={7} labelTone="text" /> }

export function primaryInstance(groups, nodeId) {
  const instances = groups[nodeId]?.instances || []
  return instances.find((i) => i.role === 'PRIMARY' && i.status !== 'DEAD') || null
}

export function NodesTable({ nodes, perNode, nodeMetrics, groups, linked, actions }) {
  const rows = useOpenRows(linked)
  useReveal('group', linked, nodes.some((n) => n.node_id === linked))
  const met = (n) => nodeMetrics[n.node_id] || {}
  const rep = (n) => met(n).reported || {}
  const res = (n) => primaryInstance(groups || {}, n.node_id)?.resources
  const columns = [
    { key: 'node_id', label: 'Group', mono: true },
    { key: 'status', label: 'Status', render: (n) => status(n.status) },
    { key: 'states', label: 'States', align: 'right', mono: true, render: (n) => (perNode[n.node_id] || 0).toLocaleString() },
    { key: 'rps', label: 'Req/s', align: 'right', mono: true, render: (n) => (met(n).rps || 0).toFixed(1) },
    { key: 'err', label: 'Err %', align: 'right', mono: true, render: (n) => <span className={(met(n).errRate || 0) > 0 ? 'text-studio-danger' : ''}>{(met(n).errRate || 0).toFixed(1)}</span> },
    { key: 'p95', label: 'p95 ms', align: 'right', mono: true, render: (n) => (met(n).p95 != null ? met(n).p95 : '—') },
    { key: 'appends', label: 'Appends', align: 'right', mono: true, render: (n) => (rep(n).appends != null ? Number(rep(n).appends).toLocaleString() : '—') },
    { key: 'mem', label: 'Memory', align: 'right', mono: true, render: (n) => (res(n) ? fmtBytes(res(n).heap_alloc_bytes) : '—') },
    { key: 'go', label: 'Goroutines', align: 'right', mono: true, render: (n) => res(n)?.goroutines ?? '—' },
    { key: 'heartbeat', label: 'Heartbeat', mono: true, render: (n) => (n.last_heartbeat ? new Date(n.last_heartbeat).toLocaleTimeString() : '—') },
  ]
  return (
    <TerminalTable look="studio" framed={false} columns={columns} rows={nodes} rowKey={(n) => n.node_id} empty="No groups registered"
      rowId={(n) => rowId('group', n.node_id)} expandedKeys={rows.open} onRowClick={(n) => rows.toggle(n.node_id)}
      renderDetails={(n) => <GroupDetails id={n.node_id} status={n.status} instances={groups?.[n.node_id]?.instances || []} {...actions} />} />
  )
}

function LoadBars({ nodes, perNode }) {
  const max = Math.max(1, ...nodes.map((n) => perNode[n.node_id] || 0))
  if (nodes.length === 0) return <div className="text-sm text-studio-faint">No groups</div>
  return (
    <div className="flex flex-col gap-2">
      {nodes.map((n) => {
        const c = perNode[n.node_id] || 0
        return (
          <div key={n.node_id} className="flex items-center gap-3">
            <span className="w-32 truncate font-mono text-xs text-studio-muted" title={n.node_id}>{n.node_id}</span>
            <div className="h-2 flex-1 bg-studio-track"><div className="h-full bg-studio-accent" style={{ width: `${(c / max) * 100}%` }} /></div>
            <span className="w-16 text-right font-mono text-xs text-studio-muted">{c.toLocaleString()}</span>
          </div>
        )
      })}
    </div>
  )
}

// ResolveState: a single-state lookup. The directory holds up to millions
// of states and is never listed.
function ResolveState() {
  const [q, setQ] = useState('')
  const [res, setRes] = useState(null)
  const [busy, setBusy] = useState(false)
  const run = async () => {
    if (!q.trim()) return
    setBusy(true)
    try { setRes(await api.route(q.trim())) } catch (e) { setRes({ error: String(e.message || e) }) } finally { setBusy(false) }
  }
  return (
    <div className="flex flex-col gap-2">
      <div className="flex gap-2">
        <div className="min-w-0 flex-1"><TerminalInput value={q} onChange={(e) => setQ(e.target.value)} onKeyDown={(e) => e.key === 'Enter' && run()} placeholder="State id" size="small" /></div>
        <TerminalButton onClick={run} disabled={busy} size="small" variant="primary">{busy ? 'Looking…' : 'Resolve'}</TerminalButton>
      </div>
      {res && (
        <div className="text-sm">
          {res.error && <span className="text-studio-danger">{res.error}</span>}
          {!res.error && res.found === false && <span className="text-studio-faint">Not pinned to any group</span>}
          {!res.error && res.found && <span className="flex flex-wrap items-center gap-2 text-studio-muted">On <span className="font-mono text-studio-text">{res.node_id}</span>{status(res.status)}</span>}
        </div>
      )}
      <p className="m-0 text-xs text-studio-faint">The directory holds up to millions of states, so it is never listed. Look one up by its id.</p>
    </div>
  )
}

export default function HealthPage({ nodes, perNode, nodeMetrics, groups, events, rps, p95hist, metrics, linked = '', actions = {} }) {
  const lat = metrics?.request_latency_ms || {}
  const byStatus = metrics?.by_status || {}
  const total = metrics?.requests_total || 0
  const errRate = total ? (((byStatus['4xx'] || 0) + (byStatus['5xx'] || 0)) / total) * 100 : 0
  const cur = rps.length ? rps[rps.length - 1] : 0
  const series = usePalette().studio.series
  return (
    <div className="flex min-h-full flex-col">
      <PageHeader title="Health" description="Requests, latency, replication and resources across the cluster. Updated every 2 seconds." />
      <PanelGrid padding="12px 24px 24px">
        <StatTile label="Requests per second" value={cur.toFixed(1)} note={`${Number(total).toLocaleString()} since start`} span={3} />
        <StatTile label="Errors" value={errRate.toFixed(1)} unit="%" span={3} />
        <StatTile label="Latency p95" value={lat.p95 ?? '—'} unit="ms" note={`p50 ${lat.p50 ?? '—'} · p99 ${lat.p99 ?? '—'}`} span={3} />
        <StatTile label="States" value={Object.values(perNode).reduce((a, b) => a + b, 0).toLocaleString()} note={`${nodes.length} group${nodes.length === 1 ? '' : 's'}`} span={3} />
        <ContentPanel title="Throughput" subtitle="Requests per second" span={6}>
          <SparklineView data={rps} color={series[0]} showValue format={(v) => `${v.toFixed(1)}/s`} />
        </ContentPanel>
        <ContentPanel title="Latency" subtitle="p95, milliseconds" span={6}>
          <SparklineView data={p95hist} color={series[2]} showValue format={(v) => `${Math.round(v)} ms`} />
        </ContentPanel>
        <ContentPanel span={12} padding={0}>
          <ErrorBoundary label="connectivity"><ConnectivityPanel groups={groups} /></ErrorBoundary>
        </ContentPanel>
        <ContentPanel title="Groups" subtitle="Registrations and load, one row per replication group" span={12} padding={0}>
          <div className="overflow-x-auto"><NodesTable nodes={nodes} perNode={perNode} nodeMetrics={nodeMetrics} groups={groups} linked={linked} actions={actions} /></div>
        </ContentPanel>
        <ContentPanel title="States per group" span={6}><LoadBars nodes={nodes} perNode={perNode} /></ContentPanel>
        <ContentPanel title="Find a state" span={6}><ResolveState /></ContentPanel>
        <ContentPanel title="Events" subtitle="Errors and events, newest first" span={12}>
          <ErrorBoundary label="events"><EventsPanel events={events} nodes={nodes} /></ErrorBoundary>
        </ContentPanel>
      </PanelGrid>
    </div>
  )
}
