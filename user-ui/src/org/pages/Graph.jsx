// Graph — the identity graph (RFC-0012) on the kgraph canvas: the
// organization → members → credentials → sessions, and ownership and
// grants into namespaces. Click selects (the inspector opens), `+` seats
// or adds a credential, dragging a member onto the namespaces grants.
import { lazy, Suspense, useCallback, useEffect, useMemo } from 'react'
import { TerminalButton } from '@quantumwake/terminal-ux-components'
import IdentityGraph from '../../graph/IdentityGraph'
import { session } from '../../api'
import { Empty, muted } from '../../ui/bits'
import { useNamespaceMetas } from '../inspect/inspect'
import { rowOf } from '../inspect/accessPaths'
import { teamGraph } from '../../lib/accessPaths'
import { kindOf } from '../../lib/kinds'

const AccessGraph = lazy(() => import('../../graph/AccessGraph'))

// TeamGraph: the identity graph centred on one team: its seats and the
// namespaces that it has grants on (RFC-0039). A card opens that seat or
// namespace in the inspector. "Show the whole graph" ends the centring.
export function TeamGraph({ team, people, select, onAll }) {
  const metas = useNamespaceMetas((team?.grants || []).map((g) => g.namespace))
  const graph = useMemo(() => teamGraph(team, {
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
        <span className={muted}>Centred on the team <b className="font-semibold text-studio-text">{team.name}</b>: its seats, and the namespaces that it has access to.</span>
        <TerminalButton size="small" variant="secondary" onClick={onAll}>Show the whole graph</TerminalButton>
      </div>
      <div className="min-h-0 flex-1 bg-midnight-base">
        <Suspense fallback={<div className={`p-4 ${muted}`}>Drawing…</div>}><AccessGraph graph={graph} onOpen={open} /></Suspense>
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

  if (!loaded) return <Empty>Loading…</Empty>
  if (focus?.graph) return <TeamGraph team={(teams || []).find((t) => t.name === focus.graph)} people={people || g.members} select={select} onAll={clearFocus} />
  return <IdentityGraph graph={g} teams={teams} selection={sel} open={open || new Set()} onSelect={select} onToggle={toggle} onSeat={() => openDialog('seat')} onCredential={credential} onGrant={grant} onSay={log} />
}
