import { useEffect, useState } from 'react'
import { LineView, seriesColor, formatBytes } from '@quantumwake/terminal-ux-dashboard-components'
import { api } from '../api'
import { memberName } from './GroupsPanel'

// Bytes formatter rule (2026-09-14): the wire and every history series stay
// in bytes / bytes-per-second — never rescaled here. Only a SHOWN figure
// gets scaled, and by ONE rule for the whole console:
// @quantumwake/terminal-ux-dashboard-components' formatBytes (0.1.30),
// which LineView applies to y-axis ticks AND tooltip values through its
// `yFormat` prop. The four byte charts below (io_bytes_s,
// network_bytes_s and the two tcp queue gauges) pass it; nothing here
// hand-rolls a unit, and GroupsPanel's fmtBytes — the console's cell-side
// formatter — is the same function behind an em dash for an absent
// reading (see that file's top comment).

// ConnectivityPanel — every member's control-path health, charted from the
// directory's SERVER-side history (the in-memory telemetry adapter, P13):
// the window survives refreshes and panel toggles.
//
// The charts are SELECTION-driven. Default: one dashed aggregate line per
// group (worst lag / avg delay / total ingest). Chips drill down: a member
// chip adds that member's observed line (solid), a group chip its
// aggregate (dashed), the cluster chip the cluster-wide aggregate. Chips
// double as the legend — a displayed chip wears its series color.
//
// Charts 4-6 are the member resource picture (RFC-0020 §6.2):
// process CPU, memory used and input/output bytes/s, from the same
// GET /api/v1/cluster/telemetry/history response, under the metric names
// the sampler adds beside lag/heartbeat/ingest — cpu_percent,
// memory_used_ratio and io_bytes_s (a fourth, disk_used_ratio, is drawn as
// a meter in the member table, not a chart, per §6.2's "the library
// addition"). cpu_percent is always percent of ONE core — the sampler
// emits no percent-of-limit series — so a member under a cgroup CPU limit
// shows its limit-relative percentage in the member table instead.
// memory_used_ratio is only emitted for a member that reported a cgroup
// memory limit (RFC-0020 §6.2, "the series"); a member with no limit
// contributes no point to this metric at all, and its heap bytes (not a
// ratio, so not chartable here) are in the member table.
//
// Charts 7-8 are RFC-0020's §14 amendment (2026-09-14): network
// bytes/s (rx+tx across every interface but loopback, summed per POD —
// containers in a pod share one network namespace, so this is per pod,
// not per container and not host-wide) and cpu_throttled_ratio
// (Δnr_throttled / Δnr_periods from cpu.stat, 0–1 — the share of
// scheduling periods in which the kernel throttled a member, worst member
// charted here; RFC-0020 amendment §14, finding 1 — never derived from
// throttled time over wall time, which sums across every CPU a multi-core
// member has). Both ride the sampler's derived series like io_bytes_s
// above — no new poll. Steal time is HOST-wide (every member on the same
// node reports the same steal%) and lives only in the member table, not
// as a chart here. disk_in_flight/disk_io_time_ms — the node's
// data-directory device, also host-wide — are NOT surfaced anywhere in
// the console at all (RFC-0020 amendment §14, finding 8 corrects an
// earlier version of this comment that claimed a member-table column for
// them): no chart here, and no column in the member table either. They
// exist in the resources block, the history endpoint's disk_io_busy_ratio
// series, and the smoke drill only.
//
// Charts 9-11 are RFC-0020 §15's amendment (2026-09-14): tcp
// send queue and tcp receive queue (kernel socket buffers, THIS MEMBER'S
// OWN SOCKETS — corrected 2026-09-14: the history scope is `process`, not
// `pod`, because the own-socket join below excludes a sidecar's sockets —
// tx_queue is write_seq - snd_una: bytes this member has WRITTEN but not
// yet ACKNOWLEDGED by the peer, unsent plus in flight (not "sent but not yet acknowledged" -- a fast writer with a
// slow-acking peer shows a high send queue even for bytes the kernel has
// not put on the wire yet) / the application has not yet read off
// `tcp_send_queue_bytes` / `tcp_receive_queue_bytes`, summed over the
// member's OWN sockets in /proc/net/tcp[6]: the files are the pod's whole
// network namespace, and the member joins them against its own
// /proc/self/fd so a sidecar's backed-up queues are not charted here as
// this member's, D-R13) and tcp retransmit ratio (Δretrans_segs / Δout_segs, worst member — the
// chart is PERCENT-scaled, unlike cpu_throttled_ratio/memory_used_ratio
// above which stay a raw 0-1: a retransmit ratio is read as a percentage
// by everyone who reads one, so buildSeries's `pct` flag multiplies by 100
// before rounding — see below).
// The two queue charts are drawn as two ordinary METRICS entries rather
// than one dual-line chart: LineView draws one line per series already
// (member spread bands, same as every other chart here), so a second
// "line per queue direction" needs no new chart shape, only a second
// caption.

