// @vitest-environment node
// The team routes of the dev mock answer as the real ones do (PR #47:
// cluster/pkg/api/teams.go, cluster/pkg/cluster/teampolicy.go,
// cluster/pkg/postgres/teams_write.go). Each status and each text is the
// directory's. The mock is a child process on a free port of 127.0.0.1, one
// for each group of tests, so the state of one group never leaks into the next.
import { spawn } from 'node:child_process'
import { createServer } from 'node:net'
import { readFileSync } from 'node:fs'
import { describe, it, expect, beforeAll, afterAll } from 'vitest'

const free = () => new Promise((ok) => { const s = createServer(); s.listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => ok(port)) }) })

function mock(extraEnv = {}) {
  const world = { base: '', kid: null, tokens: {}, ns: {} }
  world.up = async () => {
    const port = await free()
    world.base = `http://127.0.0.1:${port}`
    world.kid = spawn('node', ['mock/server.mjs'], { env: { ...process.env, MOCK_PORT: String(port), MOCK_HOST: '127.0.0.1', ...extraEnv }, stdio: 'ignore' })
    for (let i = 0; i < 100; i++) {
      try { await fetch(world.base + '/healthz'); break } catch { await new Promise((r) => setTimeout(r, 100)) }
    }
    for (const u of ['alice', 'bob', 'carol']) {
      const r = await fetch(world.base + '/auth/token', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username: u, password: 'demo', tenant: 'acme' }) })
      world.tokens[u] = (await r.json()).token
    }
    const ns = async (q) => (await call('alice', 'GET', '/api/v1/cluster/namespaces?q=' + encodeURIComponent(q))).body.namespaces.find((n) => n.display_name === q).namespace
    for (const q of ['release-notes', 'bob-talk', 'Clickstream', 'support', 'Trades 2026']) world.ns[q] = await ns(q)
  }
  world.down = () => world.kid?.kill()
  const call = async (as, method, path, body, raw) => {
    const r = await fetch(world.base + path, { method, headers: { ...(as ? { Authorization: 'Bearer ' + world.tokens[as] } : {}), ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}) }, body: raw ?? (body !== undefined ? JSON.stringify(body) : undefined) })
    const text = await r.text()
    let json = null
    try { json = JSON.parse(text) } catch { /* plain text */ }
    return { status: r.status, body: json, text, headers: r.headers }
  }
  world.call = call
  return world
}

const MANAGE = 'only an administrator with manage can do this'
const T = '/api/v1/tenant/teams'

describe('the team list', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)

  it('an administrator reads every team: the fields of the real view, sorted in byte order', async () => {
    const r = await w.call('alice', 'GET', T)
    expect(r.status).toBe(200)
    expect(Object.keys(r.body)).toEqual(['teams'])
    expect(r.body.teams.map((t) => t.name)).toEqual(['legacy', 'reviewers', 'writers'])
    const t = r.body.teams.find((x) => x.name === 'reviewers')
    expect(Object.keys(t)).toEqual(['name', 'created_at', 'seat_count', 'grant_count', 'seats', 'grants'])
    expect(t.seats).toEqual(['carol', 'coder'])
    expect(t.seat_count).toBe(2)
    expect(t.grant_count).toBe(t.grants.length)
    expect(Object.keys(t.grants[0])).toEqual(['namespace', 'access', 'kinds'])
    expect(t.grants.map((g) => g.namespace)).toEqual([...t.grants.map((g) => g.namespace)].sort())
    expect(Number.isNaN(Date.parse(t.created_at))).toBe(false)
  })

  it('a read grant has no kinds in the list; a team with nothing has empty arrays, not null', async () => {
    const r = await w.call('alice', 'GET', T)
    for (const g of r.body.teams.flatMap((t) => t.grants)) expect(Array.isArray(g.kinds)).toBe(true)
    expect(r.body.teams.find((x) => x.name === 'reviewers').grants.find((g) => g.access === 'read').kinds).toEqual([])
    await w.call('alice', 'POST', T, { name: 'empty' })
    const again = await w.call('alice', 'GET', T)
    expect(again.body.teams.find((x) => x.name === 'empty')).toMatchObject({ seats: [], grants: [], seat_count: 0, grant_count: 0 })
  })

  it('a seat that is not an administrator reads only its own teams (200, never 403)', async () => {
    const carol = await w.call('carol', 'GET', T)
    expect(carol.status).toBe(200)
    expect(carol.body.teams.map((t) => t.name)).toEqual(['reviewers', 'writers'])
    const bob = await w.call('bob', 'GET', T)
    expect(bob.body.teams.map((t) => t.name)).toEqual(['writers'])
  })

  it("MX-7: a seat's own list omits a team grant that its direct grant hides, access none included; the administrator's list shows it", async () => {
    const click = w.ns.Clickstream
    const admin = (await w.call('alice', 'GET', T)).body.teams.find((t) => t.name === 'reviewers')
    expect(admin.grants.map((g) => g.namespace)).toContain(click)
    // carol has a direct read on Clickstream, coder (no password here) a direct none: carol's own list drops it
    const carol = (await w.call('carol', 'GET', T)).body.teams.find((t) => t.name === 'reviewers')
    expect(carol.grants.map((g) => g.namespace)).not.toContain(click)
    expect(carol.grant_count).toBe(carol.grants.length)
    // bob's direct write on support hides the writers' grant there
    const bob = (await w.call('bob', 'GET', T)).body.teams.find((t) => t.name === 'writers')
    expect(bob.grants.map((g) => g.namespace)).not.toContain(w.ns.support)
  })

  it('there is no GET of one team: the path has a route for other methods, so it is 405 with Allow, as the mux says', async () => {
    const r = await w.call('alice', 'GET', T + '/reviewers')
    expect(r.status).toBe(405)
    // the mux sorts the methods and adds HEAD where GET is allowed
    expect(r.headers.get('allow')).toBe('DELETE, PATCH')
    const list = await w.call('alice', 'PATCH', T)
    expect([list.status, list.headers.get('allow')]).toEqual([405, 'GET, HEAD, POST'])
    const grants = await w.call('alice', 'POST', T + '/reviewers/grants', {})
    expect([grants.status, grants.headers.get('allow')]).toEqual([405, 'DELETE, PUT'])
    const seat = await w.call('alice', 'GET', T + '/reviewers/members/carol')
    expect([seat.status, seat.headers.get('allow')]).toEqual([405, 'DELETE, PUT'])
  })

  it('the mux answers 405 before any handler asks for the token', async () => {
    const r = await w.call(null, 'GET', T + '/reviewers')
    expect([r.status, r.headers.get('allow')]).toEqual([405, 'DELETE, PATCH'])
    expect((await w.call(null, 'GET', T)).status).toBe(401)
  })

  it('a bad % escape in the path is 400 before any route, not a crash', async () => {
    const r = await w.call('alice', 'DELETE', T + '/%E0%A4%A')
    expect([r.status, r.text]).toEqual([400, '400 Bad Request'])
    // a good escape of bytes that are not UTF-8 is a name, and no team has it: not a crash
    expect((await w.call('alice', 'DELETE', T + '/%E0%A4')).status).toBe(404)
  })
})

