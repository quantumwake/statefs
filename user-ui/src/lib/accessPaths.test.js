// The shapes of views A and C, from answers like the RFC-0039 §6.3 worked
// examples: namespace orders with the rules everyone [post.comment] and
// by_grant [post.decision].
import { describe, it, expect } from 'vitest'
import { seatGraph, namespaceGraph, effectiveWords, effectiveShort, replacedNote, routeWords, routeLabel, sortItems, kindWord } from './accessPaths'

const team = (name, access, kinds = [], replaced = false) => ({ type: 'team', team: name, access, kinds, replaced })

// ana: reviewers (write, decision) and readers (read) on orders; owner of support.
const ana = [
  { namespace: 'orders', kind: 'conversation', effective: { access: 'write', kinds: ['post.comment', 'post.decision'] }, routes: [team('reviewers', 'write', ['post.decision']), team('readers', 'read')] },
  { namespace: 'support', kind: 'conversation', effective: { access: 'write', kinds: null }, routes: [{ type: 'owner', access: 'write' }] },
]

// dee: a direct grant replaces the reviewers grant.
const dee = [
  { namespace: 'orders', effective: { access: 'write', kinds: ['post.comment'] }, routes: [{ type: 'direct', access: 'write', kinds: [] }, team('reviewers', 'write', ['post.decision'], true)] },
]

// kay: a direct none hides the reviewers grant on orders.
const kay = [
  { namespace: 'orders', effective: { access: 'none', kinds: null }, routes: [{ type: 'direct', access: 'none', kinds: [] }, team('reviewers', 'write', ['post.decision'], true)] },
]

describe('a direct none', () => {
  it('reads as no access that overrides the teams; the effective access is none', () => {
    expect(routeWords(kay[0].routes[0])).toBe('no access (overrides teams)')
    expect(effectiveWords(kay[0].effective)).toBe('none')
    expect(effectiveShort(kay[0].effective)).toBe('none')
  })

  it('the team route it hides says it is replaced by the direct grant', () => {
    expect(replacedNote(kay[0], kay[0].routes[1])).toBe('(replaced by what is set for this member)')
  })

  it('marks the none edge on the route to the namespace and on the seat to the route, and the team edge as replaced', () => {
    const g = seatGraph('kay', kay)
    expect(g.edges.find((e) => e.id === 'r:direct:>n:orders').data).toMatchObject({ none: true, replaced: false, label: 'no access (overrides teams)' })
    expect(g.edges.find((e) => e.id === 's:kay>r:direct:').data.none).toBe(true)
    expect(g.edges.find((e) => e.id === 'r:team:reviewers>n:orders').data).toMatchObject({ replaced: true })
    expect(g.edges.find((e) => e.id === 'r:team:reviewers>n:orders').data.none).toBeUndefined()
  })
})

describe('words', () => {
  it('names what the seat gets in the end', () => {
    expect(effectiveWords({ access: 'write', kinds: ['post.comment', 'post.decision'] })).toBe('write · comment, decision')
    expect(effectiveWords({ access: 'write', kinds: [] })).toBe('write · no kinds')
    expect(effectiveWords({ access: 'write', kinds: null })).toBe('write')
    expect(effectiveWords({ access: 'read', kinds: ['post.comment'] })).toBe('read')
    expect(effectiveWords(null)).toBe('no access')
  })

  it('shortens a long list of kinds on a card', () => {
    const many = ['post.comment', 'post.question', 'post.answer', 'post.status', 'post.decision']
    expect(effectiveShort({ access: 'write', kinds: many })).toBe('write · comment, question +3')
    expect(effectiveShort({ access: 'write', kinds: many.slice(0, 3) })).toBe('write · comment, question, answer')
    expect(effectiveShort({ access: 'read', kinds: many })).toBe('read')
  })

  it('names one route and what it gives', () => {
    expect(routeLabel(team('reviewers', 'write'))).toBe('team reviewers')
    expect(routeLabel({ type: 'sponsor', via: 'ana-bot' })).toBe('sponsor of ana-bot')
    expect(routeLabel({ type: 'operator_pin' })).toBe('open to the organization')
    expect(routeLabel({ type: 'break_glass' })).toBe('other route (break_glass)')
    expect(routeWords(team('reviewers', 'write', ['post.decision']))).toBe('write · decision')
    expect(routeWords(team('readers', 'read', ['post.decision']))).toBe('read')
    expect(kindWord('post.ask_merge')).toBe('ask_merge')
  })
})