const POLL_MS = 2000
const WINDOW = '15m'

// Per-metric aggregation semantics (what a group/cluster line MEANS). The
// aggregate line is smoothed (3-bucket moving average — it is derived
// anyway); its band is the raw min–max member spread; member lines stay
// raw observations.

// The two byte formatters the charts below share with the member table:
// the library's one unit rule, a rate marked "/s" by the library itself.
const bytes = (v) => formatBytes(v)
const bytesPerSecond = (v) => formatBytes(v, true)

const METRICS = [
  { key: 'lag_rows', agg: 'max', caption: 'replication lag (rows behind group head) — line: worst member (smoothed), band: member spread' },
  { key: 'heartbeat_delay_ms', agg: 'avg', caption: 'heartbeat delay (ms), send → receive — line: average (smoothed), band: member spread' },
  { key: 'ingest_rows_s', agg: 'sum', caption: 'ingest rate (rows/s) — line: total (smoothed), band: member spread' },
  { key: 'read_requests_s', agg: 'sum', caption: 'client reads (requests/s) — state, rows, postings and range reads answered — line: total (smoothed), band: member spread' },
  { key: 'read_rows_s', agg: 'sum', caption: 'rows read (rows/s) returned to clients — line: total (smoothed), band: member spread' },
  { key: 'cpu_percent', agg: 'max', decimals: 1, caption: 'process CPU — percent of one core — line: worst member (smoothed), band: member spread; a cgroup-limited member also shows percent-of-limit in the member table' },
  { key: 'memory_used_ratio', agg: 'max', decimals: 3, caption: 'memory used — cgroup used / limit, 0–1 — line: worst member (smoothed), band: member spread; a member with no cgroup limit reports no line here — see its heap bytes in the member table' },
  { key: 'io_bytes_s', agg: 'sum', yFormat: bytesPerSecond, caption: 'input + output bytes/s — line: total (smoothed), band: member spread' },
  { key: 'network_bytes_s', agg: 'sum', yFormat: bytesPerSecond, caption: 'network bytes/s — receive + transmit, every interface but loopback, per pod (containers in a pod share one network namespace) — line: total (smoothed), band: member spread' },
  { key: 'cpu_throttled_ratio', agg: 'max', decimals: 3, caption: 'cpu throttled — cgroup (per container): share of scheduling periods in which the kernel throttled this container (cgroup), 0–1; host-wide steal is in the member table — line: worst member (smoothed), band: member spread' },
  { key: 'tcp_send_queue_bytes', agg: 'max', yFormat: bytes, caption: 'tcp send queue — kernel socket buffers, this member\'s own sockets: bytes written but not yet acknowledged (unsent + in flight) — line: worst member (smoothed), band: member spread' },
  { key: 'tcp_receive_queue_bytes', agg: 'max', yFormat: bytes, caption: 'tcp receive queue — kernel socket buffers, this member\'s own sockets: bytes not yet read — line: worst member (smoothed), band: member spread' },
  { key: 'tcp_retransmit_ratio', agg: 'max', decimals: 1, pct: true, caption: 'tcp retransmit ratio (%) — retransmitted / sent segments, per pod — line: worst member (smoothed), band: member spread' },
]

