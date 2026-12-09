import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useAppShell } from '@quantumwake/terminal-ux-components'
import { KGraphCanvas, Handle, LabeledEdge, CollapsibleGroupNode, layoutBands, usePersistedPositions, nodeRects, useKGraph } from '@quantumwake/kgraph'
import { Building2, User, Cog, Bot, KeyRound, Fingerprint, Lock, Radio, Plus, ChevronRight, ChevronDown, Layers, Maximize2, LocateFixed, Undo2 } from 'lucide-react'
import { grantedTotal, holdsAnything, ownershipWords } from './ownership'
import { personName, personParts } from '../lib/people'
import { canvasTheme, miniMapTheme, dotColor } from './canvasTheme'
import { copyText, only, tidy, useEdgeOverrides, viewOnly } from './canvasMenu'

// The identity graph (RFC-0012): the tenant console's canvas. Layered
// left → right the way the model reads —
//
//   TENANT → ┌ PEOPLE ───┐ → CREDENTIALS      MEMBER → [sessions · N]
//            │ SERVICES  │
//            └ AGENTS ───┘ ─ owns a · granted b ─→ [namespaces · N]
//
// Members sit in three BANDS by kind — people · services · agents — so
// kinds never interleave; admins are marked, not moved. Each band is a
// kgraph CollapsibleGroupNode: collapse it and the band becomes one chip
// carrying the kinds' aggregate ("owns 40 · granted 3"); the tenant node
// carries the same three toggles. Each member collapses too: closed, it is
// one chip (name · kind · owns/granted) with its one edge into the
// namespaces node; open, its credentials and sessions unfold to the right.
// Default: every member closed except your own seat.
//
// Nodes are DRAGGABLE; positions persist per tenant in localStorage
// (kgraph usePersistedPositions — a per-viewer convenience), a member
// carries its open children along, and "reset layout" returns to the
// computed one. Grant/owner edges ROUTE around collapsed chips (kgraph
// LabeledEdge route:'auto'); when no clear path exists the edge dims and
// its label shows only on hover.
//
// Namespaces and sessions are COUNTS on the canvas — a tenant may hold
// millions of either — and lists behind a click (searched and paged by
// the server, ≤ 1k per page). Members and credentials stay as nodes:
// they are bounded by seats and keys.
//
// READABILITY at scale (RFC-0012 §3): a tenant with dozens of members and
// keys is DENSE, and the canvas changes gear — one member open at a time,
// selecting a member FOCUSES it (the rest dims, the viewport frames its
// band), grant labels on hover only.
//
// The canvas is @quantumwake/kgraph; the entity nodes are statefs domain
// code (RFC-0012 §5). Nodes stay small — the INSPECTOR carries the detail
// — and every gesture routes back through `handlers`:
//   click        → onSelect({type, id})
//   chevron      → onToggle(memberId)        expand / collapse a member
//   band chevron → (local) collapse / expand a kind
//   `+` tenant   → onSeat()                  seat a member
//   `+` member   → onCredential(member)      key · public key · enrollment
//   drag a member's right handle onto a namespace → onGrant(member, namespace)
//   click a member's edge into namespaces → onSelect({type: 'member', id})
//                (the inspector's Owns / Granted lists; same words as the label)

// Edges attach with kgraph's AUTO anchors (defaultEdgeOptions.anchor):
// every node carries a handle on each side and each edge picks the pair
// that faces along it — so a credential or sessions node dragged to the
// left of its member is still joined side to side (see FIXED for the
// edges that keep their named handles). The left-in / right-out pair stays
// visible (the right one is the grant drag origin); the other sides are
// there for the anchor choice only. OUT / IN are what an edge names for
// the "fixed handles" choice in its context menu.
const OUT = 'source-3'
const IN = 'target-2'
const SIDES = [['top', '1'], ['left', '2'], ['right', '3'], ['bottom', '4']]
// Hidden sides are measured for the anchor choice but never grabbed.
const HIDDEN = { opacity: 0, pointerEvents: 'none' }

// Ports: a node's handles — `source` / `target` say which kinds it has.
function Ports({ source = false, target = false }) {
  return SIDES.map(([position, n]) => (
    <Fragment key={position}>
      {target && <Handle id={`target-${n}`} type="target" position={position} style={`target-${n}` === IN ? undefined : HIDDEN} />}
      {source && <Handle id={`source-${n}`} type="source" position={position} style={`source-${n}` === OUT ? undefined : HIDDEN} />}
    </Fragment>
  ))
}

