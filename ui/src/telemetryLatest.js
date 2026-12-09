import { useEffect, useState } from 'react'
import { api } from './api'

// ONE telemetry-history poll for the whole console, shared by every
// component that needs the latest value of a DERIVED series.
//
// Why this exists: most resource readings ride the group view App already
// refreshes every 2s, straight off each instance's `resources` block. Two
// do not — `io_bytes_s` and `cpu_throttled_ratio` are rates the directory's
// sampler derives from consecutive reports and never carries on an
// instance (RFC-0020 §6.2, and the amendment's §14) — so they have to come
// from the history endpoint. That endpoint answers the WHOLE cluster in
// one response, so the wrong shape is a poll per consumer: the group
// drawer alone mounts two consumers (the member table and the roll-up),
// and the groups panel mounts one GroupCard per group. This module polls
// once, at the same 2s cadence as the refresh it rides beside, and fans
// the result out to every subscriber; the interval exists only while at
// least one component is mounted.
//
// ConnectivityPanel keeps its own poll: it charts a 15m window of every
// point of eleven metrics, which is a different request, on the other side
// of the tab.
//
// RFC-0020 §15 amendment (2026-09-14) adds three more derived rates the
// GroupsPanel member table and GroupInsights roll-up need at "latest value"
// granularity: network_drops_s, tcp_retransmit_ratio and
// tcp_listen_overflows_s. Same reasoning as io_bytes_s/cpu_throttled_ratio
// above — each is a per-second rate or a Δ-based ratio the sampler derives
// from consecutive reports, never a field on the instance itself. The two
// queue-byte GAUGES (tcp_send_queue_bytes, tcp_receive_queue_bytes) are NOT
// added here: they ride directly on the instance's `resources` block (like
// disk_total_bytes), so the member table and roll-up read them off
// `m.resources` instead of this poll.

const POLL_MS = 2000

// A "latest value" needs the NEWEST point, so the window must be short and
// must not be thinned. The sink thins a window to at most `max` points on a
// stride anchored to absolute bucket time (cluster/pkg/telemetry's
// MemorySink.thin), so a 2m window capped at 5 points keeps one bucket in
// twelve — one point per ~24s, and a "latest" value up to 24s stale. A 10s
// window is ~5 buckets at the 2s sample cadence, and a cap well above that
// makes thinning short-circuit entirely, so the last point is the last tick.
const WINDOW = '10s'
const MAX_POINTS = 60

// The derived series the group views read. Adding one here costs nothing:
// the response already carries every metric.
const METRICS = ['io_bytes_s', 'cpu_throttled_ratio', 'network_drops_s', 'tcp_retransmit_ratio', 'tcp_listen_overflows_s']

let timer = null
let snapshot = null
const subscribers = new Set()

// latestByGroupAndInstance folds one history response into
// { metric: { groupId: { instanceId: value } } }, keeping only each series'
// last point. The inner key is the member's FULL instance id, which is what
// `series.id` carries — short display ids ("group-b-0") collide between two
// groups running the same release in two k8s namespaces, so every caller
// looks up by `m.instance_id` and shortens for display only.
function latestByGroupAndInstance(history) {
  const out = {}
  for (const metric of METRICS) {
    const byGroup = {}
    for (const series of history?.metrics?.[metric] || []) {
      const points = series.points || []
      const last = points[points.length - 1]
      if (!last) continue

      byGroup[series.group] = { ...(byGroup[series.group] || {}), [series.id]: last.v }
    }

    out[metric] = byGroup
  }

  return out
}

// publish replaces the module snapshot and tells every subscriber. null is
// "no answer" — never the previous answer held over, which the tiles would
// render as current (RFC-0020 I-3: absent is absent, never a stale number
// wearing a fresh face).
function publish(next) {
  snapshot = next
  for (const notify of subscribers) notify(snapshot)
}

async function load() {
  let next = null
  try {
    next = latestByGroupAndInstance(await api.telemetryHistory(WINDOW, MAX_POINTS))
  } catch {
    next = null // history unavailable — say so, rather than show the last answer as current
  }

  publish(next)
}

/**
 * useLatestSeries subscribes to the shared poll and returns
 * `{ metric: { groupId: { instanceId: value } } }`, or null until the first
 * response lands — null is "no answer yet", which every caller renders as
 * an em dash rather than as a fabricated zero (RFC-0020 I-3).
 */
export function useLatestSeries() {
  const [latest, setLatest] = useState(snapshot)

  useEffect(() => {
    subscribers.add(setLatest)
    if (timer == null) {
      load()
      timer = setInterval(load, POLL_MS)
    }

    return () => {
      subscribers.delete(setLatest)
      if (subscribers.size > 0) return

      clearInterval(timer)
      timer = null
      // Nobody is watching, so nothing is refreshing the snapshot: drop it
      // rather than hand it to the next component that mounts, which would
      // render an arbitrarily old value as this instant's reading.
      snapshot = null
    }
  }, [])

  return latest
}