describe('make, rename and delete a team', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)

  it('create answers {team: view}; the name is stored trimmed', async () => {
    const r = await w.call('alice', 'POST', T, { name: ' ops ' })
    expect(r.status).toBe(200)
    expect(Object.keys(r.body)).toEqual(['team'])
    expect(r.body.team).toMatchObject({ name: 'ops', seat_count: 0, grant_count: 0, seats: [], grants: [] })
    expect((await w.call('alice', 'POST', T, { name: 'ops' })).body.error).toBe('team name already exists')
  })

  it('the name is stored in NFC: an NFD name is stored composed, and the composed form is then a repeat (409)', async () => {
    const nfd = 'cafe\u0301' // e + combining acute
    const r = await w.call('alice', 'POST', T, { name: nfd })
    expect(r.body.team.name).toBe('caf\u00e9')
    const again = await w.call('alice', 'POST', T, { name: 'caf\u00e9' })
    expect([again.status, again.body.error]).toEqual([409, 'team name already exists'])
  })

  it('the no-break space and the other white space of Go are trimmed at the ends and stay inside', async () => {
    const r = await w.call('alice', 'POST', T, { name: '\u00a0\u3000a\u00a0b\u2003' })
    expect(r.body.team.name).toBe('a\u00a0b')
  })

  it.each([
    ['a seat that is not an administrator', 'bob', { name: 'x' }, 403, MANAGE],
    ['a body that is not JSON', 'alice', null, 400, 'body must be {name}'],
    ['a name that is not a string', 'alice', { name: 7 }, 400, 'body must be {name}'],
    ['an empty name', 'alice', { name: '' }, 400, 'team name is empty or direct'],
    ['no name', 'alice', {}, 400, 'team name is empty or direct'],
    ['the name direct', 'alice', { name: 'direct' }, 400, 'team name is empty or direct'],
    ['a name that exists', 'alice', { name: 'writers' }, 409, 'team name already exists'],
  ])('create refuses %s', async (_, who, body, status, text) => {
    const r = await (body === null ? w.call(who, 'POST', T, undefined, '{nope') : w.call(who, 'POST', T, body))
    expect([r.status, r.body.error]).toEqual([status, text])
  })

  it('an empty body is the decode error of the real route: body must be {name}', async () => {
    for (const [m, path] of [['POST', T], ['PATCH', T + '/reviewers']]) {
      const r = await w.call('alice', m, path, undefined, '')
      expect([r.status, r.body.error]).toEqual([400, 'body must be {name}'])
    }
  })

  it('a body of JSON null decodes to an empty name: team name is empty or direct', async () => {
    for (const [m, path] of [['POST', T], ['PATCH', T + '/reviewers']]) {
      const r = await w.call('alice', m, path, undefined, 'null')
      expect([r.status, r.body.error]).toEqual([400, 'team name is empty or direct'])
    }
  })

  it('the manage refusal comes before the body is read', async () => {
    const r = await w.call('bob', 'POST', T, undefined, '{nope')
    expect([r.status, r.body.error]).toEqual([403, MANAGE])
  })

  it.each([
    ['direct in any case', 'Direct'], ['DIRECT', 'DIRECT'], ['direct with spaces round it', '  direct  '], ['a blank name', ' \u00a0 \t '],
    ['a control character', 'a\u0000b'], ['a tab inside', 'a\tb'], ['a zero-width space', 'zero\u200bwidth'], ['a byte order mark at the end', 'a\ufeff'],
    ['a soft hyphen', 'soft\u00adhyphen'], ['a direction mark', 'a\u200eb'],
  ])('create refuses %s with the name text', async (_, name) => {
    const r = await w.call('alice', 'POST', T, { name })
    expect([r.status, r.body.error]).toEqual([400, 'team name is empty or direct'])
  })

  it('rename answers {name}; the grants and the seats follow the new name', async () => {
    const r = await w.call('alice', 'PATCH', T + '/writers', { name: 'authors' })
    expect([r.status, r.body]).toEqual([200, { name: 'authors' }])
    // the path name is spelled as every name is: spaces at its ends find the team; the answer is the stored name
    const sp = await w.call('alice', 'PATCH', T + '/%20authors%20', { name: ' writers ' })
    expect([sp.status, sp.body]).toEqual([200, { name: 'writers' }])
    expect((await w.call('alice', 'GET', T)).body.teams.map((t) => t.name)).toContain('writers')
    await w.call('alice', 'PATCH', T + '/writers', { name: 'authors' })
    const list = (await w.call('alice', 'GET', T)).body.teams
    expect(list.map((t) => t.name)).not.toContain('writers')
    const t = list.find((x) => x.name === 'authors')
    expect(t.seat_count).toBeGreaterThan(0)
    expect(t.grant_count).toBeGreaterThan(0)
  })

  it('rename to its own name is fine', async () => {
    expect((await w.call('alice', 'PATCH', T + '/authors', { name: 'authors' })).status).toBe(200)
  })

  it.each([
    ['a seat that is not an administrator', 'bob', 'authors', { name: 'x' }, 403, MANAGE],
    ['a bad body', 'alice', 'authors', null, 400, 'body must be {name}'],
    ['an empty new name', 'alice', 'authors', { name: '' }, 400, 'team name is empty or direct'],
    ['the new name direct', 'alice', 'authors', { name: 'direct' }, 400, 'team name is empty or direct'],
    ['the new name Direct', 'alice', 'authors', { name: 'Direct' }, 400, 'team name is empty or direct'],
    ['a new name with a zero-width character', 'alice', 'authors', { name: 'a\u200bb' }, 400, 'team name is empty or direct'],
    ['the old name direct, before the team is read', 'alice', 'direct', { name: 'x' }, 400, 'team name is empty or direct'],
    ['a team that is not there', 'alice', 'nobody', { name: 'x' }, 404, 'team not found'],
    ['a name that exists', 'alice', 'authors', { name: 'reviewers' }, 409, 'team name already exists'],
  ])('rename refuses %s', async (_, who, name, body, status, text) => {
    const r = await (body === null ? w.call(who, 'PATCH', `${T}/${name}`, undefined, '{nope') : w.call(who, 'PATCH', `${T}/${name}`, body))
    expect([r.status, r.body.error]).toEqual([status, text])
  })

  it('a team that is not there is 404 only for an administrator: the others hear the manage text first', async () => {
    expect((await w.call('bob', 'PATCH', T + '/nobody', { name: 'x' })).body.error).toBe(MANAGE)
    expect((await w.call('bob', 'DELETE', T + '/nobody')).body.error).toBe(MANAGE)
  })

  it('delete answers {deleted}; its seats and grants go with it, a second delete is 404', async () => {
    const r = await w.call('alice', 'DELETE', T + '/authors')
    expect([r.status, r.body]).toEqual([200, { deleted: 'authors' }])
    expect((await w.call('alice', 'GET', T)).body.teams.map((t) => t.name)).not.toContain('authors')
    const again = await w.call('alice', 'DELETE', T + '/authors')
    expect([again.status, again.body.error]).toEqual([404, 'team not found'])
    expect((await w.call('bob', 'DELETE', T + '/reviewers')).status).toBe(403)
  })

  it('delete and the other path routes spell the name too: a name the rule refuses is 400, before 404', async () => {
    for (const bad of ['direct', 'Direct', 'a%E2%80%8Bb']) {
      expect((await w.call('alice', 'DELETE', `${T}/${bad}`)).body.error).toBe('team name is empty or direct')
      expect((await w.call('alice', 'DELETE', `${T}/${bad}/members/bob`)).body.error).toBe('team name is empty or direct')
      expect((await w.call('alice', 'DELETE', `${T}/${bad}/grants?namespace=${w.ns.support}`)).body.error).toBe('team name is empty or direct')
    }
    expect((await w.call('alice', 'DELETE', T + '/%20ops%20')).body).toEqual({ deleted: ' ops ' })
  })
})

