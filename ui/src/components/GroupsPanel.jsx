import { useEffect, useState, useCallback } from 'react'
import { TerminalSection, TerminalButton, TerminalTable, TerminalMeter, TerminalDialogConfirmation } from '@quantumwake/terminal-ux-components'
import { formatBytes } from '@quantumwake/terminal-ux-dashboard-components'
import { api } from '../api'
import { useLatestSeries } from '../telemetryLatest'
import ConfirmPromoteOverrideDialog from './ConfirmPromoteOverrideDialog'

// Bytes formatter rule (2026-09-14): the wire, the history series and the
// instance `resources` block all stay in bytes / bytes-per-second — never
// rescaled at the source. Every SHOWN byte figure in this console goes
// through ONE unit rule, the dashboard library's formatBytes (0.1.30):
// cells call fmtBytes below (formatBytes plus the console's em dash for an
// absent reading), a RATE calls formatBytes(v, true) so the "/s" comes
// from the same place the units do, and every chart y-axis and tooltip
// passes one of the two as LineView's `yFormat` (ConnectivityPanel). The
// next pass that adds a byte reading anywhere in the console should call
// one of these rather than re-deriving units.

// GroupsPanel — the replication-group view: every group's members with
// role, liveness, heartbeat age, replication progress, and the metering
// sizes each member reports (rows + bytes, engine -> heartbeat -> here).
// "make primary" runs a directory promotion (switchover intent).
//
// The member table also carries each member's last resource sample
// (RFC-0020 §6.2), riding on the instance as `resources` — CPU percent of
// one core, memory used (cgroup) or heap bytes when there is no cgroup
// limit, and a disk-used meter (value = 1 − free/total) with the D-R… Q5
// threshold mark at 85% used. A member with no block yet (old member, or
// no heartbeat received) renders an em dash, never a zero.
//
// After disk, a "why is it slow" group (RFC-0020 amendment, 2026-09-14):
// throttled, pressure, and steal — three short columns rather than one
// grouped header cell (TerminalTable has no column-group primitive).
// throttled reads cpu_throttled_ratio, a RATE the sampler derives from
// the raw cgroup counters (cpu_periods and cpu_throttled_periods on the
// instance are cumulative counts, not a share) — so it comes from the
// telemetry history endpoint, through the ONE shared poll in
// ../telemetryLatest.js rather than a poll per card (this component is
// mounted once per group on the groups panel, and again inside the group
// drawer). pressure is three PSI avg10 numbers (cpu/mem/io, "some", as the
// kernel prints them) straight off the instance block — small numbers
// that read faster as mono text than as three half-empty meters, so no
// TerminalMeter here (a meter's "how full" framing fits disk, not a
// stall-time percent that is usually near zero). Both are PER CONTAINER:
// the member's own cgroup.
//
// steal is the exception and is labelled as one wherever it appears
// (RFC-0020 I-7): it is HOST-WIDE, read from the node's /proc/stat, so
// every member sharing a node reports the same number. It is shown per
// member anyway, so "is the host oversubscribed" is answerable without
// leaving the table — but a reader who takes it as this pod's own will
// blame the wrong pod, which is what the column header says.
//
// After steal, RFC-0020 §15's amendment (2026-09-14) adds five short
// "network health" columns, each one's scope named in its own cell's
// tooltip (softnet, the only host-wide network reading, is not in this
// table at all): drops (network_drops_s, rx+tx dropped packets/s, per
// pod), retrans (tcp_retransmit_ratio, percent, per pod), queues
// (tcp_send_queue_bytes / tcp_receive_queue_bytes, "send / recv" —
// corrected 2026-09-14: this member's OWN sockets, history scope
// `process`, not per pod), listen ovf (tcp_listen_overflows_s, accept-queue
// overflow events/s, per pod — corrected 2026-09-14: ListenDrops alone
// with a fallback to ListenOverflows, not their sum) and conns (the
// member's own established / CLOSE_WAIT socket counts, with the pod-wide
// established (includes close_wait, corrected 2026-09-14), HOST-WIDE
// orphaned (corrected 2026-09-14) and pod-wide time_wait gauges in the
// cell's tooltip — Q26).
// drops, retrans and listen ovf are RATEs the sampler derives from
// consecutive reports — same reasoning as throttled above — so they ride
// the shared ../telemetryLatest.js poll. queues and conns are GAUGEs
// straight off the instance's own `resources` block (like disk), no
// history poll needed. Em dash per value, independently, when absent.

const POLL_MS = 2000

// memberName is an instance id's DISPLAY form ("default.group-b-0" →
// "group-b-0"). It is never a lookup key: an instance id is
// "<k8s namespace>.<pod name>", so two groups running one release in two
// namespaces have members whose short names are identical. Everything
// keyed by a member — the shared telemetry poll, the history series, the
// chart chips — is keyed by the FULL instance id and shortened only on
// the way to the screen.
export function memberName(instanceID) {
  return (instanceID || '').split('.').pop()
}

// fmtBytes renders a byte count human-readably. The UNITS are the
// library's (formatBytes, @quantumwake/terminal-ux-dashboard-components
// 0.1.30), the same function the connectivity charts' y-axes and tooltips
// pass as `yFormat`, so one reading never changes shape between a chart
// tick and a table cell. The only thing this wrapper keeps is the console's
// own rule: an ABSENT reading is an em dash, never "— B" — I-3 says a
// source that could not be read is not a measurement, and a unit printed
// beside a dash claims it was one.
export function fmtBytes(n) {
  if (n == null || isNaN(n)) return '—'
  return formatBytes(Number(n))
}