// Layout constants — one place so the column math stays honest.
const W = 220
const H = 52
const HT = 68 // the tenant node: one more row for the band toggles
const GAP = 12
const COL = 300
const BAND_HEADER = 24
const BAND_INSET = 8

// Beyond these the canvas is DENSE (see the header): focus, one-at-a-time,
// labels on hover. Exported so the shell's open/close policy agrees.
export const DENSE_MEMBERS = 8
export const DENSE_CREDENTIALS = 24
export const isDense = (g) => (g?.members?.length || 0) > DENSE_MEMBERS || (g?.authenticators?.length || 0) > DENSE_CREDENTIALS

const col = (i) => i * COL

// The bands, in reading order. A member of an unknown kind joins people.
const KINDS = ['person', 'service', 'agent']
const KIND_LABEL = { person: 'people', service: 'services', agent: 'agents' }
const kindOf = (m) => (KINDS.includes(m.kind) ? m.kind : 'person')

// ── nodes ───────────────────────────────────────────────────────────────

// NODE_GROUND: a node's body, the surface step of the theme in use (a
// fixed dark grey here drew black nodes on the light themes).
const NODE_GROUND = 'var(--m-surface, #1a1a1d)'

// Shell: the frame every entity node shares — a tinted band, a small
// uppercase kind label, and the body. `selected` lifts the border; `dim`
// fades a node outside the current focus. A drag is not a click: the
// shell remembers where the mouse went down and ignores a click that
// travelled.
function Shell({ tint, selected, dim, onClick, title, children, style, height = H, ...rest }) {
  const down = useRef(null)
  return (
    <div title={title} {...rest}
      onMouseDown={(e) => { down.current = [e.clientX, e.clientY] }}
      onClick={(e) => { const d = down.current; if (d && Math.hypot(e.clientX - d[0], e.clientY - d[1]) > 4) return; onClick?.(e) }}
      className={`cursor-pointer border px-2.5 py-1.5 transition-all ${selected ? 'border-midnight-accent-bright shadow-lg' : 'border-midnight-border hover:border-midnight-text-subdued'}`}
      style={{ width: W, height, background: `linear-gradient(to right, ${tint}22, ${NODE_GROUND} 55%)`, opacity: dim ? 0.4 : 1, ...style }}>
      {children}
    </div>
  )
}

const Kind = ({ icon, children, color }) => (
  <div className="flex items-center gap-1 text-[9px] uppercase tracking-widest" style={{ color }}>{icon}{children}</div>
)

const MEMBER_TINT = { person: '#34d399', service: '#22d3ee', agent: '#f472b6' }
const MEMBER_ICON = { person: <User size={10} />, service: <Cog size={10} />, agent: <Bot size={10} /> }

// TenantNode: the root, with one toggle per band so a whole kind folds
// away from here as well as from the band's own header.
function TenantNode({ data }) {
  return (
    <Shell tint="#8b5cf6" selected={data.selected} onClick={() => data.onSelect({ type: 'tenant' })} title={data.slug} height={HT}
      style={{ borderStyle: 'dashed' }}>
      <div className="flex items-start justify-between">
        <div className="min-w-0">
          <Kind icon={<Building2 size={10} />} color="#a78bfa">organization</Kind>
          <div className="truncate font-mono text-xs text-midnight-text-primary">{data.slug}</div>
          <div className="text-[10px] text-midnight-text-subdued">{data.members} member{data.members === 1 ? '' : 's'} · {data.namespaces.toLocaleString()} ns</div>
        </div>
        {data.admin && <button title="seat a member" onClick={(e) => { e.stopPropagation(); data.onSeat() }} className="text-midnight-text-muted hover:text-midnight-accent-bright"><Plus size={13} /></button>}
      </div>
      <div className="mt-0.5 flex gap-1.5 text-[9px]">
        {data.bands.map((b) => (
          <button key={b.kind} title={`${b.open ? 'collapse' : 'expand'} ${KIND_LABEL[b.kind]}`} onMouseDown={(e) => e.stopPropagation()} onClick={(e) => { e.stopPropagation(); b.onToggle() }}
            className="flex items-center gap-0.5 font-mono hover:opacity-80" style={{ color: MEMBER_TINT[b.kind], opacity: b.open ? 1 : 0.6 }}>
            {b.open ? <ChevronDown size={9} /> : <ChevronRight size={9} />}{KIND_LABEL[b.kind]} {b.count}
          </button>
        ))}
      </div>
      <Ports source />
    </Shell>
  )
}