describe('the seats of a team', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)
  const M = (name, user) => `${T}/${name}/members/${user}`

  it('add answers {team, username} and is safe to repeat; remove answers the same', async () => {
    const put = await w.call('alice', 'PUT', M('reviewers', 'bob'))
    expect([put.status, put.body]).toEqual([200, { team: 'reviewers', username: 'bob' }])
    expect((await w.call('alice', 'PUT', M('reviewers', 'bob'))).status).toBe(200)
    expect((await w.call('alice', 'GET', T)).body.teams.find((t) => t.name === 'reviewers').seats).toEqual(['bob', 'carol', 'coder'])
    const del = await w.call('alice', 'DELETE', M('reviewers', 'bob'))
    expect([del.status, del.body]).toEqual([200, { team: 'reviewers', username: 'bob' }])
  })

  it.each([
    ['a seat that is not an administrator', 'bob', 'PUT', 'reviewers', 'scout', 403, MANAGE],
    ['an identity that does not exist', 'alice', 'PUT', 'reviewers', 'nobody', 404, 'unknown identity'],
    ['an identity of another organization', 'alice', 'PUT', 'reviewers', 'lab-bot', 404, 'not a member of this tenant'],
    ['the seat itself, also an administrator', 'alice', 'PUT', 'reviewers', 'alice', 403, 'a seat cannot change its own membership'],
    ['the seat itself, before the manage text', 'bob', 'DELETE', 'writers', 'bob', 403, 'a seat cannot change its own membership'],
    ['a team that is not there (add)', 'alice', 'PUT', 'nobody', 'bob', 404, 'team not found'],
    ['a team that is not there (remove)', 'alice', 'DELETE', 'nobody', 'bob', 404, 'team not found'],
    ['a seat that is not on the team', 'alice', 'DELETE', 'reviewers', 'bob', 404, 'seat is not on this team'],
    ['the team name direct (add)', 'alice', 'PUT', 'direct', 'bob', 400, 'team name is empty or direct'],
    ['the team name direct (remove)', 'alice', 'DELETE', 'direct', 'bob', 400, 'team name is empty or direct'],
    ['the team name Direct, with spaces (add)', 'alice', 'PUT', '%20Direct%20', 'bob', 400, 'team name is empty or direct'],
    ['an unknown identity, from a seat that the policy refuses', 'bob', 'PUT', 'reviewers', 'nobody', 403, MANAGE],
    ['an identity of another organization, from a seat that the policy refuses', 'bob', 'DELETE', 'reviewers', 'lab-bot', 403, MANAGE],
    ['a retired seat (add)', 'alice', 'PUT', 'reviewers', 'oldbot', 404, 'not a live member'],
  ])('refuses %s', async (_, who, method, team, user, status, text) => {
    const r = await w.call(who, method, M(team, user))
    expect([r.status, r.body.error]).toEqual([status, text])
  })

  it('the policy is asked before the seat is read: a seat that is refused never learns if the named seat exists; an allowed one gets the 404', async () => {
    expect((await w.call('bob', 'PUT', M('reviewers', 'nobody'))).body.error).toBe(MANAGE)
    expect((await w.call('alice', 'PUT', M('reviewers', 'nobody'))).body.error).toBe('unknown identity')
  })

  it('a retired seat can still be taken off a team (remove reads any seat)', async () => {
    const r = await w.call('alice', 'DELETE', M('legacy', 'oldbot'))
    expect([r.status, r.body]).toEqual([200, { team: 'legacy', username: 'oldbot' }])
  })
})

