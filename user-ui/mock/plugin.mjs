#!/usr/bin/env node
// mock/plugin.mjs — a DEV-ONLY fake plugin service for the Plugins section
// (docs/user-console-plugins.md), for screenshots and click-throughs. It
// serves the description of a chat gateway (src/test/pluginFixtures.js) and
// keeps its state in memory. Not a service: it checks only that a Bearer
// is present, and answers CORS for any origin.
//
//   MOCK_PLUGIN_PORT   the port (default 9151)
//   POST /__state      {state: disconnected|connected|paused, links: [...],
//                      fail: true|false, finishDelayMs: n} sets what GET
//                      /v1/chat answers (fail: a 502), for a screenshot run
//   MOCK_PLUGIN_KIND   chat (default), relay, or hosted: which description to
//                      serve. hosted has an install action (Add to Slack)
//                      and a fake authorize page, /fake-slack/authorize,
//                      that redirects back to home with ?plugin=slack&finish=
//                      <handle> (or result=cancelled|error&code=); home then
//                      calls POST /v1/slack/install/finish {finish: handle}
//                      talk: hosted, plus people and link permissions
//                      (version 3): the connect calls, the people, the
//                      Slack user search, and the permissions of each
//                      link. instruct: talk, plus a permission with
//                      sub-permissions (a preview)
import http from 'node:http'
import { CHAT, RELAY, HOSTED, TALK, INSTRUCT, POSTS } from '../src/test/pluginFixtures.js'

const PORT = Number(process.env.MOCK_PLUGIN_PORT || 9151)
const kind = process.env.MOCK_PLUGIN_KIND || 'chat'
const relay = kind === 'relay'
const instruct = kind === 'instruct'
const talk = kind === 'talk' || instruct
const hosted = kind === 'hosted' || talk
const V = hosted ? '/v1/slack' : '/v1/chat' // the service's own path prefix
const HOME = process.env.MOCK_HOME_URL || 'http://localhost:5184'
const rooms = [{ id: 'C1', name: '#general', member: true }, { id: 'C2', name: '#design', member: true }, { id: 'C3', name: '#support', member: false }, { id: 'C4', name: '#help', member: true }]
let st = { state: 'disconnected', team_name: hosted ? 'acme.slack.com' : 'acme.chat.example.com', links: [], fail: false, finishDelayMs: 0 }
let handle = '' // the one pending finish handle
// talk: the Slack people, who connected, and the permissions of each link.
const users = [
  { slack_user: 'U07DANA', name: 'Dana', real_name: 'Dana Smith' }, { slack_user: 'U08EVE', name: 'Eve', real_name: 'Eve Park' },
  { slack_user: 'U09ANN', name: 'Ann', real_name: 'Ann Lee' }, { slack_user: 'U10DAN', name: 'Dan', real_name: 'Dan Ito' },
]
let people = [{ slack_user: 'U08EVE', name: 'Eve', member: 'eve', connected_at: '2026-12-12T09:30:00Z' }, { slack_user: 'U10DAN', name: 'Dan', member: 'mallory', connected_at: '2026-12-13T08:00:00Z' }]
const PERM_ITEMS = (instruct ? INSTRUCT : TALK).link_permissions.items.map((i) => i.name)
const by = { changed_by: 'alice', changed_at: '2026-12-13T09:00:00Z' }
const eve = { slack_user: 'U08EVE', member: 'eve' }
const perms = new Map([['support', {
  talk: { mode: 'selected', users: [eve, { slack_user: 'U09ANN', member: null }, { slack_user: 'U10DAN', member: 'dan' }], ...by },
  approve: { mode: 'selected', users: [eve], ...by },
  ...(instruct ? { talk: { mode: 'selected', users: [{ slack_user: 'U09ANN', member: null }], ...by }, approve: { mode: 'nobody', users: [] }, instruct: { mode: 'selected', users: [eve, { slack_user: 'U10DAN', member: 'mallory' }], ...by }, merge: { mode: 'selected', users: [eve], ...by } } : {}),
}]])
const connectedTo = (id) => people.find((x) => x.slack_user === id)?.member || null
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

const send = (res, code, body) => {
  res.writeHead(code, { 'Content-Type': 'application/json', 'Access-Control-Allow-Origin': '*', 'Access-Control-Allow-Headers': 'Authorization, Content-Type', 'Access-Control-Allow-Methods': 'GET, POST, PUT, DELETE, OPTIONS' })
  res.end(body === undefined ? '' : JSON.stringify(body))
}
const body = (req) => new Promise((ok) => { let b = ''; req.on('data', (c) => { b += c }); req.on('end', () => ok(b ? JSON.parse(b) : {})) })

