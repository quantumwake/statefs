// Graph — the identity graph (RFC-0012) on the kgraph canvas: the
// organization → members → credentials → sessions, and ownership and
// grants into namespaces. Click selects (the inspector opens), `+` seats
// or adds a credential, dragging a member onto the namespaces grants.
import { useCallback, useEffect } from 'react'
import IdentityGraph from '../../graph/IdentityGraph'
import { session } from '../../api'
import { Empty } from '../../ui/bits'

export default function Graph({ ctx, sel, open, setOpen }) {
  const { g, loaded, select, openDialog, credential, grant, log } = ctx

  // Open policy: every seat starts collapsed except yours.
  useEffect(() => {
    if (!loaded || open) return
    setOpen(new Set(g.members.filter((m) => m.username === session.username()).map((m) => m.id)))
  }, [loaded, g.members, open, setOpen])
  const toggle = useCallback((id) => setOpen((o) => {
    const n = new Set(o); n.has(id) ? n.delete(id) : n.add(id); return n
  }), [setOpen])

  if (!loaded) return <Empty>Loading…</Empty>
  return <IdentityGraph graph={g} selection={sel} open={open || new Set()} onSelect={select} onToggle={toggle} onSeat={() => openDialog('seat')} onCredential={credential} onGrant={grant} onSay={log} />
}