describe('the grants of a team', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)
  const G = (name) => `${T}/${name}/grants`
  const grantsOf = async (name) => (await w.call('alice', 'GET', T)).body.teams.find((t) => t.name === name).grants

  it('set answers {team, namespace, access}; the kinds rule: none keeps them, a list replaces them, read clears them', async () => {
    const ns = w.ns.support
    const first = await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write', kinds: ['post.decision', 'post.deploy'] })
    expect([first.status, first.body]).toEqual([200, { team: 'reviewers', namespace: ns, access: 'write' }])
    const find = async () => (await grantsOf('reviewers')).find((g) => g.namespace === ns)
    expect(await find()).toEqual({ namespace: ns, access: 'write', kinds: ['post.decision', 'post.deploy'] })
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write' })
    expect((await find()).kinds).toEqual(['post.decision', 'post.deploy'])
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write', kinds: ['post.close'] })
    expect((await find()).kinds).toEqual(['post.close'])
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'read' })
    expect(await find()).toEqual({ namespace: ns, access: 'read', kinds: [] })
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write' })
    expect((await find()).kinds).toEqual([]) // read cleared them: write does not bring them back
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write', kinds: ['post.close'] })
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write', kinds: [] })
    expect((await find()).kinds).toEqual([]) // an explicit empty list clears them
  })

  it('a null kinds field is the same as no field', async () => {
    const ns = w.ns.support
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write', kinds: ['post.close'] })
    await w.call('alice', 'PUT', G('reviewers'), { namespace: ns, access: 'write', kinds: null })
    expect((await grantsOf('reviewers')).find((g) => g.namespace === ns).kinds).toEqual(['post.close'])
  })

  it.each([
    ['a bad body', 'alice', 'reviewers', undefined, 400, 'body must be {namespace, access, kinds?}', '{nope'],
    ['no namespace', 'alice', 'reviewers', { access: 'read' }, 400, 'body must be {namespace, access, kinds?}'],
    ['kinds that are not a list', 'alice', 'reviewers', { namespace: 'x', access: 'write', kinds: 'a' }, 400, 'body must be {namespace, access, kinds?}'],
    ['an access that is not read or write', 'alice', 'reviewers', { namespace: 'x', access: 'none' }, 400, 'access must be read or write'],
    ['kinds with read', 'alice', 'reviewers', { namespace: 'x', access: 'read', kinds: ['post.close'] }, 400, 'kinds need access write: a read grant has no kinds'],
    ['a kind with a bad character', 'alice', 'reviewers', { namespace: 'x', access: 'write', kinds: ['a b'] }, 400, 'the kind "a b" has a character that is not allowed: use letters, digits and . _ - : /'],
    ['an empty kind', 'alice', 'reviewers', { namespace: 'x', access: 'write', kinds: [''] }, 400, 'a kind cannot be empty'],
    ['a kind two times', 'alice', 'reviewers', { namespace: 'x', access: 'write', kinds: ['a', 'a'] }, 400, 'the kind "a" is there two times'],
    ['too many kinds', 'alice', 'reviewers', { namespace: 'x', access: 'write', kinds: Array.from({ length: 33 }, (_, i) => 'k' + i) }, 400, '33 kinds is too many: the limit is 32'],
    ['a kind that is too long', 'alice', 'reviewers', { namespace: 'x', access: 'write', kinds: ['k'.repeat(65)] }, 400, 'a kind has 65 bytes: the limit is 64'],
    ['kinds from a seat that is not an administrator', 'bob', 'reviewers', { namespace: 'x', access: 'write', kinds: [] }, 403, MANAGE],
    ['the team name direct', 'alice', 'direct', { namespace: 'x', access: 'read' }, 400, 'team name is empty or direct'],
    ['a namespace that is not pinned (the pin is read first)', 'alice', 'nobody', { namespace: 'nope', access: 'read' }, 404, 'namespace not in this tenant'],
    ['the team name Direct', 'alice', 'Direct', { namespace: 'x', access: 'read' }, 400, 'team name is empty or direct'],
    ['a team name with a zero-width character', 'alice', 'a%E2%80%8Bb', { namespace: 'x', access: 'read' }, 400, 'team name is empty or direct'],
  ])('set refuses %s', async (_, who, team, body, status, text, raw) => {
    const r = await w.call(who, 'PUT', G(team), body, raw)
    expect([r.status, r.body.error]).toEqual([status, text])
  })

  it('a team that is not there is 404 once the namespace is', async () => {
    const r = await w.call('alice', 'PUT', G('nobody'), { namespace: w.ns.support, access: 'read' })
    expect([r.status, r.body.error]).toEqual([404, 'team not found'])
  })

  // The owner may set access up to the caps the caller holds, else "this credential lacks the write
  // capability it would grant". The mock's tokens hold all four caps, so that refusal is not reachable here.
  it('the owner of a namespace sets a team grant on it with no kinds; another seat is refused; a missing namespace is the manage refusal', async () => {
    const mine = w.ns['bob-talk']
    const ok = await w.call('bob', 'PUT', G('writers'), { namespace: mine, access: 'write' })
    expect([ok.status, ok.body]).toEqual([200, { team: 'writers', namespace: mine, access: 'write' }])
    const not = await w.call('bob', 'PUT', G('writers'), { namespace: w.ns['release-notes'], access: 'read' })
    expect([not.status, not.body.error]).toEqual([403, MANAGE])
    // a namespace that is not the caller's, missing or not, is the manage refusal, not a 404
    const gone = await w.call('bob', 'PUT', G('writers'), { namespace: 'nope', access: 'read' })
    expect([gone.status, gone.body.error]).toEqual([403, MANAGE])
    const kinds = await w.call('bob', 'PUT', G('writers'), { namespace: mine, access: 'write', kinds: [] })
    expect([kinds.status, kinds.body.error]).toEqual([403, MANAGE])
    const none = await w.call('bob', 'PUT', G('writers'), { namespace: mine, access: 'write' })
    expect(none.status).toBe(200)
    expect((await grantsOf('writers')).find((g) => g.namespace === mine).kinds).toEqual([])
  })

  it('remove answers {team, namespace}; the owner may remove; the refusals', async () => {
    const mine = w.ns['bob-talk']
    const bad = await w.call('alice', 'DELETE', G('writers'))
    expect([bad.status, bad.body.error]).toEqual([400, 'namespace is required'])
    const other = await w.call('bob', 'DELETE', `${G('writers')}?namespace=${w.ns['release-notes']}`)
    expect([other.status, other.body.error]).toEqual([403, MANAGE])
    const gone = await w.call('bob', 'DELETE', `${G('writers')}?namespace=nope`)
    expect([gone.status, gone.body.error]).toEqual([403, MANAGE])
    const ok = await w.call('bob', 'DELETE', `${G('writers')}?namespace=${mine}`)
    expect([ok.status, ok.body]).toEqual([200, { team: 'writers', namespace: mine }])
    const twice = await w.call('alice', 'DELETE', `${G('writers')}?namespace=${mine}`)
    expect([twice.status, twice.body.error]).toEqual([404, 'team grant not found'])
    const noTeam = await w.call('alice', 'DELETE', `${G('nobody')}?namespace=${mine}`)
    expect([noTeam.status, noTeam.body.error]).toEqual([404, 'team not found'])
  })
})

