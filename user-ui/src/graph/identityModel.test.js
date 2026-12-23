import { describe, expect, it } from 'vitest'
import { NS_ID, ORG_ID, buildIdentity, isDense, nodeOf, orderMembers, selectionOf, structureKey, teamsOf } from './identityModel'

const member = (id, username, extra = {}) => ({ id, identity_id: 'i-' + id, username, kind: 'person', is_admin: false, ...extra })
const g = {
  tenant: { slug: 'acme' },
  viewer: { username: 'alice', is_admin: true },
  namespace_count: 7,
  members: [
    member('3', 'carol'),
    member('2', 'bob'),
    member('1', 'alice', { is_admin: true }),
    member('4', 'coder', { kind: 'agent' }),
    member('5', 'ci', { kind: 'robot' }),
  ],
  authenticators: [
    { id: 'k1', identity_id: 'i-1', kind: 'password' },
    { id: 'k2', identity_id: 'i-1', kind: 'api_key' },
    { id: 'k3', identity_id: 'i-2', kind: 'api_key' },
  ],
  owned_counts: { 1: 2 },
  granted_counts: { 2: { read: 1 }, 3: { write: 1, read: 1 } },
  session_counts: { 1: 3 },
}
const teams = [
  { name: 'writers', seats: ['bob', 'carol'], grants: [{ namespace: 'a', access: 'write' }, { namespace: 'b', access: 'read' }] },
  { name: 'reviewers', seats: ['carol', 'coder'], grants: [] },
  { name: 'empty', seats: [], grants: [{ namespace: 'a', access: 'read' }] },
]

describe('buildIdentity', () => {
  const graph = buildIdentity({ g, teams, open: new Set(['1']) })
  const node = (id) => graph.nodes.find((n) => n.id === id)
  const edge = (id) => graph.edges.find((e) => e.id === id)

  it('does not count a retired seat at the root', () => {
    const left = member('9', 'old', { retired_at: '2026-12-01T00:00:00Z' })
    const root = buildIdentity({ g: { ...g, members: [...g.members, left] } }).nodes.find((n) => n.id === ORG_ID)
    expect(root.data.members).toBe(5)
  })

  it('puts the organization at the root, joined to its teams and to the seats in no team', () => {
    expect(node(ORG_ID)).toMatchObject({ type: 'org', data: { label: 'acme', members: 5, namespaces: 7, admin: true } })
    expect(node('m:1').parentId).toBeUndefined()
    expect(edge('seat:m:1')).toMatchObject({ source: ORG_ID, target: 'm:1', data: { kind: 'seat' } })
    expect(edge('seat:writers')).toMatchObject({ source: ORG_ID, target: 'team:writers' })
    expect(edge('seat:m:2')).toBeUndefined()
    expect(node(NS_ID).parentId).toBeUndefined()
    expect(edge('holds')).toBeUndefined()
  })

  it('joins the organization to the namespaces when no access reaches them', () => {
    const bare = buildIdentity({ g: { ...g, owned_counts: {}, granted_counts: {} }, open: new Set() })
    expect(bare.edges.find((e) => e.id === 'holds')).toMatchObject({ source: ORG_ID, target: NS_ID })
  })

  it('frames a team round its seats; a seat in two teams sits in the first by name', () => {
    expect(node('team:reviewers')).toMatchObject({ type: 'frame', data: { kind: 'team', seats: 2, grants: 0 } })
    expect(node('team:reviewers').parentId).toBeUndefined()
    expect(node('m:3').parentId).toBe('team:reviewers')
    expect(node('m:3').data.teams).toEqual(['reviewers', 'writers'])
    expect(node('m:2').parentId).toBe('team:writers')
    expect(edge('also:3:writers')).toMatchObject({ source: 'm:3', target: 'team:writers', data: { kind: 'alsoIn' } })
  })

  it('does not count a seat that ended in its team', () => {
    const members = g.members.map((m) => (m.username === 'coder' ? { ...m, retired_at: '2026-12-01T00:00:00Z' } : m))
    expect(buildIdentity({ g: { ...g, members }, teams }).nodes.find((n) => n.id === 'team:reviewers').data.seats).toBe(1)
  })

  it('does not draw a team with nothing to frame', () => {
    expect(node('team:empty')).toBeUndefined()
    expect(graph.edges.some((e) => e.target === 'team:empty' || e.source === 'team:empty')).toBe(false)
  })

  it('labels the access into the namespaces in the inspector\'s words', () => {
    expect(edge('grant:1').data).toMatchObject({ kind: 'grant', label: 'owns 2' })
    expect(edge('grant:3').data.label).toBe('granted 2 (1 read · 1 write)')
    expect(edge('grant:4')).toBeUndefined()
    expect(edge('tg:writers')).toMatchObject({ source: 'team:writers', target: NS_ID, data: { kind: 'teamGrant', label: 'granted 2 (1 read · 1 write)' } })
    expect(edge('tg:reviewers')).toBeUndefined()
  })

  it('draws the credentials and sessions of an open seat only, in its frame', () => {
    expect(node('a:k1')).toMatchObject({ type: 'credential' })
    expect(node('a:k1').parentId).toBeUndefined()
    expect(node('a:k3')).toBeUndefined()
    expect(node('s:1').data.count).toBe(3)
    expect(edge('cred:k2')).toMatchObject({ source: 'm:1', target: 'a:k2' })
    expect(node('m:2').data).toMatchObject({ creds: 1, open: false, granted: 1 })
  })

  it('draws a seat of an unknown kind as a person, and knows who may act', () => {
    expect(node('m:5').data.kind).toBe('person')
    expect(node('m:1').data).toMatchObject({ self: true, canAct: true })
    const bob = buildIdentity({ g: { ...g, viewer: { username: 'bob' } }, open: new Set() })
    expect(bob.nodes.find((n) => n.id === 'm:2').data.canAct).toBe(true)
    expect(bob.nodes.find((n) => n.id === 'm:3').data.canAct).toBe(false)
  })

  it('works with no teams and with nothing at all', () => {
    const plain = buildIdentity({ g, open: new Set() })
    expect(plain.nodes.filter((n) => n.type === 'frame')).toEqual([])
    expect(buildIdentity().nodes.map((n) => n.id)).toEqual([ORG_ID, NS_ID])
  })
})

