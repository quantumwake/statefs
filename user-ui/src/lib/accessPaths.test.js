// The shapes of views A and C, from answers like the RFC-0039 §6.3 worked
// examples: namespace orders with the rules everyone [post.comment] and
// by_grant [post.decision].
import { describe, it, expect } from 'vitest'
import { seatGraph, namespaceGraph, effectiveWords, effectiveShort, routeWords, routeLabel, sortItems, kindWord } from './accessPaths'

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
    expect(routeLabel({ type: 'something-new' })).toBe('direct grant')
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

  it('says how many namespaces, also for none', () => {
    expect(seatGraph('fay', []).nodes).toEqual([expect.objectContaining({ id: 's:fay', data: expect.objectContaining({ sub: '0 namespaces' }) })])
    expect(seatGraph('x', [ana[1]]).nodes[0].data.sub).toBe('1 namespace')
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
    expect(root.data).toMatchObject({ label: 'Orders', root: true, sub: '5 seats reach it' })
  })
})

it('lists write before read, then by name', () => {
  const items = [{ namespace: 'b', effective: { access: 'read' } }, { namespace: 'c', effective: { access: 'write' } }, { namespace: 'a', effective: { access: 'write' } }]
  expect(sortItems(items, 'namespace').map((i) => i.namespace)).toEqual(['a', 'c', 'b'])
})