describe('view A: one seat', () => {
  it('draws the seat, one card per route, and each namespace with what it gets', () => {
    const g = seatGraph('ana', ana)
    expect(g.nodes.map((n) => n.id)).toEqual(['s:ana', 'n:orders', 'r:team:reviewers', 'r:team:readers', 'n:support', 'r:owner:'])
    expect(g.nodes.find((n) => n.id === 'n:orders').data.sub).toBe('write · comment, decision')
    const labels = Object.fromEntries(g.edges.filter((e) => e.target.startsWith('n:')).map((e) => [e.id, e.data.label]))
    expect(labels).toEqual({ 'r:team:reviewers>n:orders': 'write · decision', 'r:team:readers>n:orders': 'read', 'r:owner:>n:support': 'write' })
  })

  it('draws a replaced route, marked, so the seat sees what it loses', () => {
    const g = seatGraph('dee', dee)
    const replaced = g.edges.find((e) => e.id === 'r:team:reviewers>n:orders')
    expect(replaced.data.replaced).toBe(true)
    expect(replaced.data.label).toBe('write · decision · replaced')
    expect(g.edges.find((e) => e.id === 'r:direct:>n:orders').data.replaced).toBe(false)
  })

  it('shares one route card between namespaces', () => {
    const g = seatGraph('ana', [ana[0], { ...ana[0], namespace: 'ops-log', routes: [team('reviewers', 'write', ['post.decision'])] }])
    expect(g.nodes.filter((n) => n.id === 'r:team:reviewers')).toHaveLength(1)
    expect(g.edges.filter((e) => e.source === 's:ana' && e.target === 'r:team:reviewers')).toHaveLength(1)
  })

  it('gives a route type it does not know its own card, never the direct grant\'s', () => {
    const g = seatGraph('x', [{ namespace: 'n', effective: { access: 'write' }, routes: [{ type: 'direct', access: 'read' }, { type: 'break_glass', access: 'write' }] }])
    expect(g.nodes.filter((n) => n.type === 'route').map((n) => n.data.label)).toEqual(['set for this member', 'other route (break_glass)'])
    const ids = g.edges.map((e) => e.id)
    expect(new Set(ids).size).toBe(ids.length)
  })

  it('dashes the seat edge to a route card only when the route counts nowhere', () => {
    const bob = [
      { namespace: 'support', effective: { access: 'write' }, routes: [{ type: 'direct', access: 'write' }, team('writers', 'write', [], true)] },
      { namespace: 'wiki', effective: { access: 'read' }, routes: [team('writers', 'read')] },
    ]
    expect(seatGraph('bob', bob).edges.find((e) => e.id === 's:bob>r:team:writers').data.replaced).toBe(false)
    expect(seatGraph('bob', bob.slice(0, 1)).edges.find((e) => e.id === 's:bob>r:team:writers').data.replaced).toBe(true)
  })

  it('says how many namespaces, also for none', () => {
    expect(seatGraph('fay', []).nodes).toEqual([expect.objectContaining({ id: 's:fay', data: expect.objectContaining({ sub: '0 namespaces' }) })])
    expect(seatGraph('x', [ana[1]]).nodes[0].data.sub).toBe('1 namespace')
    expect(seatGraph('x', [ana[1]], true).nodes[0].data.sub).toBe('1+ namespaces')
    expect(namespaceGraph('orders', [], '', true).nodes[0].data.sub).toBe('0+ members can open it')
  })
})

describe('view C: one namespace', () => {
  const orders = [
    { username: 'ana', member_kind: 'person', effective: ana[0].effective, routes: ana[0].routes },
    { username: 'gil', member_kind: 'person', effective: ana[0].effective, routes: [team('reviewers', 'write', ['post.decision'])] },
    { username: 'dee', member_kind: 'person', effective: dee[0].effective, routes: dee[0].routes },
    { username: 'eve', member_kind: 'person', effective: ana[0].effective, routes: [{ type: 'direct', access: 'write', kinds: ['post.decision'] }] },
    { username: 'adm', member_kind: 'person', is_admin: true, effective: ana[0].effective, routes: [{ type: 'admin', access: 'write' }] },
  ]

  it('collects the seats of one team on one card, and gives each direct grant its own', () => {
    const g = namespaceGraph('orders', orders)
    expect(g.nodes.filter((n) => n.id === 'r:team:reviewers')).toHaveLength(1)
    expect(g.nodes.filter((n) => n.id.startsWith('r:direct:'))).toHaveLength(2)
    expect(g.edges.filter((e) => e.target === 'r:team:reviewers').map((e) => e.source).sort()).toEqual(['s:ana', 's:dee', 's:gil'])
  })

  it('marks the replaced team route on the seat edge only', () => {
    const g = namespaceGraph('orders', orders)
    expect(g.edges.find((e) => e.id === 's:dee>r:team:reviewers').data).toMatchObject({ replaced: true, label: 'replaced' })
    expect(g.edges.find((e) => e.id === 'r:team:reviewers>n:orders').data.replaced).toBe(false)
  })

  it('titles the namespace and counts the seats', () => {
    const root = namespaceGraph('orders', orders, 'Orders').nodes[0]
    expect(root.data).toMatchObject({ label: 'Orders', root: true, sub: '5 members can open it' })
  })
})

it('names the direct grant only when one replaced the route', () => {
  expect(replacedNote(dee[0], dee[0].routes[1])).toBe('(replaced by what is set for this member)')
  expect(replacedNote(dee[0], dee[0].routes[0])).toBe('')
  const other = { routes: [{ type: 'sponsor', via: 'x', access: 'read', replaced: true }, { type: 'owner', access: 'write' }] }
  expect(replacedNote(other, other.routes[0])).toBe('(replaced)')
})

it('lists write before read, then by name', () => {
  const items = [{ namespace: 'b', effective: { access: 'read' } }, { namespace: 'c', effective: { access: 'write' } }, { namespace: 'a', effective: { access: 'write' } }]
  expect(sortItems(items, 'namespace').map((i) => i.namespace)).toEqual(['a', 'c', 'b'])
})
