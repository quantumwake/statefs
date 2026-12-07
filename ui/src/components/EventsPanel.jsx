import { useMemo, useState } from 'react'
import { TerminalSelect } from '@quantumwake/terminal-ux-components'

const levelColor = (l) =>
  l === 'error' ? 'text-midnight-danger-bright' : l === 'warn' ? 'text-midnight-warning-bright' : 'text-midnight-text-muted'

const fmtTime = (t) => {
  try { return new Date(t).toLocaleTimeString() } catch { return t }
}

// Error/event feed for the cluster and per-node, filterable. The operator's
// error log from the cluster's vantage (upstream failures, fail-closed routing,
// registration problems).
export default function EventsPanel({ events, nodes }) {
  const [filter, setFilter] = useState('')
  const list = useMemo(() => {
    const evs = Array.isArray(events) ? events : []
    if (!filter) return evs
    if (filter === 'cluster') return evs.filter((e) => !e.node)
    return evs.filter((e) => e.node === filter)
  }, [events, filter])

  const options = ['', 'cluster', ...nodes.map((n) => n.node_id)]

  return (
    <div>
      <div className="mb-2 flex items-center justify-end">
        <TerminalSelect value={filter} options={options} onChange={setFilter} size="small" />
      </div>
      <div className="max-h-[300px] overflow-auto border border-midnight-border font-mono text-[11px]">
        {list.length === 0 && <div className="px-3 py-6 text-center text-midnight-text-subdued">no events — all healthy</div>}
        {list.map((e, i) => (
          <div key={i} className="flex gap-3 border-t border-midnight-border/40 px-3 py-1">
            <span className="shrink-0 text-midnight-text-subdued">{fmtTime(e.time)}</span>
            <span className={`w-12 shrink-0 uppercase ${levelColor(e.level)}`}>{e.level}</span>
            <span className="w-16 shrink-0 text-midnight-accent-bright">{e.node || 'cluster'}</span>
            <span className="truncate text-midnight-text-body" title={e.message}>{e.message}</span>
          </div>
        ))}
      </div>
    </div>
  )
}