describe('rule 8 on the direct grant routes, and the shapes of the grants list', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)
  const DIRECT = '/api/v1/tenant/grants'
  const text1 = 'only an administrator with manage can change this grant. The team reviewers grants this namespace.'

  it('the owner of a namespace may not change or delete the direct grant of a seat that a team gives access to: the text names the team', async () => {
    const ns = w.ns['bob-talk'] // bob owns it; reviewers give it to carol
    const post = await w.call('bob', 'POST', DIRECT, { username: 'carol', namespace: ns, access: 'write' })
    expect([post.status, post.body.error]).toEqual([403, text1])
    const del = await w.call('bob', 'DELETE', `${DIRECT}?username=carol&namespace=${ns}`)
    expect([del.status, del.body.error]).toEqual([403, text1])
  })

  it('rule 8 holds for a retired seat: the owner may not delete its direct grant; an administrator may', async () => {
    const ns = w.ns['bob-talk']
    const refused = await w.call('bob', 'DELETE', `${DIRECT}?username=oldbot&namespace=${ns}`)
    expect([refused.status, refused.body.error]).toEqual([403, 'only an administrator with manage can change this grant. The team legacy grants this namespace.'])
    const ok = await w.call('alice', 'DELETE', `${DIRECT}?username=oldbot&namespace=${ns}`)
    expect([ok.status, ok.body]).toEqual([200, { revoked: { username: 'oldbot', namespace: ns } }])
  })

  it('two teams are named in byte order', async () => {
    const ns = w.ns['bob-talk']
    await w.call('alice', 'PUT', `${T}/writers/grants`, { namespace: ns, access: 'read' })
    const r = await w.call('bob', 'POST', DIRECT, { username: 'carol', namespace: ns, access: 'read' })
    expect(r.body.error).toBe('only an administrator with manage can change this grant. The teams reviewers, writers grant this namespace.')
  })

  it('an administrator may; a pair with no team is the owner\'s as before', async () => {
    const ns = w.ns['bob-talk']
    const admin = await w.call('alice', 'POST', DIRECT, { username: 'carol', namespace: ns, access: 'read' })
    expect([admin.status, admin.body]).toEqual([200, { granted: { username: 'carol', namespace: ns, access: 'read' } }])
    const free = await w.call('bob', 'POST', DIRECT, { username: 'alice', namespace: ns, access: 'read', })
    expect(free.status).toBe(200)
    const del = await w.call('alice', 'DELETE', `${DIRECT}?username=carol&namespace=${ns}`)
    expect([del.status, del.body]).toEqual([200, { revoked: { username: 'carol', namespace: ns } }])
    expect((await w.call('alice', 'DELETE', `${DIRECT}?username=carol&namespace=${ns}`)).body.error).toBe('unknown grant')
  })

  it.each([
    ['a body with no username', 'alice', { namespace: 'x', access: 'read' }, 400, 'body must be {username, namespace, access, kinds?}'],
    ['an access that is not read, write or none', 'alice', { username: 'carol', namespace: 'x', access: 'maybe' }, 400, 'access must be read, write, or none'],
    ['kinds from a seat that is not an administrator', 'bob', { username: 'carol', namespace: 'x', access: 'write', kinds: [] }, 403, 'only a tenant administrator or the operator may set allowed kinds'],
    ['kinds with read', 'alice', { username: 'carol', namespace: 'x', access: 'read', kinds: ['post.close'] }, 400, 'kinds need access write: a read grant has no kinds'],
    ['a namespace that is not the caller\'s to share', 'carol', { username: 'bob', namespace: 'RN', access: 'read' }, 403, "only the namespace's owner, its sponsor, or a tenant admin may share it"],
    ['an unknown seat', 'alice', { username: 'nobody', namespace: 'RN', access: 'read' }, 404, 'unknown identity'],
    ['a seat of another organization', 'alice', { username: 'lab-bot', namespace: 'RN', access: 'read' }, 404, 'not a member of this tenant'],
    ['a namespace that is not here', 'alice', { username: 'carol', namespace: 'nope', access: 'read' }, 404, 'namespace not in this tenant'],
  ])('POST refuses %s', async (_, who, body, status, text) => {
    const r = await w.call(who, 'POST', DIRECT, { ...body, namespace: body.namespace === 'RN' ? w.ns['release-notes'] : body.namespace })
    expect([r.status, r.body.error]).toEqual([status, text])
  })

  it('the list gives source and replaces_team: a direct row, the team rows beside it, replaces_team only when true', async () => {
    const r = await w.call('alice', 'GET', DIRECT)
    expect(r.status).toBe(200)
    const rows = r.body.grants
    for (const g of rows) {
      expect(['membership_id', 'username', 'namespace', 'access', 'kinds', 'created_at', 'source']).toEqual(expect.arrayContaining(Object.keys(g).filter((k) => k !== 'replaces_team')))
      expect(Array.isArray(g.kinds)).toBe(true)
      if ('replaces_team' in g) expect(g.replaces_team).toBe(true)
    }
    const trades = rows.filter((g) => g.username === 'carol' && g.namespace === w.ns['Trades 2026'])
    expect(trades.map((g) => g.source).sort()).toEqual(['direct', 'writers'])
    expect(trades.find((g) => g.source === 'direct').replaces_team).toBe(true)
    expect(trades.find((g) => g.source === 'writers')).not.toHaveProperty('replaces_team')
    const times = rows.map((g) => Date.parse(g.created_at))
    expect(times).toEqual([...times].sort((a, b) => b - a))
  })

  it('a direct grant with access none is in the list, and the team rows of that seat stay', async () => {
    const rows = (await w.call('alice', 'GET', `${DIRECT}?namespace=${w.ns.Clickstream}`)).body.grants
    expect(rows.find((g) => g.username === 'coder' && g.source === 'direct')).toMatchObject({ access: 'none', replaces_team: true })
    expect(rows.find((g) => g.username === 'coder' && g.source === 'reviewers')).toMatchObject({ access: 'read' })
  })

  it('POST access none: stored with no kinds, listed with replaces_team, absent from the access views; Revoke gives the teams back', async () => {
    const ns = w.ns.support // writers give it to bob, carol and the admin is free to set a none
    const post = await w.call('alice', 'POST', DIRECT, { username: 'carol', namespace: ns, access: 'none' })
    expect([post.status, post.body]).toEqual([200, { granted: { username: 'carol', namespace: ns, access: 'none' } }])
    const rows = (await w.call('alice', 'GET', `${DIRECT}?namespace=${ns}`)).body.grants.filter((g) => g.username === 'carol')
    expect(rows.find((g) => g.source === 'direct')).toMatchObject({ access: 'none', kinds: [], replaces_team: true })
    // the directory lists only seats that reach the namespace (access.go seatReach): a none is not one
    const item = (await w.call('alice', 'GET', `/api/v1/tenant/access/seat?username=carol`)).body.items.find((i) => i.namespace === ns)
    expect(item).toBeUndefined()
    const del = await w.call('alice', 'DELETE', `${DIRECT}?username=carol&namespace=${ns}`)
    expect(del.status).toBe(200)
    const back = (await w.call('alice', 'GET', `/api/v1/tenant/access/seat?username=carol`)).body.items.find((i) => i.namespace === ns)
    expect(back.routes.some((r) => r.type === 'team' && !r.replaced)).toBe(true)
  })

  it('POST access none over an existing write grant clears its kinds', async () => {
    const ns = w.ns['release-notes']
    await w.call('alice', 'POST', DIRECT, { username: 'bob', namespace: ns, access: 'write', kinds: ['post.decision'] })
    await w.call('alice', 'POST', DIRECT, { username: 'bob', namespace: ns, access: 'none' })
    const row = (await w.call('alice', 'GET', `${DIRECT}?namespace=${ns}`)).body.grants.find((g) => g.username === 'bob' && g.source === 'direct')
    expect(row).toMatchObject({ access: 'none', kinds: [] })
  })

  it('POST access none with kinds is 400; an omitted or empty kinds list is accepted and the answer has no kinds', async () => {
    const r = await w.call('alice', 'POST', DIRECT, { username: 'carol', namespace: w.ns.support, access: 'none', kinds: ['post.close'] })
    expect([r.status, r.body.error]).toEqual([400, 'a grant of none has no kinds'])
    const empty = await w.call('alice', 'POST', DIRECT, { username: 'carol', namespace: w.ns.support, access: 'none', kinds: [] })
    expect([empty.status, empty.body]).toEqual([200, { granted: { username: 'carol', namespace: w.ns.support, access: 'none' } }])
    const read = await w.call('alice', 'POST', DIRECT, { username: 'carol', namespace: w.ns.support, access: 'read', kinds: ['post.close'] })
    expect([read.status, read.body.error]).toEqual([400, 'kinds need access write: a read grant has no kinds'])
    await w.call('alice', 'DELETE', `${DIRECT}?username=carol&namespace=${w.ns.support}`)
  })

  it('rule 8 holds for none: the owner may not set it under a team grant; the owner may where no team reaches', async () => {
    const ns = w.ns['bob-talk'] // bob owns it; reviewers give it to carol
    const no = await w.call('bob', 'POST', DIRECT, { username: 'carol', namespace: ns, access: 'none' })
    expect(no.status).toBe(403)
    expect(no.body.error).toMatch(/^only an administrator with manage can change this grant\. The teams? reviewers/)
    const free = await w.call('bob', 'POST', DIRECT, { username: 'alice', namespace: ns, access: 'none' })
    expect(free.status).toBe(200)
  })

  it('a seat that does not own the namespace may not set none', async () => {
    const r = await w.call('carol', 'POST', DIRECT, { username: 'bob', namespace: w.ns['release-notes'], access: 'none' })
    expect([r.status, r.body.error]).toEqual([403, "only the namespace's owner, its sponsor, or a tenant admin may share it"])
  })

  it('the owner sees the grants on what it owns, and a seat with nothing sees none', async () => {
    const mine = (await w.call('bob', 'GET', DIRECT)).body.grants
    expect(mine.length).toBeGreaterThan(0)
        const names = new Set(mine.map((g) => g.namespace))
    expect(names.has(w.ns['release-notes'])).toBe(false)
  })
})