// age renders "how long ago" compactly (heartbeat freshness).
function age(ts) {
  if (!ts) return '—'
  const s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000)
  if (s < 60) return `${s.toFixed(0)}s`
  if (s < 3600) return `${Math.floor(s / 60)}m${Math.floor(s % 60)}s`
  return `${Math.floor(s / 3600)}h`
}

// tcpQueuesAgeNote answers "" or " · sampled Ns ago" for a reading off the
// own-socket pass (tcp_send_queue_bytes, tcp_receive_queue_bytes,
// tcp_sockets_established_own, tcp_sockets_close_wait) — that pass runs on its OWN cadence
// (pkg/resources/collector.go's tcpQueueSampleEvery), slower than the
// collector's sample tick, so a tick in between passes carries the SAME
// cached values forward inside a `resources` block whose other fields are
// fresh. Resources.tcp_queues_sampled_at is the pass's own last-success
// time; a healthy, still-within-one-poll-interval reading gets no note at
// all (a quiet tooltip is the common case), and a reading older than that
// gets an explicit age using the same `age()` compact form the heartbeat
// column already uses (Q26's tooltip pattern), so a reader can tell "this
// number is real but a few seconds behind" from "this number is wrong".
// Exported for GroupInsights' roll-up tiles, which read the same fields.
export function tcpQueuesAgeNote(sampledAt) {
  if (!sampledAt) return ''
  const ageMs = Date.now() - new Date(sampledAt).getTime()
  if (ageMs <= POLL_MS) return ''
  return ` · sampled ${age(sampledAt)} ago`
}

// DISK_THRESHOLD is the meter's warning mark — 85% used, a reading aid
// with no alert behind it (RFC-0020 §12 Q5).
const DISK_THRESHOLD = 0.85

// CPUCell renders the member's own-process CPU as a percent of one core
// (the same quantity the connectivity chart's cpu_percent series carries).
function CPUCell({ resources }) {
  if (!resources) return <span className="text-midnight-text-subdued">—</span>
  return <span className="text-midnight-text-body">{resources.cpu_percent_core.toFixed(1)}%</span>
}

// MemoryCell prefers the cgroup used/limit reading (what "available"
// means under Kubernetes); a member with no cgroup limit — a bare rig —
// falls back to its Go heap, labeled as such rather than implying a limit
// that does not exist.
function MemoryCell({ resources }) {
  if (!resources) return <span className="text-midnight-text-subdued">—</span>
  if (resources.memory_used_bytes != null) {
    return (
      <span className="flex flex-col items-end leading-tight">
        <span className="text-midnight-text-body">{fmtBytes(resources.memory_used_bytes)}</span>
        {resources.memory_limit_bytes != null && (
          <span className="text-[10px] text-midnight-text-subdued">/ {fmtBytes(resources.memory_limit_bytes)} limit</span>
        )}
      </span>
    )
  }
  return (
    <span className="flex flex-col items-end leading-tight">
      <span className="text-midnight-text-body">{fmtBytes(resources.heap_alloc_bytes)}</span>
      <span className="text-[10px] text-midnight-text-subdued">heap, no cgroup limit</span>
    </span>
  )
}

// DiskCell is a meter, not a number: "how full" reads faster as a bar
// with a mark than as a ratio. disk_total_bytes/disk_free_bytes are never
// absent once a block exists (RFC-0020 §6.2's source table), so only the
// whole block's absence needs the em-dash guard.
function DiskCell({ resources }) {
  if (!resources) return <span className="text-midnight-text-subdued">—</span>
  const { disk_total_bytes: total, disk_free_bytes: free } = resources
  const used = total - free
  const value = total > 0 ? used / total : undefined
  return (
    <TerminalMeter
      value={value}
      threshold={DISK_THRESHOLD}
      size="small"
      caption={`${fmtBytes(used)} / ${fmtBytes(total)}`}
    />
  )
}

// ThrottledCell reads cpu_throttled_ratio (0–1) from the shared telemetry
// history poll — the instance block only carries cpu_periods and
// cpu_throttled_periods, cumulative COUNTS, not a rate: the sampler
// derives the ratio from their delta (Δthrottled / Δperiods), never from
// throttled time over wall time, which sums across every CPU a multi-core
// member has and can exceed one period's wall time (RFC-0020 amendment
// §14, finding 1). null before the first history response lands, or when
// the member contributes no point (absent cgroup source) — em dash
// either way, never a fabricated zero.
function ThrottledCell({ ratio }) {
  if (ratio == null) return <span className="text-midnight-text-subdued">—</span>
  return (
    <span className="text-midnight-text-body" title="cgroup (per container): share of scheduling periods in which the kernel throttled this container (cgroup)">
      {(ratio * 100).toFixed(1)}%
    </span>
  )
}

