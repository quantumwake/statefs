// Graph — the identity graph (RFC-0012) on the kgraph canvas: the
// organization → members → credentials → sessions, and ownership and
// grants into namespaces. Click selects (the inspector opens), `+` seats
// or adds a credential, dragging a member onto the namespaces grants.
import { liveTeam } from '../../lib/seated'
import { lazy, Suspense, useCallback, useEffect, useMemo, useState } from 'react'
import { TerminalButton } from '@quantumwake/terminal-ux-components'
import IdentityGraph from '../../graph/IdentityGraph'
import { session } from '../../api'
import { Empty, muted } from '../../ui/bits'
import { useNamespaceMetas } from '../inspect/inspect'
import { rowOf } from '../inspect/accessPaths'
import { teamGraph } from '../../lib/accessPaths'
import { kindOf } from '../../lib/kinds'
import { LayoutPicker, TracePicker } from '../../graphkit/canvas'
import { loadPrefs, pickLayout, pickTrace, savePrefs } from '../../graphkit/layouts'

const AccessGraph = lazy(() => import('../../graph/AccessGraph'))

// TeamGraph: the identity graph centred on one team: its seats and the
// namespaces that it has grants on (RFC-0039). A card opens that seat or
// namespace in the inspector. "Show the whole graph" ends the centring.
// The Layout and Trace pickers are the Identity graph's (graphkit); the
// choice is kept per viewer, as there.
export function TeamGraph({ team, people, select, onAll }) {
  const prefsKey = `statefs-home:team-graph:${session.username() || ''}`
  const [layout, setLayout] = useState(() => pickLayout(loadPrefs(prefsKey).layout, 'layered'))
  const [trace, setTrace] = useState(() => pickTrace(loadPrefs(prefsKey).trace))
  const pickLayoutChoice = (l) => { setLayout(l); savePrefs(prefsKey, { layout: l }) }
  const pickTraceMode = (t) => { setTrace(t); savePrefs(prefsKey, { trace: t }) }
  const metas = useNamespaceMetas((team?.grants || []).map((g) => g.namespace))
  // A seat that ended opens nothing, so it is not in this picture.
  const graph = useMemo(() => teamGraph(liveTeam(team, people), {
    seatKind: (u) => people.find((m) => m.username === u)?.kind || '',
    nsName: (id) => metas[id]?.display_name || id,
    nsKind: (id) => (metas[id] ? kindOf(metas[id].scope) : ''),
  }), [team, people, metas])
  const open = (node) => {
    const row = rowOf(node)
    if (row?.namespace) select({ type: 'namespace', id: row.namespace })
    if (row?.username) { const m = people.find((x) => x.username === row.username); select(m?.id ? { type: 'member', id: m.id } : { type: 'person', id: row.username }) }
  }
  if (!team) return <Empty title="This team is gone"><TerminalButton size="small" onClick={onAll}>Show the whole graph</TerminalButton></Empty>
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex flex-none flex-wrap items-center justify-between gap-2 bg-studio-card px-6 py-3">
        <span className={muted}>Centred on the team <b className="font-semibold text-studio-text">{team.name}</b>: its members, and the namespaces that it has access to.</span>
        <TerminalButton size="small" variant="secondary" onClick={onAll}>Show the whole graph</TerminalButton>
      </div>
      <div className="flex flex-none flex-wrap items-center gap-2 border-y border-studio-line bg-studio-header px-3 py-2">
        <LayoutPicker value={layout} onChange={pickLayoutChoice} />
        <TracePicker value={trace} onChange={pickTraceMode} />
      </div>
      <div className="min-h-0 flex-1 bg-midnight-base">
        <Suspense fallback={<div className={`p-4 ${muted}`}>Drawing…</div>}><AccessGraph graph={graph} onOpen={open} layout={layout} trace={trace} /></Suspense>
      </div>
    </div>
  )
}

export default function Graph({ ctx, sel, open, setOpen }) {
  const { g, loaded, select, openDialog, credential, grant, log, focus, clearFocus, teams, people } = ctx

  // Open policy: every seat starts collapsed except yours.
  useEffect(() => {
    if (!loaded || open) return
    setOpen(new Set(g.members.filter((m) => m.username === session.username()).map((m) => m.id)))
  }, [loaded, g.members, open, setOpen])
  const toggle = useCallback((id) => setOpen((o) => {
    const n = new Set(o); n.has(id) ? n.delete(id) : n.add(id); return n
  }), [setOpen])

  // The pin: what "Find my seat", "Trace what depends on it" and a click on the canvas select.
  // It stays in the graph (it pins the trace); "open" goes to the item's row through `select`.
  const [pin, setPin] = useState(null)
  // A click on the canvas lets both go: the pin, and a selection the shell holds (the
  // organization node's panel). A select from the graph lets the pin go, so the two never mix.
  const onPin = useCallback((p) => { setPin(p); if (p === null) select(null) }, [select])
  const onSelect = useCallback((s) => { setPin(null); select(s) }, [select])

  if (!loaded) return <Empty>Loading…</Empty>
  if (focus?.graph) return <TeamGraph team={(teams || []).find((t) => t.name === focus.graph)} people={people || g.members} select={select} onAll={clearFocus} />
  return <IdentityGraph graph={g} teams={teams} selection={pin || sel} open={open || new Set()} onSelect={onSelect} onPin={onPin} onToggle={toggle} onSeat={() => openDialog('seat')} onCredential={credential} onGrant={grant} onSay={log} />
}