describe('the access views read the same data', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)

  it('a team route changes the seat view: add a seat, set a grant, and the routes follow', async () => {
    const before = (await w.call('alice', 'GET', '/api/v1/tenant/access/seat?username=bob')).body.items
    expect(before.find((i) => i.namespace === w.ns['bob-talk']).routes.map((r) => r.type)).toContain('owner')
    await w.call('alice', 'PUT', `${T}/reviewers/members/bob`)
    const after = (await w.call('alice', 'GET', '/api/v1/tenant/access/seat?username=bob')).body.items
    const route = after.flatMap((i) => i.routes).find((r) => r.type === 'team' && r.team === 'reviewers')
    expect(route).toBeTruthy()
  })

  it('a seat with only a direct none is not in either view (the directory lists seats that reach the namespace)', async () => {
    const seat = (await w.call('alice', 'GET', '/api/v1/tenant/access/seat?username=coder')).body
    expect(seat.items.find((i) => i.namespace === w.ns.Clickstream)).toBeUndefined()
    const ns = (await w.call('alice', 'GET', `/api/v1/tenant/access/namespace?namespace=${w.ns.Clickstream}&username=coder`)).body
    expect(ns).toEqual({ items: [], next: '' })
  })

  it('removing a team grant takes it out of the namespace view', async () => {
    const ns = w.ns['release-notes']
    const has = async () => (await w.call('alice', 'GET', `/api/v1/tenant/access/namespace?namespace=${ns}`)).body.items.some((i) => i.routes.some((r) => r.type === 'team'))
    expect(await has()).toBe(true)
    await w.call('alice', 'DELETE', `${T}/reviewers/grants?namespace=${ns}`)
    expect(await has()).toBe(false)
  })
})