describe('the helpers', () => {
  it('order you first, then admins, then by name', () => {
    const ms = [member('a', 'zed', { is_admin: true }), member('b', 'amy'), member('c', 'me')]
    expect(orderMembers(ms, { username: 'me' }).map((m) => m.username)).toEqual(['me', 'zed', 'amy'])
  })

  it('map each seat to its teams, sorted', () => {
    expect(teamsOf(teams, g.members).get('3')).toEqual(['reviewers', 'writers'])
    expect(teamsOf(undefined, g.members).size).toBe(0)
  })

  it('turn a selection into a node and back', () => {
    const graph = buildIdentity({ g, teams, open: new Set(['1']) })
    for (const sel of [{ type: 'tenant' }, { type: 'namespaces' }, { type: 'team', id: 'writers' }, { type: 'member', id: '2' }, { type: 'credential', id: 'k1' }, { type: 'sessions', id: '1' }]) {
      const n = graph.nodes.find((x) => x.id === nodeOf(sel))
      expect(selectionOf(n), sel.type).toEqual(sel)
    }
    expect(nodeOf(null)).toBeNull()
    expect(nodeOf({ type: 'namespace', id: 'x' })).toBeNull()
  })

  it('change the structure key on a new shape, not on a new number', () => {
    const a = structureKey(buildIdentity({ g, teams, open: new Set() }))
    expect(structureKey(buildIdentity({ g: { ...g, namespace_count: 9 }, teams, open: new Set() }))).toBe(a)
    expect(structureKey(buildIdentity({ g, teams, open: new Set(['1']) }))).not.toBe(a)
    expect(structureKey(buildIdentity({ g, open: new Set() }))).not.toBe(a)
  })

  it('call an organization dense past its limits', () => {
    expect(isDense(g)).toBe(false)
    expect(isDense({ members: Array.from({ length: 9 }, (_, i) => member(String(i), 'u' + i)) })).toBe(true)
  })
})