// MemberNode: a seat on the canvas, named by the console's one rule
// (lib/people personName: full name, else email, else username), with the
// username muted (monospace) on the counts line when the name is not it;
// the node keeps its fixed height H.
function MemberNode({ data }) {
  const tint = MEMBER_TINT[data.kind] || MEMBER_TINT.person
  const who = personParts(data)
  const parts = [`${data.creds} cred${data.creds === 1 ? '' : 's'}`, `${data.live} live`]
  if (data.owns) parts.push(`owns ${data.owns}`)
  if (data.granted) parts.push(`granted ${data.granted}`)
  return (
    <Shell tint={tint} selected={data.selected} dim={data.dim} onClick={() => data.onSelect({ type: 'member', id: data.id })} title={[who.name, who.email, who.username, data.kind].filter(Boolean).join(' · ')}>
      <Ports source target />
      <div className="flex items-start justify-between">
        <div className="min-w-0">
          <Kind icon={MEMBER_ICON[data.kind] || MEMBER_ICON.person} color={tint}>{data.kind}{data.is_admin ? ' · admin' : ''}</Kind>
          <div className="truncate text-xs font-semibold text-midnight-text-primary">{who.name}{data.self && <span className="font-normal text-midnight-text-subdued"> (you)</span>}</div>
          <div className="truncate text-[10px] text-midnight-text-subdued">{who.username && <span className="font-mono">{who.username} · </span>}{parts.join(' · ')}</div>
        </div>
        <div className="flex flex-col items-end gap-0.5">
          {data.canAct && <button title="add a credential" onMouseDown={(e) => e.stopPropagation()} onClick={(e) => { e.stopPropagation(); data.onCredential(data.id) }} className="text-midnight-text-muted hover:text-midnight-accent-bright"><Plus size={13} /></button>}
          {data.creds > 0 && <button title={data.open ? 'collapse' : 'expand'} onMouseDown={(e) => e.stopPropagation()} onClick={(e) => { e.stopPropagation(); data.onToggle(data.id) }} className="text-midnight-text-muted hover:text-midnight-text-primary">{data.open ? <ChevronDown size={13} /> : <ChevronRight size={13} />}</button>}
        </div>
      </div>
    </Shell>
  )
}

const CRED_ICON = { password: <Lock size={10} />, api_key: <KeyRound size={10} />, public_key: <Fingerprint size={10} /> }

function CredentialNode({ data }) {
  const expired = data.expires_at && new Date(data.expires_at) < new Date()
  const tint = expired ? '#f87171' : '#fbbf24'
  return (
    <Shell tint={tint} selected={data.selected} dim={data.dim} onClick={() => data.onSelect({ type: 'credential', id: data.id })} title={data.label}>
      <Ports source target />
      <Kind icon={CRED_ICON[data.kind]} color={tint}>{data.kind.replace('_', ' ')}{expired ? ' · expired' : ''}</Kind>
      <div className="truncate font-mono text-xs text-midnight-text-primary">{data.label || '—'}{data.key_prefix && <span className="text-midnight-text-subdued"> · {data.key_prefix}…</span>}</div>
      <div className="text-[10px] text-midnight-text-subdued">{data.kind === 'password' ? 'full' : (data.caps || []).join(' · ') || '—'}</div>
    </Shell>
  )
}

// SessionsNode: one per member — the count of live tokens; click pages
// through them in the inspector.
function SessionsNode({ data }) {
  return (
    <Shell tint="#60a5fa" selected={data.selected} dim={data.dim} onClick={() => data.onSelect({ type: 'sessions', id: data.memberId })} title={`${data.count} live session(s) — click to list`}>
      <Ports target />
      <Kind icon={<Radio size={10} />} color="#60a5fa">sessions</Kind>
      <div className="font-mono text-xs text-midnight-text-primary">{data.count} live</div>
      <div className="text-[10px] text-midnight-text-subdued">click to list</div>
    </Shell>
  )
}

