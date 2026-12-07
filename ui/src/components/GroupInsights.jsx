import { useEffect, useState, useCallback } from 'react'
import { BarView } from '@quantumwake/terminal-ux-dashboard-components'
import { api } from '../api'
import { useLatestSeries } from '../telemetryLatest'
import { formatBytes } from '@quantumwake/terminal-ux-dashboard-components'
import { fmtBytes, memberName, tcpQueuesAgeNote } from './GroupsPanel'

// GroupInsights — the group drawer's visual detail: the leadership
// TIMELINE (every term change with its mode: switchover vs failover), a
// RESOURCE ROLL-UP (RFC-0020 §6.2 — the group's worst member on each
// resource axis), and the TOP NAMESPACES by footprint as a bar chart.
//
// Polling: most of the roll-up's per-member axes come from `instances`,
// passed down from App's existing 2s refresh (which already fetches every
// group's instances with their `resources` block) — this component adds
// no poll for them. io_bytes_s and, since the RFC-0020 amendment
// (2026-09-14), cpu_throttled_ratio are RATEs the sampler derives from
// consecutive reports and never carry on an instance, so they come from
// the telemetry history endpoint — through the ONE shared poll in
// ../telemetryLatest.js, which the member table in this same drawer also
// subscribes to, at the same 2s cadence as the refresh it rides beside.
// max io pressure needs no poll at all: pressure.io_some_avg10 is an
// instantaneous kernel percent already on the instance block, read the
// same way as max cpu / max memory below.
//
// RFC-0020 §15 amendment (2026-09-14) adds three more tiles, all PER POD:
// max retransmit (tcp_retransmit_ratio, a RATE — same telemetryLatest poll
// as io/throttled above, since the instance block carries no ratio to read
// directly), max receive queue (tcp_receive_queue_bytes, a GAUGE straight
// off the instance block, worstBy'd the same way as max cpu/memory — no
// poll), and max close_wait (tcp_sockets_close_wait, also a block GAUGE —
// the member's own sockets stuck in CLOSE_WAIT, a rising count meaning
// this member itself is not closing what its peer already closed).

// worstBy scans a group's live instances for the highest (or, for disk,
// lowest-free) reading on one resource axis and names the member that
// holds it — "who do I look at first" is the roll-up's whole job.
// readSampledAt, when given, additionally records one field off the SAME
// winning member's block onto `best` -- used by the two own-socket tiles
// below (max receive queue, max close_wait) to carry tcp_queues_sampled_at
// alongside the value they won on, since that pass runs on its own,
// slower cadence than the rest of the block (see GroupsPanel's tcpQueuesAgeNote).
function worstBy(instances, read, { lowest = false, readSampledAt } = {}) {
  let best = null
  for (const m of instances) {
    const r = m.resources
    if (!r) continue
    const v = read(r)
    if (v == null || Number.isNaN(v)) continue
    if (best == null || (lowest ? v < best.value : v > best.value)) {
      best = { value: v, member: memberName(m.instance_id), sampledAt: readSampledAt ? readSampledAt(r) : null }
    }
  }
  return best
}

// modeOf classifies a ledger reason into the honest label.
//
// "resumed" comes before the reaper/failover test on purpose: the reaper
// writes "reaper: primary returned and resumed" when the candidate it
// promotes IS the group's reference primary (reapPromotionReason,
// cluster/pkg/postgres/instances.go) — the group's own leader restarted,
// confirmed its position and took the role back. Nothing failed over and
// nothing was lost, so it must not read FAILOVER in red next to the real
// ones.
function modeOf(reason) {
  const r = (reason || '').toLowerCase()
  if (r.includes('leader-drained') || r.includes('switchover from')) return 'switchover'
  if (r.includes('returned and resumed')) return 'resumed'
  if (r.includes('failover') || r.includes('reaper')) return 'failover'
  return 'promotion'
}

const modeStyle = {
  switchover: 'text-midnight-success-bright border-midnight-success-bright/40',
  resumed: 'text-midnight-info-bright border-midnight-info-bright/40',
  failover: 'text-midnight-danger-bright border-midnight-danger-bright/40',
  promotion: 'text-midnight-warning-bright border-midnight-warning-bright/40',
}