const WINDOW_MS = 15 * 60 * 1000

const shortGroup = (gid) => gid.split('.').pop()

// aggregate folds member series into one derived series, bucket by bucket
// (sample times are server-aligned, so buckets line up across members).
// Each point carries the raw min–max member spread (the envelope band);
// the line itself is lightly smoothed — it is derived either way.
function aggregate(id, memberSeries, fn) {
  const buckets = new Map()
  for (const s of memberSeries) {
    // points may be [] (member aged out of the window mid-churn); old
    // servers even sent null — never trust it iterable.
    for (const p of s.points || []) {
      if (!buckets.has(p.t)) buckets.set(p.t, [])
      buckets.get(p.t).push(p.v)
    }
  }

  const points = [...buckets.entries()]
    .sort(([a], [b]) => (a < b ? -1 : 1))
    .map(([t, vs]) => {
      let v = 0
      if (fn === 'max') v = Math.max(...vs)
      else if (fn === 'sum') v = vs.reduce((a, b) => a + b, 0)
      else v = vs.reduce((a, b) => a + b, 0) / vs.length
      return { t, v, lo: Math.min(...vs), hi: Math.max(...vs) }
    })

  // 3-bucket moving average on the line only (never the band bounds).
  const smoothed = points.map((p, i) => {
    const win = points.slice(Math.max(0, i - 2), i + 1)
    return { ...p, v: win.reduce((a, b) => a + b.v, 0) / win.length }
  })
  return { id, points: smoothed }
}

const freshColor = (sec) =>
  sec < 5 ? 'text-midnight-success-bright' : sec < 20 ? 'text-midnight-warning-bright' : 'text-midnight-danger-bright'

// Colors belong to ENTITIES, never to display positions: a group keeps its
// sorted-order palette slot whether or not anything else is selected
// (deselecting group-a must not repaint group-b), members wear lightened
// shades of their group's hue, and the cluster aggregate has its own fixed
// violet (outside the first group slots).
const CLUSTER_COLOR = '#9085e9'

const shade = (hex, k) => {
  const n = parseInt(hex.slice(1), 16)
  const mix = (c) => Math.round(c + (255 - c) * k)
  const [r, g, b] = [mix(n >> 16), mix((n >> 8) & 255), mix(n & 255)]
  return `#${((r << 16) | (g << 8) | b).toString(16).padStart(6, '0')}`
}

function Chip({ label, sub, subClass, active, color, onClick }) {
  return (
    <button
      onClick={onClick}
      className={`flex items-center gap-1.5 border px-2 py-0.5 font-mono text-[11px] transition-colors ${
        active ? 'border-midnight-border-glow bg-midnight-elevated' : 'border-midnight-border/60 bg-midnight-surface opacity-60 hover:opacity-100'
      }`}
    >
      <span className="h-2 w-2" style={{ background: active ? color : '#33333855' }} />
      <span className={active ? 'text-midnight-text-primary' : 'text-midnight-text-secondary'}>{label}</span>
      {sub != null && <span className={subClass}>{sub}</span>}
    </button>
  )
}