// NamespacesNode: one per tenant — the count; click opens the searchable,
// paged list. The whole node is a DROP TARGET: kgraph resolves a drop with
// closest('[data-handleid]'), so a member dragged onto it becomes a grant
// (the dialog then asks which namespace).
function NamespacesNode({ id, data }) {
  return (
    <Shell tint="#a78bfa" selected={data.selected} onClick={() => data.onSelect({ type: 'namespaces' })} title="the organization's namespaces — click to search and list; drop a member here to grant"
      data-handleid={IN} data-nodeid={id} data-handletype="target" style={{ borderStyle: 'dashed' }}>
      <Ports target />
      <Kind icon={<Layers size={10} />} color="#a78bfa">namespaces</Kind>
      <div className="font-mono text-xs text-midnight-text-primary">{data.count.toLocaleString()}</div>
      <div className="text-[10px] text-midnight-text-subdued">click to search · drop a member to grant</div>
    </Shell>
  )
}

// ── edges ───────────────────────────────────────────────────────────────

// Edge styles by relation, expressed as kgraph LabeledEdge data. A
// member's (or a folded band's) edge into the namespaces node carries the
// ownership words ("owns 2 · granted 1 (1 read)") and is clickable — it
// selects the member, whose inspector lists what those words count; the
// tenant's own edge is dashed; sessions flow. Grant and owner edges route
// around nodes.
const EDGE = {
  seat: { stroke: '#8b5cf6', width: 1.4 },
  cred: { stroke: '#fbbf24', width: 1.2 },
  session: { stroke: '#60a5fa', width: 1.2, className: 'edge-flow' },
  grant: { stroke: '#34d399', width: 1.6, route: 'auto' },
  owns: { stroke: '#a78bfa', width: 1.2, dash: '5 4', route: 'auto' },
}

// Edges that keep their named handles over the canvas's auto anchors: the
// routed ones (routeEdge plans its channel from the side it leaves by, and
// an auto bottom exit threads between the members) and the tenant's seat
// edges into the band frames (auto took the tenant's top and bottom and
// drew wide arcs). The viewer can still switch any edge from its menu.
const FIXED = new Set(['seat', 'grant', 'owns'])

const nodeTypes = { tenant: TenantNode, group: CollapsibleGroupNode, member: MemberNode, credential: CredentialNode, sessions: SessionsNode, namespaces: NamespacesNode }
const edgeTypes = { default: LabeledEdge }

// ── layout ──────────────────────────────────────────────────────────────

const row = (i) => i * (H + GAP)
const isSel = (sel, type, id) => !!sel && sel.type === type && (id === undefined || sel.id === id)

// orderMembers: you first, then admins, then by name — within a band, so
// the eye finds itself and the seats that matter first.
export function orderMembers(members, viewer) {
  const rank = (m) => (m.username === viewer?.username ? 0 : m.is_admin ? 1 : 2)
  return [...members].sort((a, b) => rank(a) - rank(b) || a.username.localeCompare(b.username))
}

// focusOf: the member a selection belongs to — the member itself, or the
// owner of a selected credential / sessions node.
export function focusOf(sel, g) {
  if (!sel) return null
  if (sel.type === 'member' || sel.type === 'sessions') return sel.id
  if (sel.type !== 'credential') return null

  const a = (g.authenticators || []).find((x) => x.id === sel.id)
  const m = a && (g.members || []).find((x) => x.identity_id === a.identity_id)
  return m ? m.id : null
}

// parentOf: who a node moves with — a credential or sessions node with its
// member, a member with its band. Ids encode the relation so no lookup is
// needed: 'a:<credId>|m:<memberId>', 's:<memberId>', 'm:<memberId>|g:<kind>'.
export const parentOf = (id) => {
  const at = id.indexOf('|')
  if (at >= 0) return id.slice(at + 1)
  if (id.startsWith('s:')) return 'm:' + id.slice(2)
  return undefined
}
const memberNodeId = (m) => `m:${m.id}|g:${kindOf(m)}`
const credNodeId = (a, m) => `a:${a.id}|${memberNodeId(m)}`