http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://x')
  const p = url.pathname
  const M = req.method
  if (M === 'OPTIONS') return send(res, 204)
  if (p === '/v1/plugin') return send(res, 200, relay ? RELAY : instruct ? INSTRUCT : talk ? { ...TALK, out_kinds: POSTS.out_kinds, out_kinds_default: POSTS.out_kinds_default } : hosted ? HOSTED : CHAT)
  if (p === '/__state' && M === 'POST') { st = { ...st, ...(await body(req)) }; return send(res, 200, st) }
  // The fake authorize page: what the service's real one does after Allow or
  // Cancel is a redirect back to home. ?result=connected|cancelled|error&code=
  // Allowed (connected) does not connect: it answers a finish handle, and
  // home's finish call does.
  if (p === '/fake-slack/authorize') {
    const result = url.searchParams.get('result') || 'connected'
    handle = result === 'connected' ? 'fin_' + Math.random().toString(36).slice(2) : ''
    const back = new URLSearchParams(handle ? { plugin: 'slack', finish: handle } : { plugin: 'slack', result })
    if (!handle && url.searchParams.get('code')) back.set('code', url.searchParams.get('code'))
    res.writeHead(302, { Location: `${HOME}/?${back}` })
    return res.end()
  }
  if (!/^Bearer \S+/.test(req.headers.authorization || '')) return send(res, 401, { error: 'sign in', code: 'unauthorized' })
  if (hosted && p === '/v1/slack/install' && M === 'POST') {
    const b = await body(req)
    if (!b.enroll_url || !b.username) return send(res, 400, { error: 'bad request', code: 'bad_request' })
    return send(res, 200, { authorize_url: 'https://slack.com/oauth/v2/authorize?client_id=mock&state=mock' })
  }
  if (hosted && p === '/v1/slack/install/finish' && M === 'POST') {
    const b = await body(req)
    if (st.finishDelayMs) await sleep(st.finishDelayMs)
    if (!handle || b.finish !== handle) return send(res, 400, { error: 'that install finished or expired', code: 'finish_expired' })
    handle = ''
    st = { ...st, state: 'connected' }
    return send(res, 200, { connected: true, team_name: st.team_name })
  }
  if (p === V && M === 'GET' && st.fail) return send(res, 502, { error: 'the gateway is restarting', code: 'internal' })
  if (p === V && M === 'GET') return send(res, 200, st.state === 'disconnected' ? { connected: false } : { connected: true, ...st })
  if (p === V + '/connect' && M === 'POST') { st.state = 'connected'; return send(res, 200, { connected: true, team_name: st.team_name }) }
  if (p === V + '/reconnect' && M === 'POST') { st.state = 'connected'; return send(res, 200, { connected: true }) }
  if (p === V && M === 'DELETE') { st = { ...st, state: 'disconnected', links: [] }; return send(res, 204) }
  if (p === V + '/rooms' || p === V + '/channels') return send(res, 200, rooms)
  if (p === V + '/links' && M === 'POST') {
    const b = await body(req)
    const room = rooms.find((r) => r.id === b.channel)
    const refused = room && !room.member
    const had = st.links.findIndex((l) => l.conversation === b.conversation)
    if (had >= 0) st.links.splice(had, 1)
    st.links.splice(had >= 0 ? had : st.links.length, 0, { kinds: b.kinds || [], conversation: b.conversation, conversation_id: b.conversation_id, channel: b.channel, channel_name: room?.name, state: refused ? 'refused' : 'running', reason: refused ? 'not_member' : '' })
    return send(res, 200, { state: refused ? 'refused' : 'running', reason: refused ? 'not_member' : '' })
  }
  const one = new RegExp('^' + V + '/links/([^/]+)$').exec(p)
  if (one && M === 'DELETE') { st.links = st.links.filter((l) => l.conversation !== decodeURIComponent(one[1])); return send(res, 204) }
  if (talk && p === '/v1/slack/people/lookup' && M === 'POST') {
    const b = await body(req)
    if (b.code === 'expired-code-0000000') return send(res, 410, { error: 'gone', code: 'code_expired' })
    return send(res, 200, { slack_user: 'U07DANA', name: 'Dana', team: 'T1', team_name: 'Acme', organization: 'acme', member: 'alice', expires_at: new Date(Date.now() + 6e5).toISOString() })
  }
  if (talk && p === '/v1/slack/people' && M === 'POST') {
    people = [...people.filter((x) => x.slack_user !== 'U07DANA'), { slack_user: 'U07DANA', name: 'Dana', member: 'alice', connected_at: new Date().toISOString() }]
    return send(res, 200, { slack_user: 'U07DANA', member: 'alice' })
  }
  if (talk && p === '/v1/slack/people' && M === 'GET') return send(res, 200, people)
  const person = /^\/v1\/slack\/people\/([A-Z0-9]+)$/.exec(p)
  if (talk && person && M === 'DELETE') { people = people.filter((x) => x.slack_user !== person[1]); return send(res, 204) }
  if (talk && p === '/v1/slack/users') {
    const q = (url.searchParams.get('q') || '').toLowerCase()
    return send(res, 200, users.filter((u) => u.name.toLowerCase().includes(q) || u.real_name.toLowerCase().includes(q)).map((u) => ({ ...u, member: connectedTo(u.slack_user) })))
  }
  if (talk && /^\/v1\/slack\/links\/[^/]+\/users$/.test(p)) {
    const q = (url.searchParams.get('q') || '').toLowerCase()
    return send(res, 200, { users: users.filter((u) => u.name.toLowerCase().includes(q) || u.real_name.toLowerCase().includes(q)).map((u) => ({ ...u, member: connectedTo(u.slack_user) })), loading: false })
  }
  const perm = /^\/v1\/slack\/links\/([^/]+)\/permissions$/.exec(p)
  if (talk && perm && M === 'GET') {
    const name = (id) => users.find((u) => u.slack_user === id)?.name || id
    const full = (t) => ({ ...t, users: (t.users || []).map((u) => ({ ...u, name: name(u.slack_user), connected: connectedTo(u.slack_user) })) })
    const link = perms.get(perm[1]) || {}
    return send(res, 200, Object.fromEntries(PERM_ITEMS.map((n) => [n, full(link[n] || { mode: 'nobody', users: [] })])))
  }
  if (talk && perm && M === 'PUT') {
    const b = await body(req)
    perms.set(perm[1], Object.fromEntries(PERM_ITEMS.map((n) => [n, { mode: b[n]?.mode || 'nobody', users: b[n]?.users || [], changed_by: 'alice', changed_at: new Date().toISOString() }])))
    return send(res, 200, {})
  }
  if (p === '/v1/relay') return send(res, 200, { connected: false })
  return send(res, 404, { error: 'no such route in the mock', code: 'not_found' })
}).listen(PORT, () => console.log(`mock plugin on :${PORT}`))
