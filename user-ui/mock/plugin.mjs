#!/usr/bin/env node
// mock/plugin.mjs — a DEV-ONLY fake plugin service for the Plugins section
// (docs/user-console-plugins.md), for screenshots and click-throughs. It
// serves the description of a chat gateway (src/test/pluginFixtures.js) and
// keeps its state in memory. Not a service: it checks only that a Bearer
// is present, and answers CORS for any origin.
//
//   MOCK_PLUGIN_PORT   the port (default 9151)
//   POST /__state      {state: disconnected|connected|paused, links: [...]}
//                      sets what GET /v1/chat answers, for a screenshot run
//   MOCK_PLUGIN_KIND   chat (default) or relay: which description to serve
import http from 'node:http'
import { CHAT, RELAY } from '../src/test/pluginFixtures.js'

const PORT = Number(process.env.MOCK_PLUGIN_PORT || 9151)
const relay = process.env.MOCK_PLUGIN_KIND === 'relay'
const rooms = [{ id: 'C1', name: '#general', member: true }, { id: 'C2', name: '#design', member: true }, { id: 'C3', name: '#support', member: false }, { id: 'C4', name: '#help', member: true }]
let st = { state: 'disconnected', team_name: 'acme.chat.example.com', links: [] }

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
  if (p === '/v1/plugin') return send(res, 200, relay ? RELAY : CHAT)
  if (p === '/__state' && M === 'POST') { st = { ...st, ...(await body(req)) }; return send(res, 200, st) }
  if (!/^Bearer \S+/.test(req.headers.authorization || '')) return send(res, 401, { error: 'sign in', code: 'unauthorized' })
  if (p === '/v1/chat' && M === 'GET') return send(res, 200, st.state === 'disconnected' ? { connected: false } : { connected: true, ...st })
  if (p === '/v1/chat/connect' && M === 'POST') { st.state = 'connected'; return send(res, 200, { connected: true, team_name: st.team_name }) }
  if (p === '/v1/chat/reconnect' && M === 'POST') { st.state = 'connected'; return send(res, 200, { connected: true }) }
  if (p === '/v1/chat' && M === 'DELETE') { st = { ...st, state: 'disconnected', links: [] }; return send(res, 204) }
  if (p === '/v1/chat/rooms') return send(res, 200, rooms)
  if (p === '/v1/chat/links' && M === 'POST') {
    const b = await body(req)
    const room = rooms.find((r) => r.id === b.channel)
    const refused = room && !room.member
    st.links.push({ conversation: b.conversation, channel: b.channel, channel_name: room?.name, state: refused ? 'refused' : 'running', reason: refused ? 'not_member' : '' })
    return send(res, 200, { state: refused ? 'refused' : 'running', reason: refused ? 'not_member' : '' })
  }
  const one = /^\/v1\/chat\/links\/([^/]+)$/.exec(p)
  if (one && M === 'DELETE') { st.links = st.links.filter((l) => l.conversation !== decodeURIComponent(one[1])); return send(res, 204) }
  if (p === '/v1/relay') return send(res, 200, { connected: false })
  return send(res, 404, { error: 'no such route in the mock', code: 'not_found' })
}).listen(PORT, () => console.log(`mock plugin on :${PORT}`))