export default function ConnectivityPanel({ groups }) {
  const [hist, setHist] = useState(null) // { ...history, at: fetch time (ms) }
  const [sel, setSel] = useState([]) // entity keys; [] = default (every group)
  const [maxed, setMaxed] = useState(false)

  useEffect(() => {
    let live = true
    const load = () => api.telemetryHistory(WINDOW).then((h) => live && setHist({ ...h, at: Date.now() })).catch(() => {})
    load()
    const t = setInterval(load, POLL_MS)
    return () => { live = false; clearInterval(t) }
  }, [])

  // The entity tree, from the LIVE roster (freshness comes with it).
  const groupIds = Object.keys(groups || {}).sort()
  // A member's identity here is its FULL instance id, which is what the
  // history endpoint's series.id carries: an instance id is
  // "<k8s namespace>.<pod name>", so two groups running one release in two
  // namespaces have members whose short names are identical and whose
  // series are not. `name` is the display form and is never a key.
  const membersOf = (gid) =>
    [...(groups[gid].instances || [])]
      .filter((m) => m.status !== 'DEAD')
      .map((m) => ({
        id: m.instance_id,
        name: memberName(m.instance_id),
        sec: m.last_heartbeat ? Math.max(0, (Date.now() - new Date(m.last_heartbeat)) / 1000) : Infinity,
      }))
      .sort((a, b) => a.id.localeCompare(b.id))

  // Displayed entities in stable order (cluster, groups, members).
  const active = sel.length ? sel : groupIds.map((g) => `g:${g}`)
  const displayed = [
    ...(active.includes('cluster') ? ['cluster'] : []),
    ...groupIds.filter((g) => active.includes(`g:${g}`)).map((g) => `g:${g}`),
    ...groupIds.flatMap((g) => membersOf(g).map((m) => `m:${m.id}`)).filter((k) => active.includes(k)),
  ]

  // Entity-owned colors (selection-independent — see shade()).
  const groupOfMember = (instanceID) =>
    groupIds.find((g) => (groups[g].instances || []).some((m) => m.instance_id === instanceID))
  const colorOf = (key) => {
    if (key === 'cluster') return CLUSTER_COLOR
    if (key.startsWith('g:')) return seriesColor(groupIds.indexOf(key.slice(2)))
    const mid = key.slice(2)
    const gid = groupOfMember(mid)
    if (!gid) return '#707078'
    const idx = membersOf(gid).findIndex((m) => m.id === mid)
    return shade(seriesColor(groupIds.indexOf(gid)), 0.22 * (idx + 1))
  }
  const toggle = (key) => setSel((cur) => {
    const base = cur.length ? cur : groupIds.map((g) => `g:${g}`)
    return base.includes(key) ? base.filter((k) => k !== key) : [...base, key]
  })

  // Chart series per metric, in display order; aggregates are dashed.
  // x is a real TIME axis (the chart pins the last WINDOW as its domain, so
  // the width holds steady poll to poll and a missing bucket shows as a
  // stretch, not a collapse). Every serie is still laid on ONE canonical
  // timeline (the union of displayed buckets) with null gaps, so a member
  // that skipped a heartbeat breaks its line instead of bridging it.
  // mult scales the raw series value before rounding — only tcp_retransmit_
  // ratio uses it (0-1 → percent, as a "max, percent" chart), unlike
  // cpu_throttled_ratio/memory_used_ratio above which stay a raw 0-1 with
  // no chart-side unit conversion. Not a formatter (the library has none —
  // see the file-top comment): a plain arithmetic transform of the value
  // handed to LineView, same as the existing decimal rounding below.
  const buildSeries = (metric, fn, decimals = 1, mult = 1) => {
    const scale = 10 ** decimals
    const memberSeries = hist?.metrics?.[metric] || []
    const picked = displayed.map((key) => {
      let s, label
      if (key === 'cluster') {
        s = aggregate('cluster', memberSeries, fn)
        label = s.id
      } else if (key.startsWith('g:')) {
        const gid = key.slice(2)
        s = aggregate(shortGroup(gid), memberSeries.filter((x) => x.group === gid), fn)
        label = s.id
      } else {
        // key.slice(2) is the member's FULL instance id, which is exactly
        // what series.id carries. The series keeps that id rather than the
        // short display name: two groups running one release in two k8s
        // namespaces can both be displayed at once, and their members'
        // short names are identical — the chips carry the readable name,
        // and they are this chart's legend.
        s = memberSeries.find((x) => x.id === key.slice(2)) || { points: [] }
        label = key.slice(2)
      }
      return { key, id: label, byT: new Map((s.points || []).map((p) => [p.t, p])) }
    })

    const timeline = [...new Set(picked.flatMap((s) => [...s.byT.keys()]))].sort()
    return picked.map((s) => ({
      id: s.id,
      color: colorOf(s.key),
      data: timeline.map((t) => {
        const p = s.byT.get(t)
        return p
          ? { x: new Date(t), y: Math.round(p.v * mult * scale) / scale, lo: p.lo != null ? p.lo * mult : p.lo, hi: p.hi != null ? p.hi * mult : p.hi }
          : { x: new Date(t), y: null }
      }),
    }))
  }

  const chartStyle = {
    height: 200,
    margin: { top: 10, right: 16, bottom: 28, left: 56 },
    maxXTicks: 5,
    maxYTicks: 4,
    areaOpacity: 0,
    yFromZero: true,
    showXLegend: false,
    showYLegend: false,
  }
  // The visible window: the last WINDOW up to the fetch instant.
  const xDomain = hist ? [new Date(hist.at - WINDOW_MS), new Date(hist.at)] : undefined

  return (
    <div className={maxed ? 'fixed inset-0 z-40 overflow-auto bg-studio-ground p-4' : 'p-[14px]'}>
      <section>
        <h2 className="m-0 text-[13px] font-semibold text-studio-text">Connectivity</h2>
        <p className="m-0 mb-3 text-xs text-studio-faint">Control-path health, live. Pick a group or a member to chart it.</p>
        <div className="mb-2 flex items-start justify-between gap-3">
          <div className="flex flex-wrap items-center gap-1.5">
            <Chip label="cluster" active={displayed.includes('cluster')} color={colorOf('cluster')} onClick={() => toggle('cluster')} />
            {groupIds.map((g) => (
              <span key={g} className="flex items-center gap-1.5 border-l border-midnight-border/60 pl-1.5">
                <Chip label={shortGroup(g)} active={displayed.includes(`g:${g}`)} color={colorOf(`g:${g}`)} onClick={() => toggle(`g:${g}`)} />
                {membersOf(g).map((m) => (
                  <Chip
                    key={m.id} label={m.name}
                    sub={m.sec === Infinity ? 'never' : `${m.sec.toFixed(0)}s`} subClass={freshColor(m.sec)}
                    active={displayed.includes(`m:${m.id}`)} color={colorOf(`m:${m.id}`)} onClick={() => toggle(`m:${m.id}`)}
                  />
                ))}
              </span>
            ))}
          </div>
          <span className="flex items-center gap-1">
            {sel.length > 0 && (
              <button onClick={() => setSel([])} title="reset to group aggregates" className="px-1 font-mono text-[11px] text-midnight-text-subdued hover:text-midnight-text-primary">reset</button>
            )}
            <button onClick={() => setMaxed((m) => !m)} title={maxed ? 'restore' : 'maximize'} className="px-1 text-midnight-text-subdued hover:text-midnight-text-primary">{maxed ? '✕' : '⤢'}</button>
          </span>
        </div>

        {/* Panels keep one size and tile side by side, wrapping when the width (or the
            resized details panel) runs out — maximizing gives more panels per row,
            never taller ones stacked in a single column. */}
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(420px,100%),1fr))] gap-3">
          {METRICS.map(({ key, agg, decimals, pct, yFormat, caption }) => (
            <div key={key} className="min-w-0 bg-studio-card p-1">
              <div className="px-2 pt-1 text-[11px] text-studio-faint">{caption}</div>
              <LineView data={buildSeries(key, agg, decimals, pct ? 100 : 1)} xColumn="x" yColumn="y" xScale="time" xDomain={xDomain} yFormat={yFormat} style={chartStyle} />
            </div>
          ))}
        </div>
      </section>
    </div>
  )
}