// PressureCell: cpu / mem / io PSI "some" avg10, one decimal each, from
// the instance's own resources block (no history needed — the kernel
// already reports an instantaneous percent). The history endpoint also
// carries pressure_cpu_some / pressure_memory_some / pressure_io_some
// (RFC-0020 amendment §14, finding 5), derived from the cumulative
// *_total_us counters as a 0–1 ratio, but no chart in ConnectivityPanel.jsx
// draws them yet — the series exists on the wire for a future chart, not
// in any connectivity chart today. Note for whoever adds one: it is not
// the same number scaled, just a percent vs. a 0–1 ratio — avg10 here is
// the kernel's own smoothed average of instantaneous "some" stall percent,
// while the *_some series is this sampler's Δtotal_us / Δwall_us, a
// different (delta-based) quantity that merely shares units-adjacent
// range. cpu_full_avg10 is omitted by some kernels (RFC-0020 amendment
// S10) and is not shown here; "some" is the line that always exists.
// Three values on one line, never wrapped: wrapped, the row's height jumps
// and the column reads as two numbers.
function PressureCell({ resources }) {
  if (!resources?.pressure) return <span className="text-midnight-text-subdued">—</span>
  const p = resources.pressure
  const v = (x) => (x == null ? '—' : x.toFixed(1))
  return (
    <span
      className="whitespace-nowrap font-mono text-[11px] text-midnight-text-body"
      title="cgroup (per container) pressure stall information: cpu / memory / io, some avg10, percent of the last ten seconds"
    >
      {v(p.cpu_some_avg10)} / {v(p.memory_some_avg10)} / {v(p.io_some_avg10)}
    </span>
  )
}

// StealCell: cpu_steal_percent is HOST-WIDE (RFC-0020 I-7) — the column
// header carries the label too, because a tooltip is not a label.
function StealCell({ resources }) {
  if (resources?.cpu_steal_percent == null) return <span className="text-midnight-text-subdued">—</span>
  return (
    <span
      className="text-midnight-text-body"
      title="HOST-WIDE: the node's stolen time from /proc/stat — every member on this node reports the same number"
    >
      {resources.cpu_steal_percent.toFixed(1)}%
    </span>
  )
}

// DropsCell reads network_drops_s (rx+tx dropped packets/s) from the shared
// telemetry history poll — a RATE, so it is not on the instance block —
// per pod (RFC-0020 §15).
function DropsCell({ perSec }) {
  if (perSec == null) return <span className="text-midnight-text-subdued">—</span>
  return (
    <span className="text-midnight-text-body" title="per pod: rx + tx dropped packets, per second">
      {perSec.toFixed(1)}/s
    </span>
  )
}

// RetransCell reads tcp_retransmit_ratio (0–1, Δretrans_segs / Δout_segs)
// from the shared telemetry history poll, shown as a percent — per pod.
function RetransCell({ ratio }) {
  if (ratio == null) return <span className="text-midnight-text-subdued">—</span>
  return (
    <span className="text-midnight-text-body" title="per pod: retransmitted / sent tcp segments">
      {(ratio * 100).toFixed(1)}%
    </span>
  )
}

// QueuesCell reads tcp_send_queue_bytes / tcp_receive_queue_bytes straight
// off the instance's own `resources` block — GAUGES, not rates, so no
// history poll (same reasoning as DiskCell above) — per pod. Each side is
// dashed independently: a member can carry one without the other only if
// the socket sum itself came back partial, which should not happen, but a
// stale field is still worse than an honest dash.
function QueuesCell({ resources }) {
  if (!resources) return <span className="text-midnight-text-subdued">—</span>
  const { tcp_send_queue_bytes: send, tcp_receive_queue_bytes: recv, tcp_queues_sampled_at: sampledAt } = resources
  if (send == null && recv == null) return <span className="text-midnight-text-subdued">—</span>
  return (
    <span
      className="whitespace-nowrap text-midnight-text-body"
      title={`this member's own sockets: kernel socket buffers — bytes written but not yet acknowledged (unsent + in flight) / bytes not yet read${tcpQueuesAgeNote(sampledAt)}`}
    >
      {send != null ? fmtBytes(send) : '—'} / {recv != null ? fmtBytes(recv) : '—'}
    </span>
  )
}

// ConnsCell is the member's connection picture: its OWN established and
// CLOSE_WAIT socket counts (tcp_sockets_established_own /
// tcp_sockets_close_wait — counted from the pod's /proc/net/tcp[6] lines
// joined against the member's own /proc/self/fd, so a sidecar's sockets
// are not counted here, D-R13), as "est / close_wait" straight off the
// instance block. CLOSE_WAIT turns warning-coloured the moment it is
// non-zero: a socket the peer closed and this member did not is a
// descriptor leak in slow motion (S17), and unlike every other reading in
// this row it is not a level to judge — any is worth a look.
//
// The tooltip carries the three block readings that earn no column and no
// series of their own: tcp_current_established (the POD's count, from
// snmp's CurrEstab — wider than the own-socket count beside it, and the
// one an accept-queue burst is judged against; the kernel's CurrEstab
// INCLUDES sockets in CLOSE_WAIT, not only ESTABLISHED, so this is
// "established + close_wait", corrected 2026-09-14), tcp_sockets_orphaned
// (HOST-WIDE, not per pod, corrected 2026-09-14: only inuse and tw are
// namespace-scoped in /proc/net/sockstat) and tcp_sockets_time_wait (per
// pod, the socket table filling). This cell is their only reader in the
// console — a field on the wire with nothing reading it is the failure
// D-R7's retracted packet counts already recorded.
function ConnsCell({ resources }) {
  if (!resources) return <span className="text-midnight-text-subdued">—</span>
  const {
    tcp_sockets_established_own: own,
    tcp_sockets_close_wait: closeWait,
    tcp_current_established: podEstablished,
    tcp_sockets_orphaned: orphaned,
    tcp_sockets_time_wait: timeWait,
    tcp_queues_sampled_at: sampledAt,
  } = resources
  if (own == null && closeWait == null) return <span className="text-midnight-text-subdued">—</span>
  const dash = (v) => (v == null ? '—' : v.toLocaleString())
  return (
    <span
      className="whitespace-nowrap"
      title={`this member's own sockets: established / close_wait${tcpQueuesAgeNote(sampledAt)}. pod-wide established (incl. close_wait) ${dash(podEstablished)} · orphaned (host-wide) ${dash(orphaned)} · time_wait (pod) ${dash(timeWait)}`}
    >
      <span className="text-midnight-text-body">{dash(own)}</span>
      <span className="text-midnight-text-subdued"> / </span>
      <span className={closeWait ? 'text-midnight-warning-bright' : 'text-midnight-text-body'}>{dash(closeWait)}</span>
    </span>
  )
}