// build lays the graph out: the tenant at column 0; the three kind bands
// at column 1 (kgraph layoutBands), each member's item tall enough for its
// open credentials; credentials at column 2, a sessions node at column 3;
// the namespaces node beneath the credential column, joined by one
// ownership edge per member (or per folded band). Returns the nodes, the
// edges, and the ids the viewport frames for the focused member.
function build(g, sel, open, folded, handlers, dense) {
  const nodes = []
  const edges = []
  const viewer = g.viewer || {}
  const members = orderMembers(g.members || [], viewer)
  const creds = g.authenticators || []
  const owned = g.owned_counts || {}
  const granted = g.granted_counts || {}
  const live = g.session_counts || {}
  // focus dims everything outside one member; frame is what the camera
  // holds — the focused member, or, with nothing selected in a dense
  // tenant, your own seat (a readable starting point; "fit" shows all).
  const focus = dense ? focusOf(sel, g) : null
  const self = members.find((m) => m.username === viewer.username)
  const frame = focus || (dense && !sel && self ? self.id : null)
  const focusMember = frame && members.find((m) => m.id === frame)
  const band = focusMember && !folded.has(kindOf(focusMember)) ? ['t', memberNodeId(focusMember)] : null
  const dimOf = (memberId) => !!focus && memberId !== focus
  const labelMode = dense ? 'hover' : 'always'
  const credsOf = (m) => creds.filter((a) => a.identity_id === m.identity_id)
  const edge = (id, source, target, rel, extra = {}) =>
    edges.push({ id, type: 'default', source, target, sourceHandle: OUT, targetHandle: IN, ...(FIXED.has(rel) ? { anchor: 'fixed' } : {}), data: { ...EDGE[rel], labelMode, ...extra } })

  // ── the bands: one per kind, a member's item as tall as its open credentials
  const byKind = Object.fromEntries(KINDS.map((k) => [k, members.filter((m) => kindOf(m) === k)]))
  const itemHeight = (m) => (open.has(m.id) ? Math.max(row(1), row(credsOf(m).length)) - GAP : H)
  const layout = layoutBands({
    bands: KINDS.map((k) => ({ key: k, label: KIND_LABEL[k], collapsed: folded.has(k), items: byKind[k].map((m) => ({ id: m.id, height: itemHeight(m) })) })),
    x: col(1), width: W, gap: GAP, bandGap: 20, headerHeight: BAND_HEADER, inset: BAND_INSET,
  })
  const sum = (ms) => ms.reduce((acc, m) => {
    acc.owns += owned[m.id] || 0
    acc.read += granted[m.id]?.read || 0
    acc.write += granted[m.id]?.write || 0
    return acc
  }, { owns: 0, read: 0, write: 0 })

  for (const b of layout.bands) {
    const ms = byKind[b.key]
    const total = sum(ms)
    const words = holdsAnything(total.owns, total) ? ownershipWords(total.owns, total) : ''
    nodes.push({ id: 'g:' + b.key, type: 'group', position: { x: b.x, y: b.y }, width: layout.width, height: b.height,
      data: {
        label: b.label, count: b.count, subtitle: b.collapsed ? words : '', open: !b.collapsed, tint: MEMBER_TINT[b.key],
        width: layout.width, height: b.height, headerHeight: BAND_HEADER,
        onToggle: () => handlers.onFold(b.key), onClick: () => handlers.onFold(b.key),
      } })
    edge('e:g:' + b.key, 't', 'g:' + b.key, 'seat', { dim: !!focus && focusMember && kindOf(focusMember) !== b.key })
    if (b.collapsed && words) {
      edge('e:gn:' + b.key, 'g:' + b.key, 'n:all', 'grant', { lane: -1 - KINDS.indexOf(b.key), label: words, dim: !!focus, onClick: (e) => { e.stopPropagation(); handlers.onFold(b.key) } })
    }
  }

  // ── members · credentials · a sessions node per member (folded bands emit nothing)
  for (const m of members) {
    const at = layout.positions[m.id]
    if (!at) continue

    const mid = memberNodeId(m)
    const mc = credsOf(m)
    const expanded = open.has(m.id)
    const dim = dimOf(m.id)
    const height = itemHeight(m)
    const my = at.y + (height - H) / 2
    if (expanded) {
      let cy = at.y
      for (const a of mc) {
        const aid = credNodeId(a, m)
        nodes.push({ id: aid, type: 'credential', position: { x: col(2), y: cy }, width: W, height: H,
          data: { ...a, dim, selected: isSel(sel, 'credential', a.id), onSelect: handlers.onSelect } })
        edge('e:' + aid, mid, aid, 'cred', { dim })
        if (band && m.id === frame) band.push(aid)
        cy += row(1)
      }
    }

    nodes.push({ id: mid, type: 'member', position: { x: at.x, y: my }, width: W, height: H,
      data: {
        ...m, self: m.username === viewer.username, creds: mc.length, live: live[m.id] || 0, open: expanded, dim,
        owns: owned[m.id] || 0, granted: grantedTotal(granted[m.id]),
        canAct: viewer.is_admin || m.username === viewer.username,
        selected: isSel(sel, 'member', m.id), onSelect: handlers.onSelect, onToggle: handlers.onToggle, onCredential: handlers.onCredential,
      } })

    if (expanded && live[m.id] > 0) {
      nodes.push({ id: 's:' + m.id, type: 'sessions', position: { x: col(3), y: my }, width: W, height: H,
        data: { memberId: m.id, count: live[m.id], dim, selected: isSel(sel, 'sessions', m.id), onSelect: handlers.onSelect } })
      edge('e:s:' + m.id, mid, 's:' + m.id, 'session', { dim })
      if (band && m.id === frame) band.push('s:' + m.id)
    }
  }

  const blockH = Math.max(layout.height, HT)
  nodes.unshift({ id: 't', type: 'tenant', position: { x: col(0), y: (blockH - HT) / 2 }, width: W, height: HT,
    data: {
      slug: g.tenant?.slug || '', members: members.length, namespaces: g.namespace_count || 0, admin: !!viewer.is_admin,
      bands: KINDS.filter((k) => byKind[k].length).map((k) => ({ kind: k, count: byKind[k].length, open: !folded.has(k), onToggle: () => handlers.onFold(k) })),
      selected: isSel(sel, 'tenant'), onSelect: handlers.onSelect, onSeat: handlers.onSeat,
    } })

  // ── the namespaces node, beneath the credential column; one labelled
  // edge per member that owns or is granted anything, in the inspector's
  // words: "owns 2 · granted 1 (1 read)". Clicking it selects the member.
  const nsY = blockH + H + 2 * GAP
  nodes.push({ id: 'n:all', type: 'namespaces', position: { x: col(2), y: nsY }, width: W, height: H,
    data: { count: g.namespace_count || 0, selected: isSel(sel, 'namespaces'), onSelect: handlers.onSelect } })
  edge('e:t:ns', 't', 'n:all', 'owns', { dim: !!focus })
  let lane = 0
  for (const m of members) {
    if (!layout.positions[m.id] || !holdsAnything(owned[m.id], granted[m.id])) continue

    edge('e:g:' + m.id, memberNodeId(m), 'n:all', 'grant', {
      lane: lane++, label: ownershipWords(owned[m.id], granted[m.id]), dim: dimOf(m.id), selected: isSel(sel, 'member', m.id),
      onClick: (e) => { e.stopPropagation(); handlers.onSelect({ type: 'member', id: m.id }) },
    })
  }

  return { nodes, edges, band }
}