export default function GroupInsights({ groupId, sizes, instances = [] }) {
  const [terms, setTerms] = useState([])
  const latest = useLatestSeries()
  // Both maps are keyed by the member's FULL instance id (the series
  // identity — short ids collide across groups), so the roll-up shortens
  // for display and never for lookup.
  const ioByInstance = latest?.io_bytes_s?.[groupId]
  const throttledByInstance = latest?.cpu_throttled_ratio?.[groupId]
  const retransByInstance = latest?.tcp_retransmit_ratio?.[groupId]

  const refresh = useCallback(async () => {
    try { setTerms(await api.groupTerms(groupId) || []) } catch { /* history unavailable */ }
  }, [groupId])

  useEffect(() => {
    refresh()
    const t = setInterval(refresh, 5000)
    return () => clearInterval(t)
  }, [refresh])

  // Top namespaces by size for the bar chart (readable cap at 12).
  const bars = Object.entries(sizes || {})
    .map(([ns, s]) => ({ group: ns, value: s.total_bytes || 0 }))
    .sort((a, b) => b.value - a.value)
    .slice(0, 12)

  // A DEAD member's last sample is not the group's current worst — the
  // sampler skips dead members too (cluster/pkg/telemetry/sampler.go).
  const live = instances.filter((m) => m.status !== 'DEAD')
  const withResources = live.filter((m) => m.resources)
  const maxCPU = worstBy(live, (r) => r.cpu_percent_core)
  const maxMemRatio = worstBy(live, (r) =>
    r.memory_used_bytes != null && r.memory_limit_bytes ? r.memory_used_bytes / r.memory_limit_bytes : null)
  const minDiskFree = worstBy(live, (r) =>
    r.disk_total_bytes > 0 ? r.disk_free_bytes / r.disk_total_bytes : null, { lowest: true })
  const ioValues = ioByInstance && Object.values(ioByInstance)
  const sumIO = ioValues && ioValues.length ? ioValues.reduce((a, b) => a + b, 0) : null
  // max throttled: highest cpu_throttled_ratio across members, from the
  // shared history poll (the instance block has no rate to read directly).
  const throttledEntries = throttledByInstance && Object.entries(throttledByInstance)
  const maxThrottled = throttledEntries && throttledEntries.length
    ? throttledEntries.reduce((best, [id, v]) => (best == null || v > best.value ? { value: v, member: memberName(id) } : best), null)
    : null
  // max io pressure: pressure.io_some_avg10 is instantaneous, straight off
  // the instance block, same shape as maxCPU/maxMemRatio above.
  const maxIoPressure = worstBy(live, (r) => r.pressure?.io_some_avg10)
  // max retransmit: highest tcp_retransmit_ratio across members, from the
  // shared history poll — same shape as maxThrottled above.
  const retransEntries = retransByInstance && Object.entries(retransByInstance)
  const maxRetrans = retransEntries && retransEntries.length
    ? retransEntries.reduce((best, [id, v]) => (best == null || v > best.value ? { value: v, member: memberName(id) } : best), null)
    : null
  // max receive queue / max close_wait: GAUGEs straight off the instance
  // block, same shape as maxCPU/maxMemRatio/maxIoPressure above — no poll.
  const maxReceiveQueue = worstBy(live, (r) => r.tcp_receive_queue_bytes, { readSampledAt: (r) => r.tcp_queues_sampled_at })
  const maxCloseWait = worstBy(live, (r) => r.tcp_sockets_close_wait, { readSampledAt: (r) => r.tcp_queues_sampled_at })
  const absentSources = [...new Set(withResources.flatMap((m) => m.resources.absent || []))].sort()

  return (
    <>
      {withResources.length > 0 && (
        <>
          <div className="mt-4 text-[10px] uppercase tracking-wider text-midnight-text-subdued">resource roll-up</div>
          <div className="mt-1 grid grid-cols-2 gap-2 sm:grid-cols-4">
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued">max cpu</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxCPU ? `${maxCPU.value.toFixed(1)}%` : '—'}
                {maxCPU && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxCPU.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued">max memory</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxMemRatio ? `${(maxMemRatio.value * 100).toFixed(0)}%` : '—'}
                {maxMemRatio && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxMemRatio.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued">min disk free</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {minDiskFree ? `${(minDiskFree.value * 100).toFixed(0)}%` : '—'}
                {minDiskFree && <span className="ml-1 text-[10px] text-midnight-text-subdued">{minDiskFree.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued">io, group total</div>
              <div className="font-mono text-sm text-midnight-text-secondary">{sumIO == null ? '—' : formatBytes(sumIO, true)}</div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued" title="cgroup (per container): the worst member's share of scheduling periods in which the kernel throttled this container (cgroup)">max throttled</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxThrottled ? `${(maxThrottled.value * 100).toFixed(1)}%` : '—'}
                {maxThrottled && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxThrottled.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued" title="cgroup (per container): io.pressure some avg10 — percent of the last ten seconds the worst member's tasks stalled on input/output">max io pressure</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxIoPressure ? `${maxIoPressure.value.toFixed(1)}%` : '—'}
                {maxIoPressure && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxIoPressure.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued" title="per pod: worst member's retransmitted / sent tcp segments">max retransmit</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxRetrans ? `${(maxRetrans.value * 100).toFixed(1)}%` : '—'}
                {maxRetrans && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxRetrans.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued" title={`this member's own sockets: worst member's kernel tcp receive-queue bytes not yet read${tcpQueuesAgeNote(maxReceiveQueue?.sampledAt)}`}>max receive queue</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxReceiveQueue ? fmtBytes(maxReceiveQueue.value) : '—'}
                {maxReceiveQueue && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxReceiveQueue.member}</span>}
              </div>
            </div>
            <div className="border border-midnight-border/60 bg-midnight-base px-2 py-1">
              <div className="text-[9px] uppercase tracking-wider text-midnight-text-subdued" title={`this member's own sockets: worst member's own sockets stuck in CLOSE_WAIT — rising means this member is not closing what its peers already closed${tcpQueuesAgeNote(maxCloseWait?.sampledAt)}`}>max close_wait</div>
              <div className="font-mono text-sm text-midnight-text-secondary">
                {maxCloseWait ? maxCloseWait.value.toLocaleString() : '—'}
                {maxCloseWait && <span className="ml-1 text-[10px] text-midnight-text-subdued">{maxCloseWait.member}</span>}
              </div>
            </div>
          </div>
          {absentSources.length > 0 && (
            <div className="mt-1 text-[10px] text-midnight-text-subdued">
              absent on at least one member: {absentSources.join(', ')}
            </div>
          )}
        </>
      )}

      <div className="mt-4 text-[10px] uppercase tracking-wider text-midnight-text-subdued">leadership history</div>
      <div className="mt-1 max-h-44 overflow-auto border border-midnight-border/60">
        {terms.length === 0 && <div className="p-2 text-xs italic text-midnight-text-subdued">no promotions recorded</div>}
        {terms.map((t) => {
          const mode = modeOf(t.reason)
          return (
            <div key={t.term} className="flex items-center gap-2 border-b border-midnight-border/40 px-2 py-1 font-mono text-[11px]">
              <span className="w-12 text-midnight-text-subdued">t{t.term}</span>
              <span className={`border px-1 text-[9px] uppercase ${modeStyle[mode]}`}>{mode}</span>
              <span className="text-midnight-text-secondary">{(t.promoted_instance || '').split('.').pop()}</span>
              <span className="ml-auto text-midnight-text-subdued">{t.at ? new Date(t.at).toLocaleTimeString() : ''}</span>
            </div>
          )
        })}
      </div>

      {bars.length > 0 && (
        <>
          <div className="mt-4 text-[10px] uppercase tracking-wider text-midnight-text-subdued">
            top namespaces by footprint (of {Object.keys(sizes || {}).length} sized) — total {fmtBytes(bars.reduce((a, b) => a + b.value, 0))}
          </div>
          <div className="mt-1 border border-midnight-border/60 p-1">
            {/* Horizontal: 12 long namespace names never fit under vertical
                bars — down the left they stay legible at any count. */}
            <BarView
              data={bars} groupColumn="group" valueColumn="value" layout="horizontal"
              style={{
                height: bars.length * 24 + 60,
                margin: { top: 4, right: 16, bottom: 34, left: 110 },
                barLabels: false, maxXTicks: 4,
                tickWrap: false, tickTruncate: 14,
                showXLegend: false, showYLegend: false,
              }}
            />
          </div>
        </>
      )}
    </>
  )
}