// ListenOvfCell reads tcp_listen_overflows_s (ListenDrops delta, per
// second, falling back to ListenOverflows only when ListenDrops is absent
// — corrected 2026-09-14: the kernel bumps ListenDrops every time it bumps
// ListenOverflows, so summing both double-counted every overflow) from the
// shared telemetry history poll — per pod.
function ListenOvfCell({ perSec }) {
  if (perSec == null) return <span className="text-midnight-text-subdued">—</span>
  return (
    <span className="text-midnight-text-body" title="per pod: accept-queue overflow + drop events, per second">
      {perSec.toFixed(1)}/s
    </span>
  )
}

const roleText = (r) => (r === 'PRIMARY' ? 'text-midnight-accent-bright' : 'text-midnight-text-secondary')
const liveText = (s) =>
  s === 'ACTIVE' ? 'text-midnight-success-bright' : s === 'SUSPECT' ? 'text-midnight-warning-bright' : 'text-midnight-danger-bright'

// memberSizes: the member's aggregate footprint. Prefer the UNCAPPED
// totals the member now reports (sizes_total/namespace_count) — summing
// the capped detail map undercounts as soon as a group holds more than
// the heartbeat's 64-entry list (the "totals collapsed to zero" bug).
function memberSizes(m) {
  if (m && m.sizes_total) {
    return { rows: m.sizes_total.rows || 0, bytes: m.sizes_total.total_bytes || 0, count: m.namespace_count || 0 }
  }

  const sizes = (m && m.sizes) || {}
  let rows = 0, bytes = 0, count = 0
  for (const ns in sizes) { rows += sizes[ns].rows || 0; bytes += sizes[ns].total_bytes || 0; count++ }
  return { rows, bytes, count }
}

// OVERRIDE_REASON is what the console writes into the term ledger when an
// operator overrules the promotion floor. It is free text the directory
// records verbatim (cluster/pkg/api/groups.go's handlePromote appends its
// own " (failover CAS)" mode suffix, and promoteOnce then appends
// "— FLOOR OVERRIDDEN: namespace … primary_written=… candidate_written=…"),
// so it says WHO and WHY and leaves the numbers to the tag.
const OVERRIDE_REASON = 'console override: promotion floor bypassed (RFC-0005 §14, D4-13)'

// blockOf reports the group's promotion block, or null.
//
// The server already omits `promotion_blocked` whenever the group has a
// live primary (promotionBlockedReason returns nil on the first PRIMARY
// row that is not DEAD), and the live-primary test is repeated here on the
// same rule the directory uses everywhere else — `role = 'PRIMARY' AND
// status <> 'DEAD'`, the predicate of PrimaryOf, ReapInstances' leaderless
// scan and promoteOnce's idempotency check alike. A SUSPECT primary still
// leads; only DEAD disqualifies. Repeating it costs nothing and keeps the
// console from ever offering an override on a group that has a leader
// again in the same payload.
function blockOf(view) {
  if (!view || !view.promotion_blocked) return null
  if (view.instances?.some((i) => i.role === 'PRIMARY' && i.status !== 'DEAD')) return null

  return view.promotion_blocked
}

// promoteToast names the outcome the DIRECTORY reported — never the one
// the console assumed when a dialog opened. handlePromote decides
// switchover vs failover against the group's state at the instant of the
// call (a live, reachable leader drains and hands off; anything else falls
// through to the raw CAS), and a group can gain or lose a leader while a
// confirmation is on screen, so `mode` from the response is the only
// honest source.
//
// `overrode` is the one fact the response does NOT carry: the console sent
// an override reason because the group was still floor-blocked on the
// re-read it did at confirm time, and promoteOnce tags the ledger on the
// same shortfall. A switchover answer outranks it — if the leader drained,
// nothing was lost and nothing was overridden, whatever the console
// believed a moment earlier.
function promoteToast(instanceId, res, overrode) {
  const term = res && res.term
  if (res && res.mode === 'switchover') return `switchover ✓ — ${instanceId} leads at term ${term} (leader drained, zero loss)`
  if (overrode) return `FAILOVER (floor overridden) — ${instanceId} leads at term ${term}; rows it was missing are gone, ledger tagged FLOOR OVERRIDDEN`

  return `FAILOVER — ${instanceId} leads at term ${term} (leader was unreachable; unshipped rows lost)`
}