// withObstacles: every routed edge learns the rects of the nodes it must
// not cross — all of them but its own two ends and the open band frames
// (containers, not obstacles).
function withObstacles(nodes, edges) {
  const solid = nodes.filter((n) => n.type !== 'group' || n.data.open === false)
  return edges.map((e) => (e.data.route === 'auto' ? { ...e, data: { ...e.data, obstacles: nodeRects(solid, [e.source, e.target]) } } : e))
}

// ── viewport ────────────────────────────────────────────────────────────

// Viewport frames the graph: the whole of it (zoom ≤ 1 so a small tenant
// is not blown up), or the focused band. Re-fits only when `fitKey`
// changes — the 30s graph refresh and a drag must not move the camera.
function Viewport({ fitKey, band }) {
  const { fitView } = useKGraph()
  const ref = useRef(fitView)
  ref.current = fitView
  useEffect(() => {
    const t = setTimeout(() => ref.current(band ? { nodes: band, maxZoom: 1, padding: 0.15 } : { maxZoom: 1 }), 60)
    return () => clearTimeout(t)
  }, [fitKey]) // eslint-disable-line react-hooks/exhaustive-deps
  return null
}

// Controls: fit everything, jump to your own seat, undo every drag.
function Controls({ selfId, onSelect, dirty, onRelayout }) {
  const { fitView } = useKGraph()
  const btn = 'flex h-6 w-6 items-center justify-center border border-midnight-border bg-midnight-surface text-midnight-text-subdued hover:border-midnight-accent hover:text-midnight-accent-bright'
  // The overlay sits on the pane: its mousedown must not start a pan.
  return (
    <div className="absolute right-3 top-3 z-20 flex gap-1" onMouseDown={(e) => e.stopPropagation()}>
      {dirty && <button title="auto-layout — forget where you dragged things" className={btn} onClick={onRelayout}><Undo2 size={12} /></button>}
      <button title="fit the whole graph" className={btn} onClick={() => { onSelect(null); fitView({ maxZoom: 1 }) }}><Maximize2 size={12} /></button>
      {selfId && <button title="find my seat" className={btn} onClick={() => onSelect({ type: 'member', id: selfId })}><LocateFixed size={12} /></button>}
    </div>
  )
}

