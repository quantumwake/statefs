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
import http from 'node:http'
import { CHAT, RELAY, HOSTED } from '../src/test/pluginFixtures.js'

const PORT = Number(process.env.MOCK_PLUGIN_PORT || 9151)
const kind = process.env.MOCK_PLUGIN_KIND || 'chat'
const relay = kind === 'relay'
const hosted = kind === 'hosted'
const V = hosted ? '/v1/slack' : '/v1/chat' // the service's own path prefix
const HOME = process.env.MOCK_HOME_URL || 'http://localhost:5184'
const rooms = [{ id: 'C1', name: '#general', member: true }, { id: 'C2', name: '#design', member: true }, { id: 'C3', name: '#support', member: false }, { id: 'C4', name: '#help', member: true }]
let st = { state: 'disconnected', team_name: hosted ? 'acme.slack.com' : 'acme.chat.example.com', links: [], fail: false, finishDelayMs: 0 }
let handle = '' // the one pending finish handle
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
  if (p === '/v1/plugin') return send(res, 200, relay ? RELAY : hosted ? HOSTED : CHAT)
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
    st.links.push({ conversation: b.conversation, conversation_id: b.conversation_id, channel: b.channel, channel_name: room?.name, state: refused ? 'refused' : 'running', reason: refused ? 'not_member' : '' })
    return send(res, 200, { state: refused ? 'refused' : 'running', reason: refused ? 'not_member' : '' })
  }
  const one = new RegExp('^' + V + '/links/([^/]+)$').exec(p)
  if (one && M === 'DELETE') { st.links = st.links.filter((l) => l.conversation !== decodeURIComponent(one[1])); return send(res, 204) }
  if (p === '/v1/relay') return send(res, 200, { connected: false })
  return send(res, 404, { error: 'no such route in the mock', code: 'not_found' })
}).listen(PORT, () => console.log(`mock plugin on :${PORT}`))