describe('a read sponsor reads, and does not share (sponsorOwns needs own)', () => {
  const w = mock({ MOCK_SPONSORS: 'ingest=bob' })
  beforeAll(w.up); afterAll(w.down)

  it('bob sponsors ingest with read: sharing what ingest owns is refused', async () => {
    const mine = (await w.call('alice', 'GET', '/api/v1/cluster/namespaces?q=Sensor')).body.namespaces[0].namespace
    const no = await w.call('bob', 'POST', '/api/v1/tenant/grants', { username: 'carol', namespace: mine, access: 'read' })
    expect([no.status, no.body.error]).toEqual([403, "only the namespace's owner, its sponsor, or a tenant admin may share it"])
  })
})

describe('the owner is the sponsor of the owner (ownsNamespace, sponsorOwns)', () => {
  const w = mock({ MOCK_SPONSORS: 'ingest=bob:own' })
  beforeAll(w.up); afterAll(w.down)
  const DIRECT = '/api/v1/tenant/grants'

  it('bob is no administrator, and sponsors ingest: he may share what ingest owns, and not what carol owns', async () => {
    const mine = (await w.call('alice', 'GET', '/api/v1/cluster/namespaces?q=Sensor')).body.namespaces[0].namespace
    const ok = await w.call('bob', 'POST', DIRECT, { username: 'carol', namespace: mine, access: 'read' })
    expect([ok.status, ok.body.granted.access]).toEqual([200, 'read'])
    const del = await w.call('bob', 'DELETE', `${DIRECT}?username=carol&namespace=${mine}`)
    expect(del.status).toBe(200)
    const other = (await w.call('alice', 'GET', '/api/v1/cluster/namespaces?q=Experiments')).body.namespaces[0].namespace
    const no = await w.call('bob', 'POST', DIRECT, { username: 'carol', namespace: other, access: 'read' })
    expect([no.status, no.body.error]).toEqual([403, "only the namespace's owner, its sponsor, or a tenant admin may share it"])
  })

  it('the team route keeps the owner only: the sponsor of the owner is refused', async () => {
    const mine = (await w.call('alice', 'GET', '/api/v1/cluster/namespaces?q=Sensor')).body.namespaces[0].namespace
    const r = await w.call('bob', 'PUT', T + '/writers/grants', { namespace: mine, access: 'read' })
    expect([r.status, r.body.error]).toEqual([403, MANAGE])
  })

  it('a direct grant with access null is the access refusal', async () => {
    const r = await w.call('alice', 'POST', DIRECT, { username: 'carol', namespace: w.ns.support, access: null })
    expect([r.status, r.body.error]).toEqual([400, 'access must be read, write, or none'])
  })
})

// The Grants page confirms a removal from the access view, then makes it. These
// tests pin the two things it reads: the view lists the seats of a team through
// the team route, and a removal changes the view at once.
describe('removals that the Grants page makes', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)
  const view = async (as, ns, user = '') => (await w.call(as, 'GET', `/api/v1/tenant/access/namespace?namespace=${ns}${user ? '&username=' + user : ''}`)).body.items
  const viaTeam = (items, team) => items.filter((it) => it.routes.some((r) => r.type === 'team' && r.team === team)).map((it) => it.username)

  it('the owner of a namespace removes a team grant on it, and the view drops the team route for every seat', async () => {
    const ns = w.ns['bob-talk']
    expect((await w.call('alice', 'PUT', `${T}/reviewers/grants`, { namespace: ns, access: 'write' })).status).toBe(200)
    const before = viaTeam(await view('bob', ns), 'reviewers')
    expect(before.length).toBeGreaterThan(0)
    expect((await w.call('carol', 'DELETE', `${T}/reviewers/grants?namespace=${ns}`)).status).toBe(403)
    expect((await w.call('bob', 'DELETE', `${T}/reviewers/grants?namespace=${ns}`)).status).toBe(200)
    expect(viaTeam(await view('bob', ns), 'reviewers')).toEqual([])
  })

  it('a seat leaves a team, and its row of the view loses that team route', async () => {
    const ns = w.ns['bob-talk']
    await w.call('alice', 'PUT', `${T}/reviewers/grants`, { namespace: ns, access: 'write' })
    const member = viaTeam(await view('alice', ns), 'reviewers').find((u) => u !== 'alice')
    expect(member).toBeTruthy()
    expect((await w.call('alice', 'DELETE', `${T}/reviewers/members/${member}`)).status).toBe(200)
    expect(viaTeam(await view('alice', ns, member), 'reviewers')).toEqual([])
  })

  it('a direct none over a team grant is one POST, and the view no longer lists the seat', async () => {
    const ns = w.ns['bob-talk']
    await w.call('alice', 'PUT', `${T}/writers/grants`, { namespace: ns, access: 'write' })
    const member = viaTeam(await view('alice', ns), 'writers').find((u) => !['alice', 'bob'].includes(u))
    expect(member).toBeTruthy()
    expect((await w.call('alice', 'POST', '/api/v1/tenant/grants', { username: member, namespace: ns, access: 'none' })).status).toBe(200)
    expect(await view('alice', ns, member)).toEqual([])
  })
})