export function GroupCard({ groupId, onToast, namespaces }) {
  const [view, setView] = useState(null)
  const [openNs, setOpenNs] = useState(false)
  // switchoverTarget: the ordinary far-behind-replica confirm (>10,000 rows
  // lag, a live primary in charge) — a small library dialog, replacing the
  // `window.confirm` this used before (mutations belong in dialogs).
  const [switchoverTarget, setSwitchoverTarget] = useState(null) // { instanceId, lag } | null
  // override: the OVERRIDE path — the group carries `promotion_blocked`
  // and has no live primary, so ANY promote here is the operator
  // overruling the floor. Separate from switchoverTarget: it is never
  // gated by lag, and it needs the block's own facts, not just a lag
  // number.
  //
  // It holds its OWN copy of the block rather than reading the polled
  // `view`, for two reasons. The facts must be the ones checked at this
  // dialog's open (a poll landing mid-read would swap the numbers under
  // the operator's eyes), and the dialog must not VANISH when the group
  // heals while it is open — `healed` is the state the operator has to be
  // told about, not an absence to render as nothing.
  //   { instanceId, block, healed, checking } | null
  const [override, setOverride] = useState(null)
  const [promoting, setPromoting] = useState(false)
  // throttled is a RATE (throttled periods / periods elapsed), which only
  // the sampler's telemetry-history series carries — see the file-top note.
  // Keyed by FULL instance id, never the display short id: two groups
  // running the same release in two k8s namespaces have members with the
  // same pod name.
  // drops/retrans/listenOvf: same shared poll, same reasoning as throttled
  // (RFC-0020 §15 amendment, 2026-09-14) — each is a rate the sampler
  // derives, keyed by FULL instance id, never the display short id.
  const latestSeries = useLatestSeries()
  const throttledByInstance = latestSeries?.cpu_throttled_ratio?.[groupId]
  const dropsByInstance = latestSeries?.network_drops_s?.[groupId]
  const retransByInstance = latestSeries?.tcp_retransmit_ratio?.[groupId]
  const listenOvfByInstance = latestSeries?.tcp_listen_overflows_s?.[groupId]

  // refresh re-reads the group view AND returns it, so a caller about to
  // mutate the group can decide on its state at THIS instant instead of on
  // whatever the last poll left in `view` (up to POLL_MS old — long enough
  // for a blocked group to heal while a dialog is open). null on failure:
  // a caller must then treat the group's state as unknown.
  const refresh = useCallback(async () => {
    try {
      const v = await api.group(groupId)
      // By name, always — the API's written_total order shuffles under load.
      v.instances = [...(v.instances || [])].sort((a, b) => a.instance_id.localeCompare(b.instance_id))
      setView(v)
      return v
    } catch { return null /* group without instances: nothing to show */ }
  }, [groupId])

  useEffect(() => {
    refresh()
    const t = setInterval(refresh, POLL_MS)
    return () => clearInterval(t)
  }, [refresh])

  // blocked decides which confirmation a "promote" click gets (see
  // requestPromote below) — computed here, ahead of the hooks that read
  // it, rather than after the early return below (`view` is null on the
  // first render), so it stays defined every render.
  const blocked = blockOf(view)

  // promote runs the actual API call for every path below and reports the
  // outcome the DIRECTORY returned. Returns whether it succeeded, so a
  // caller holding a dialog open knows whether to close it
  // (ConfirmMoveDialog's own pattern: stay open on refusal so the operator
  // can retry).
  const promote = useCallback(async (instanceId, reason, overrode) => {
    try {
      const res = await api.promote(groupId, instanceId, reason)
      onToast?.(promoteToast(instanceId, res, overrode))
      return true
    } catch (e) {
      // The directory's own words, verbatim — its 409 already reads
      // "promotion refused: …", so prefixing another refusal would say it
      // twice. Name the candidate instead; several rows have this button.
      onToast?.(`${instanceId}: ${e.message || e}`)
      return false
    } finally {
      refresh()
    }
  }, [groupId, onToast, refresh])

  // requestPromote is the "promote" button's click handler: it decides
  // which ceremony a promote of THIS instance needs, in the group's
  // CURRENT state.
  //   - floor-blocked: the reaper already refused to promote anyone here —
  //     this click is the manual OVERRIDE, for ANY replica, regardless of
  //     lag (ConfirmPromoteOverrideDialog). blockOf has already checked
  //     there is no live primary.
  //   - a far-behind candidate (>10,000 rows): the ordinary switchover
  //     drain warning (TerminalDialogConfirmation).
  //   - otherwise: today's behavior — just run it.
  //
  // The override branch opens on the polled block and then CONFIRMS it
  // against a fresh read (openOverride), because everything the dialog
  // says is about a state that can heal on its own.
  const openOverride = useCallback(async (instanceId, snapshot) => {
    setOverride({ instanceId, block: snapshot, healed: false, checking: true })
    const fresh = blockOf(await refresh())
    setOverride((cur) => {
      if (!cur || cur.instanceId !== instanceId) return cur // closed or moved on meanwhile
      return { instanceId, block: fresh || cur.block, healed: !fresh, checking: false }
    })
  }, [refresh])

  const requestPromote = useCallback((instanceId, lag) => {
    if (blocked) { openOverride(instanceId, blocked); return }
    if (lag > 10000) { setSwitchoverTarget({ instanceId, lag }); return }
    promote(instanceId, 'console switchover')
  }, [blocked, openOverride, promote])

  const confirmSwitchover = useCallback(() => {
    const target = switchoverTarget
    setSwitchoverTarget(null)
    if (target) promote(target.instanceId, 'console switchover')
  }, [switchoverTarget, promote])

  // confirmOverride sends a reason the audit trail can tell apart from an
  // ordinary switchover — RecordEvent/PromoteWithFork keep whatever string
  // this call sends verbatim (cluster/pkg/api/groups.go's handlePromote),
  // and promoteOnce appends its own `FLOOR OVERRIDDEN: …` tag when the
  // candidate really is short.
  //
  // The group is re-read FIRST. If it healed while this dialog was open,
  // nothing is sent: an override reason on an unblocked group would brand
  // an ordinary promotion a floor bypass in the ledger forever, and the
  // operator is told instead of finding out from the term history.
  const confirmOverride = useCallback(async () => {
    const target = override
    if (!target || target.checking) return

    setPromoting(true)
    const fresh = blockOf(await refresh())
    if (!fresh) {
      setPromoting(false)
      setOverride({ ...target, block: null, healed: true, checking: false })
      onToast?.(`nothing overridden — ${groupId} is no longer blocked, so ${target.instanceId} was not promoted`)
      return
    }

    const ok = await promote(target.instanceId, OVERRIDE_REASON, true)
    setPromoting(false)
    if (ok) setOverride(null)
  }, [override, refresh, promote, onToast, groupId])

  // Removing = the DELIBERATE leave: the roster row goes away and the
  // leader releases the member's WAL-retention pin. Dying alone never
  // does this (a bounced replica replays the WAL tail instead) — hence
  // the strong confirm. Live primaries are refused server-side.
  const remove = useCallback(async (instanceId) => {
    if (!window.confirm(
      `Remove ${instanceId} from the group?\nThe leader stops retaining WAL for it — if it ever returns it must re-seed from blocks.`)) return

    try {
      await api.removeInstance(groupId, instanceId)
      onToast?.(`${instanceId} removed — WAL retention released on next leader prune`)
    } catch (e) {
      onToast?.(`remove refused: ${e.message || e}`)
    }
    refresh()
  }, [groupId, onToast, refresh])

  if (!view || !view.instances || view.instances.length === 0) return null

  // The primary's sizes are the group's canonical footprint (followers
  // converge to it); fall back to the first member when leaderless.
  const primary = view.instances.find((i) => i.role === 'PRIMARY' && i.status !== 'DEAD')
  const canon = memberSizes(primary || view.instances[0])

  // Lag: rows behind the group's most-advanced member.
  const groupMax = Math.max(...view.instances.map((x) => x.written_total))
  const lagOf = (m) => Math.max(0, groupMax - m.written_total)

  return (
    <div className="border border-midnight-border">
      <div className="flex items-center justify-between bg-midnight-elevated px-3 py-1.5">
        <div className="flex min-w-0 items-baseline gap-3 font-mono text-xs">
          <span className="truncate text-midnight-text-primary">{groupId}</span>
          <span className="text-midnight-text-subdued">term {view.term}</span>
          <span className="text-midnight-text-subdued">{canon.count} namespaces · {canon.rows.toLocaleString()} rows · {fmtBytes(canon.bytes)}</span>
          {blocked && (
            <span
              className="border border-midnight-danger/50 bg-midnight-danger/10 px-1 text-[10px] text-midnight-danger-bright"
              title={`leaderless: ${blocked.best_candidate} is short on ${blocked.namespace} (primary wrote ${blocked.primary_written.toLocaleString()}, candidate has ${blocked.candidate_written.toLocaleString()}) — promotion held back until it catches up, or override with a manual promote`}
            >
              promotion blocked
            </span>
          )}
        </div>
        <TerminalButton size="small" variant="ghost" onClick={() => setOpenNs((o) => !o)}>
          {openNs ? 'hide namespaces' : 'namespaces'}
        </TerminalButton>
      </div>

      <TerminalTable
        columns={[
          { key: 'member', render: (m) => memberName(m.instance_id) },
          // actions sits SECOND, not last. TerminalTable scrolls
          // horizontally (its wrapper is overflow-auto) and this table
          // carries ~19 telemetry columns, so a trailing actions column
          // was off-screen at the node drawer's width: the most
          // consequential button in the console — the promote that
          // overrides the promotion floor on a leaderless group — could
          // only be reached by scrolling a table the operator has no
          // reason to think scrolls. Next to the member it names, it is
          // always in view at every width the console is used at.
          {
            key: 'actions', label: '',
            render: (m) => (
              <span className="inline-flex gap-1">
                {m.role === 'REPLICA' && m.status === 'ACTIVE' && (
                  <TerminalButton size="small" variant="ghost" onClick={() => requestPromote(m.instance_id, lagOf(m))}>promote</TerminalButton>
                )}
                {m.role !== 'PRIMARY' && (
                  <TerminalButton size="small" variant="ghost" onClick={() => remove(m.instance_id)}>remove</TerminalButton>
                )}
              </span>
            ),
          },
          { key: 'role', render: (m) => <span className={roleText(m.role)}>{m.role}</span> },
          { key: 'liveness', render: (m) => <span className={liveText(m.status)}>{m.status}</span> },
          { key: 'rows', label: 'rows written', align: 'right', render: (m) => Number(m.written_total).toLocaleString() },
          {
            key: 'lag', align: 'right',
            render: (m) => {
              const lag = lagOf(m)
              return <span className={lag === 0 ? 'text-midnight-success-bright' : lag < 5000 ? '' : 'text-midnight-warning-bright'}>{lag.toLocaleString()}</span>
            },
          },
          { key: 'cpu', label: 'cpu', align: 'right', render: (m) => <CPUCell resources={m.resources} /> },
          { key: 'mem', label: 'mem', align: 'right', render: (m) => <MemoryCell resources={m.resources} /> },
          { key: 'disk', label: 'disk', align: 'right', render: (m) => <DiskCell resources={m.resources} /> },
          { key: 'throttled', label: 'throttled', align: 'right', render: (m) => <ThrottledCell ratio={throttledByInstance?.[m.instance_id]} /> },
          { key: 'pressure', label: 'pressure c/m/i (cgroup)', align: 'right', render: (m) => <PressureCell resources={m.resources} /> },
          { key: 'steal', label: 'steal (host)', align: 'right', render: (m) => <StealCell resources={m.resources} /> },
          { key: 'drops', label: 'drops', align: 'right', render: (m) => <DropsCell perSec={dropsByInstance?.[m.instance_id]} /> },
          { key: 'retrans', label: 'retrans', align: 'right', render: (m) => <RetransCell ratio={retransByInstance?.[m.instance_id]} /> },
          { key: 'queues', label: 'queues (send / recv)', align: 'right', render: (m) => <QueuesCell resources={m.resources} /> },
          { key: 'listen_ovf', label: 'listen ovf', align: 'right', render: (m) => <ListenOvfCell perSec={listenOvfByInstance?.[m.instance_id]} /> },
          { key: 'conns', label: 'conns (est / cw)', align: 'right', render: (m) => <ConnsCell resources={m.resources} /> },
          { key: 'size', align: 'right', render: (m) => <span className="text-midnight-accent-bright">{fmtBytes(memberSizes(m).bytes)}</span> },
          { key: 'heartbeat', align: 'right', render: (m) => <span className="text-midnight-text-subdued">{age(m.last_heartbeat)} ago</span> },
          // Housekeeping: compaction passes, last pass age, S3 offload — from the member's own heartbeat.
          { key: 'compaction', render: (m) => {
            const c = m.maintenance?.compaction
            if (!c) return <span className="text-midnight-text-subdued">—</span>
            if (!c.scheduled) return <span className="text-midnight-text-subdued">off</span>
            const tier = m.maintenance?.tier
            return (
              <span className="inline-flex items-center gap-1.5" title={[c.interval && `every ${c.interval}`, c.last_took && `last ${c.last_took}`, tier && `s3://${tier.bucket}/${tier.prefix}`].filter(Boolean).join(' · ')}>
                <span className={c.last_error ? 'text-midnight-danger-bright' : 'text-midnight-text-body'}>{c.runs} pass{c.runs === 1 ? '' : 'es'}</span>
                <span className="text-midnight-text-subdued">{c.last_run ? age(c.last_run) + ' ago' : 'none yet'}</span>
                {c.offload_s3 && <span className="border border-midnight-info/50 bg-midnight-info/10 px-1 text-[10px] text-midnight-info-bright">S3</span>}
                {c.last_error && <span className="text-midnight-danger-bright" title={c.last_error}>error</span>}
              </span>
            )
          } },
        ]}
        rows={view.instances}
        rowKey={(m) => m.instance_id}
      />

      {openNs && primary && (
        <NamespaceBrowser rows={namespaces || sizesToRows(primary.sizes || {})} onToast={onToast} onChanged={refresh} />
      )}

      {/* Ordinary switchover: a live primary, a candidate far enough behind
          (>10,000 rows) that the drain is worth calling out. Same wording
          as the window.confirm this replaces; mutations belong in a
          dialog, not a native modal. */}
      <TerminalDialogConfirmation
        isOpen={!!switchoverTarget}
        onClose={() => setSwitchoverTarget(null)}
        title="confirm switchover"
        content={switchoverTarget &&
          `${switchoverTarget.instanceId} is ${switchoverTarget.lag.toLocaleString()} rows behind the leader. The switchover will drain that backlog first (writes pause meanwhile). Proceed?`}
        onCancel={() => setSwitchoverTarget(null)}
        onAccept={confirmSwitchover}
      />

      {/* Override path: the group is leaderless and floor-blocked — see
          requestPromote above. */}
      <ConfirmPromoteOverrideDialog
        open={!!override}
        groupId={groupId}
        instanceId={override?.instanceId}
        block={override?.block}
        healed={!!override?.healed}
        checking={!!override?.checking}
        busy={promoting}
        onClose={() => setOverride(null)}
        onConfirm={confirmOverride}
      />
    </div>
  )
}