// ── context menu ────────────────────────────────────────────────────────

// menuFor builds the right-click menu (kgraph `contextMenu`) from the
// console's own gestures: every item OPENS something — the inspector, a
// dialog — or copies an id; nothing on the canvas mutates. The library's
// view items (focus · zoom · edge path / anchors / pivots) are kept; its
// generic organize is not offered, because the bands are containers its
// layered layout cannot see — "Auto-layout" re-runs the band layout
// (kgraph layoutBands) instead, the way the Diagram Studio swaps in its
// subgraph-aware layout.
function menuFor(target, defaults, ctx) {
  const { graph, handlers, onGrant, say, relayout, fitAll, selfId, folded } = ctx
  const viewer = graph?.viewer || {}
  const focus = only(defaults, ['Focus'])

  if (target.kind === 'pane') {
    return tidy([
      { label: 'Auto-layout', icon: '⇶', onSelect: relayout },
      { label: 'Fit view', icon: '⤢', onSelect: fitAll },
      ...only(defaults, ['Zoom in', 'Zoom out']),
      { type: 'separator' },
      ...(selfId ? [{ label: 'Find my seat', icon: '◎', onSelect: () => handlers.onSelect({ type: 'member', id: selfId }) }] : []),
      ...(viewer.is_admin ? [{ label: 'Seat a member…', icon: '+', onSelect: handlers.onSeat }] : []),
      { label: 'Browse namespaces', onSelect: () => handlers.onSelect({ type: 'namespaces' }) },
    ])
  }

  if (target.kind === 'edge') {
    const { edge } = target
    const own = edge.id.startsWith('e:g:') && edge.target === 'n:all' ? edge.id.slice(4) : null
    const member = own && (graph?.members || []).find((m) => m.id === own)
    return tidy([
      ...(member ? [{ label: `Show what ${personName(member)} owns · is granted`, onSelect: () => handlers.onSelect({ type: 'member', id: member.id }) }, { type: 'separator' }] : []),
      ...viewOnly(defaults),
    ])
  }

  const { node } = target
  const d = node.data
  switch (node.type) {
    case 'tenant':
      return tidy([
        { label: 'Open organization', onSelect: () => handlers.onSelect({ type: 'tenant' }) },
        ...(d.admin ? [{ label: 'Seat a member…', icon: '+', onSelect: handlers.onSeat }] : []),
        { label: 'Browse namespaces', onSelect: () => handlers.onSelect({ type: 'namespaces' }) },
        { label: 'Copy organization short name', onSelect: () => copyText(d.slug, 'organization short name', say) },
        { type: 'separator' }, ...focus,
      ])
    case 'group':
      return tidy([
        { label: `${folded.has(node.id.slice(2)) ? 'Expand' : 'Collapse'} ${d.label}`, onSelect: d.onToggle },
        { type: 'separator' }, ...focus,
      ])
    case 'member':
      return tidy([
        { label: `Open ${personName(d)}`, onSelect: () => handlers.onSelect({ type: 'member', id: d.id }) },
        ...(d.creds > 0 ? [{ label: d.open ? 'Hide credentials' : 'Show credentials', onSelect: () => handlers.onToggle(d.id) }] : []),
        { type: 'separator' },
        { label: 'Grant a namespace…', onSelect: () => onGrant(d.id) },
        ...(d.canAct ? [{ label: 'Add a credential…', icon: '+', onSelect: () => handlers.onCredential(d.id) }] : []),
        { type: 'separator' },
        { label: 'Copy identity id', onSelect: () => copyText(d.identity_id, 'identity id', say) },
        { label: 'Copy username', onSelect: () => copyText(d.username, 'username', say) },
        { type: 'separator' }, ...focus,
      ])
    case 'credential':
      return tidy([
        { label: 'Open credential', onSelect: () => handlers.onSelect({ type: 'credential', id: d.id }) },
        { label: 'Copy credential id', onSelect: () => copyText(d.id, 'credential id', say) },
        ...(d.key_prefix ? [{ label: 'Copy key prefix', onSelect: () => copyText(d.key_prefix, 'key prefix', say) }] : []),
        { type: 'separator' }, ...focus,
      ])
    case 'sessions':
      return tidy([
        { label: 'List live sessions', onSelect: () => handlers.onSelect({ type: 'sessions', id: d.memberId }) },
        { type: 'separator' }, ...focus,
      ])
    case 'namespaces':
      return tidy([
        { label: 'Search namespaces', onSelect: () => handlers.onSelect({ type: 'namespaces' }) },
        { type: 'separator' }, ...focus,
      ])
    default:
      return viewOnly(defaults)
  }
}