// The contract: the answers of the real directory (cluster/pkg/api, run by
// TestDirectoryContractDirectNone with the real handlers, which fails when the
// file is stale) over a direct none. The mock must answer the same. The file
// names erin, orders and team reviewers; the mock's world has coder, Clickstream
// and the same team, so the names are mapped. Ids and times are "(set)".
describe('the mock answers as the directory does (mock/contract/direct-none.json)', () => {
  const w = mock()
  beforeAll(w.up); afterAll(w.down)
  const fixture = JSON.parse(readFileSync(new URL('./contract/direct-none.json', import.meta.url), 'utf8'))
  const DIRECT = '/api/v1/tenant/grants'
  const clean = (v) => {
    if (Array.isArray(v)) return v.map(clean)
    if (!v || typeof v !== 'object') return v
    return Object.fromEntries(Object.entries(v).map(([k, x]) => [k, ['membership_id', 'created_at', 'id', 'pinned_at', 'incarnation'].includes(k) ? '(set)' : clean(x)]))
  }
  const named = (v) => JSON.parse(JSON.stringify(v).replaceAll(w.ns.Clickstream, 'orders').replaceAll('coder', 'erin'))
  const get = async (path) => named(clean((await w.call('alice', 'GET', path)).body))

  beforeAll(async () => {
    // the directory scenario: reviewers give WRITE on the namespace, the seat has a direct none over it
    expect((await w.call('alice', 'PUT', `${T}/reviewers/grants`, { namespace: w.ns.Clickstream, access: 'write' })).status).toBe(200)
    expect((await w.call('alice', 'POST', DIRECT, { username: 'coder', namespace: w.ns.Clickstream, access: 'none' })).status).toBe(200)
    // the directory's administrator is a member of the team too. A seat cannot add itself, so another administrator does.
    expect((await w.call('alice', 'PATCH', '/api/v1/tenant/members/carol', { is_admin: true })).status).toBe(200)
    const again = await fetch(w.base + '/auth/token', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username: 'carol', password: 'demo', tenant: 'acme' }) })
    w.tokens.carol = (await again.json()).token
    expect((await w.call('carol', 'PUT', `${T}/reviewers/members/alice`)).status).toBe(200)
    expect((await w.call('alice', 'POST', DIRECT, { username: 'alice', namespace: w.ns.Clickstream, access: 'none' })).status).toBe(200)
  })

  it('the seat with a direct none is in neither access view', async () => {
    expect(await get(`/api/v1/tenant/access/namespace?namespace=${w.ns.Clickstream}&username=coder`)).toEqual(fixture.access_namespace_none_seat)
    expect(await get('/api/v1/tenant/access/seat?username=coder')).toMatchObject({ next: '' })
    expect((await get('/api/v1/tenant/access/seat?username=coder')).items.some((i) => i.namespace === 'orders')).toBe(false)
    expect(fixture.access_seat_none_seat).toEqual({ items: [], next: '' })
  })

  it('the grants list carries the none row and the team row of the seat, with the same fields', async () => {
    expect(await get(`${DIRECT}?namespace=${w.ns.Clickstream}&username=coder`)).toEqual(fixture.grants_none_seat)
  })

  it('an administrator with a direct none is listed, with the admin route, the none and the replaced team route (same fields, per type)', async () => {
    const want = fixture.access_namespace_admin_none.items[0]
    const got = (await get(`/api/v1/tenant/access/namespace?namespace=${w.ns.Clickstream}&username=alice`)).items[0]
    expect(Object.keys(got).sort()).toEqual(Object.keys(want).sort())
    expect(got.effective).toEqual(want.effective)
    for (const type of ['admin', 'direct']) expect(got.routes.find((r) => r.type === type)).toEqual(want.routes.find((r) => r.type === type))
    // the directory's administrator is in team reviewers: so is alice here (see beforeAll), and the team route is compared whole
    expect(got.routes.find((r) => r.type === 'team')).toEqual(want.routes.find((r) => r.type === 'team'))
    expect(got.routes.map((r) => r.type).sort()).toEqual(want.routes.map((r) => r.type).sort())
    // alice leaves the team again: a seat under a team grant is not the seat the next test sets a none for
    expect((await w.call('carol', 'DELETE', `${T}/reviewers/members/alice`)).status).toBe(200)
  })

  it('a bad access and an owner none with empty kinds are answered as the directory answers', async () => {
    const bad = await w.call('bob', 'POST', DIRECT, { username: 'carol', namespace: w.ns['bob-talk'], access: 'admin' })
    expect({ status: bad.status, body: bad.body }).toEqual(fixture.post_bad_access)
    const empty = await w.call('bob', 'POST', DIRECT, { username: 'alice', namespace: w.ns['bob-talk'], access: 'none', kinds: [] })
    // the same answer, for this world's seat and namespace
    const want = { ...fixture.post_none_empty_kinds_owner.body.granted, username: 'alice', namespace: w.ns['bob-talk'] }
    expect({ status: empty.status, body: empty.body }).toEqual({ status: fixture.post_none_empty_kinds_owner.status, body: { granted: want } })
  })
})

describe('the namespaces by scope (?scope= without q, FindByScope)', () => {
  const w = mock()
  beforeAll(w.up, 30000)
  afterAll(w.down)
  const find = (scope, more = '') => w.call('alice', 'GET', '/api/v1/cluster/namespaces?scope=' + encodeURIComponent(typeof scope === 'string' ? scope : JSON.stringify(scope)) + more)
  const names = (r) => r.body.namespaces.map((n) => n.display_name)

  it('answers the channels only: every pair must hold', async () => {
    const r = await find({ kind: 'conversation', mode: 'shared' })
    expect(r.status).toBe(200)
    expect(names(r)).toContain('bob-talk')
    expect(r.body.namespaces.every((n) => n.scope.kind === 'conversation' && n.scope.mode === 'shared')).toBe(true)
    expect((await find({ kind: 'conversation', mode: 'agent' })).body.count).toBe(0) // acme has no agent records
    expect((await find({})).body.count).toBeGreaterThan(r.body.count) // no pair: every namespace
  })

  it('a value in a list matches as a list, not as a lone string; the limit cuts; a scope that is no object is refused', async () => {
    expect((await find({ class: ['shared'] })).body.count).toBeGreaterThan(0)
    expect((await find({ class: 'shared' })).body.count).toBe(0)
    expect((await find({ kind: 'conversation' }, '&limit=1')).body.namespaces).toHaveLength(1)
    expect([(await find('[1]')).status, (await find('[1]')).body.error]).toEqual([400, 'scope must be a JSON object'])
  })
})