// sizesToRows adapts a sizes MAP (heartbeat-capped) to browser rows.
export function sizesToRows(sizes) {
  return Object.entries(sizes).map(([ns, s]) => ({ namespace: ns, sized: true, ...s }))
}

// NamespaceBrowser: browse a group's namespaces — filter by name, sorted by
// footprint (largest first; unsized ones — beyond the heartbeat cap — sort
// last and show a dash). Fed the FULL listing when available.
export function NamespaceBrowser({ rows: input, onToast, onChanged }) {
  const [filter, setFilter] = useState('')

  // Cordon = write freeze (reads untouched). Delete = data on every
  // member + the pin — the strong confirm asks for the namespace name.
  const cordon = async (ns, on) => {
    try {
      await api.cordonNamespace(ns, on)
      onToast?.(`${ns} ${on ? 'cordoned (writes frozen)' : 'uncordoned'}`)
    } catch (e) { onToast?.(`cordon failed: ${e.message || e}`) }
    onChanged?.()
  }

  const destroy = async (ns) => {
    if (window.prompt(`Delete ${ns} and ALL its data on every member?\nType the namespace to confirm:`) !== ns) return
    try {
      await api.deleteNamespace(ns)
      onToast?.(`${ns} deleted and unpinned`)
    } catch (e) { onToast?.(`delete failed: ${e.message || e}`) }
    onChanged?.()
  }

  const all = input || []
  const needle = filter.trim().toLowerCase()
  const hay = (r) => [r.namespace, r.display_name, r.description, r.tenant, ...(r.tags || [])].filter(Boolean).join(' ').toLowerCase()
  const rows = all
    .filter((r) => !needle || hay(r).includes(needle))
    .sort((a, b) => (b.total_bytes || 0) - (a.total_bytes || 0))

  let totalRows = 0, totalBytes = 0
  for (const r of all) { totalRows += r.rows || 0; totalBytes += r.total_bytes || 0 }

  return (
    <div className="border-t border-midnight-border/60 px-3 py-2">
      <div className="mb-1.5 flex items-center justify-between gap-3">
        <input
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          placeholder="filter by name, tag, tenant, id…"
          className="w-56 border border-midnight-border bg-midnight-surface px-2 py-0.5 font-mono text-xs text-midnight-text-body placeholder:text-midnight-text-subdued focus:outline-none"
        />
        <span className="font-mono text-[10px] text-midnight-text-subdued">
          {rows.length}/{all.length} namespaces · {totalRows.toLocaleString()} rows · {fmtBytes(totalBytes)}
        </span>
      </div>
      <TerminalTable
        stickyHeader
        maxHeight={224}
        columns={[
          // What it is called comes first; the id stays reachable (title + copy).
          { key: 'namespace', label: 'namespace', render: (r) => (
            <span className="flex flex-col" title={r.namespace}>
              <span className={r.display_name ? 'text-midnight-text-primary' : 'text-midnight-text-secondary'}>{r.display_name || r.namespace}</span>
              {(r.display_name || r.description) && <span className="truncate text-[10px] text-midnight-text-subdued" style={{ maxWidth: '22rem' }}>{r.description || r.namespace.slice(0, 8) + '…'}</span>}
            </span>
          ) },
          { key: 'tenant', render: (r) => <span className="text-midnight-text-body">{r.tenant || <span className="text-midnight-text-subdued">—</span>}</span> },
          { key: 'tags', render: (r) => (r.tags || []).length ? <span className="flex flex-wrap gap-1">{r.tags.map((t) => <span key={t} className="border border-midnight-accent/40 bg-midnight-accent/10 px-1 text-[10px] text-midnight-accent-bright">{t}</span>)}</span> : <span className="text-midnight-text-subdued">—</span> },
          { key: 'rows', align: 'right', render: (r) => r.sized ? Number(r.rows).toLocaleString() : '—' },
          { key: 'blocks', align: 'right', render: (r) => r.sized ? fmtBytes(r.block_bytes) : '—' },
          { key: 'wal', align: 'right', render: (r) => r.sized ? fmtBytes(r.wal_bytes) : '—' },
          { key: 'total', align: 'right', render: (r) => <span className="text-midnight-accent-bright">{r.sized ? fmtBytes(r.total_bytes) : '—'}</span> },
          { key: 'avg', label: 'avg row', align: 'right', render: (r) => <span className="text-midnight-text-subdued">{r.sized ? fmtBytes(r.avg_row_bytes) : '—'}</span> },
          {
            key: 'actions', label: '', align: 'right',
            render: (r) => (
              <>
                <button onClick={() => cordon(r.namespace, true)} title="cordon (freeze writes)" className="px-1 text-[11px] text-midnight-warning-bright hover:opacity-70">🔒</button>
                <button onClick={() => cordon(r.namespace, false)} title="uncordon (thaw writes)" className="px-1 text-[11px] text-midnight-text-subdued hover:opacity-70">🔓</button>
                <button onClick={() => destroy(r.namespace)} title="delete everywhere" className="px-1 text-[11px] text-midnight-danger-bright hover:opacity-70">🗑</button>
              </>
            ),
          },
        ]}
        rows={rows}
        rowKey={(r) => r.namespace}
        empty={`no namespaces${filter ? ' match' : ' yet'}`}
      />
    </div>
  )
}

// GroupsPanel lists every registered group (node_id == group id).
export default function GroupsPanel({ nodes, onToast }) {
  if (!nodes || nodes.length === 0) return null
  return (
    <TerminalSection title="Replication groups">
      <div className="grid gap-2">
        {nodes.map((n) => <GroupCard key={n.node_id} groupId={n.node_id} onToast={onToast} />)}
      </div>
    </TerminalSection>
  )
}