// The minimap colours a node by what it is, in the canvas's own tints.
const miniMapNode = (n) => {
  if (n.type === 'member') return MEMBER_TINT[n.data.kind] || MEMBER_TINT.person
  if (n.type === 'credential') return '#fbbf24'
  if (n.type === 'sessions') return '#60a5fa'
  if (n.type === 'group') return '#28282e'
  return '#a78bfa'
}
const miniMap = miniMapTheme(miniMapNode)

// Every edge picks its best-facing handles (see Ports).
const defaultEdgeOptions = { anchor: 'auto' }

export default function IdentityGraph({ graph, selection, open, onSelect, onToggle, onSeat, onCredential, onGrant, onSay }) {
  // folded: the kinds whose band is collapsed to a chip (local to the canvas).
  const [folded, setFolded] = useState(() => new Set())
  const onFold = (k) => setFolded((f) => { const n = new Set(f); n.has(k) ? n.delete(k) : n.add(k); return n })
  const handlers = useMemo(() => ({ onSelect, onToggle, onSeat, onCredential, onFold }), [onSelect, onToggle, onSeat, onCredential]) // eslint-disable-line react-hooks/exhaustive-deps
  const dense = isDense(graph)
  const positions = usePersistedPositions(graph?.tenant?.slug ? 'statefs:' + graph.tenant.slug : null, parentOf)
  const edgeView = useEdgeOverrides()
  const { nodes, edges, band } = useMemo(() => {
    const built = build(graph || {}, selection, open, folded, handlers, dense)
    const placed = positions.apply(built.nodes)
    return { nodes: placed, edges: edgeView.apply(withObstacles(placed, built.edges)), band: built.band }
  }, [graph, selection, open, folded, handlers, dense, positions, edgeView])
  const self = (graph?.members || []).find((m) => m.username === graph?.viewer?.username)
  // fitTick: a menu's "fit" / "auto-layout" asks the Viewport to frame again.
  const [fitTick, setFitTick] = useState(0)
  // The camera moves when the focus, the open set or the folded bands
  // change — not on refresh, not on a drag.
  const fitKey = (band ? band.join(',') : 'all') + '|' + [...open].join(',') + '|' + [...folded].join(',') + '|' + (graph?.members?.length || 0) + '|' + fitTick

  // relayout: forget the viewer's drags and edge choices — the computed
  // band layout again — and frame it.
  const relayout = useCallback(() => { positions.reset(); edgeView.reset(); setFitTick((t) => t + 1) }, [positions, edgeView])
  const fitAll = useCallback(() => { onSelect(null); setFitTick((t) => t + 1) }, [onSelect])
  const menu = useCallback((target, defaults) => menuFor(target, defaults, {
    graph, handlers, onGrant, say: onSay, relayout, fitAll, selfId: self?.id, folded,
  }), [graph, handlers, onGrant, onSay, relayout, fitAll, self?.id, folded])

  // A drag from a member's right handle dropped on a namespace = a grant.
  const connect = (c) => {
    if (!c.source.startsWith('m:') || c.target !== 'n:all') return

    onGrant(c.source.slice(2, c.source.indexOf('|')))
  }

  // A phone has no room for the overview: it would cover half the canvas.
  const narrow = !!useAppShell()?.narrow

  return (
    <div className="relative h-full w-full bg-midnight-base">
      <KGraphCanvas
        nodes={nodes} edges={edges} nodeTypes={nodeTypes} edgeTypes={edgeTypes}
        onNodesChange={positions.onNodesChange} onEdgesChange={edgeView.onEdgesChange}
        nodesDraggable nodesConnectable elementsSelectable={false} waypointsEditable={false}
        defaultEdgeOptions={defaultEdgeOptions} contextMenu={menu}
        onConnect={connect} onPaneClick={() => onSelect(null)}
        theme={canvasTheme} showMiniMap={!narrow} miniMap={miniMap} showBackground backgroundGap={24} dotColor={dotColor}
        style={{ width: '100%', height: '100%' }}
      >
        <Viewport fitKey={fitKey} band={band} />
        <Controls selfId={self?.id} onSelect={onSelect} dirty={positions.dirty || edgeView.dirty} onRelayout={relayout} />
      </KGraphCanvas>
    </div>
  )
}
