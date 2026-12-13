#!/usr/bin/env node
// mock/screenshots.mjs — screenshots of the Plugins section, light and
// dark, against the dev mocks. DEV-ONLY (playwright is a dev dependency).
// It starts, and stops, only what it starts: the mock directory, two mock
// plugin services (a hosted chat service with Add to Slack and a webhook
// relay: two descriptions, one console) and Vite's dev server.
//
//   node mock/screenshots.mjs [outDir]       default ../docs/images/user-console-plugins
//   PLAYWRIGHT_CHROMIUM=<path>               a browser binary, when playwright's own is not installed
//   SHOT_VITE_PORT=5184                      the dev server's port
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

const out = path.resolve(process.argv[2] || '../docs/images/user-console-plugins')
const VITE = Number(process.env.SHOT_VITE_PORT || 5184)
const DIR = 9150, CHAT = 9151, RELAY = 9152
mkdirSync(out, { recursive: true })

const kids = []
const run = (cmd, args, env) => { const c = spawn(cmd, args, { env: { ...process.env, ...env }, stdio: 'ignore' }); kids.push(c); return c }
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }

run('node', ['mock/server.mjs'], { MOCK_PORT: DIR, MOCK_PLUGINS: `http://localhost:${CHAT},http://localhost:${RELAY}` })
run('node', ['mock/plugin.mjs'], { MOCK_PLUGIN_PORT: CHAT, MOCK_PLUGIN_KIND: 'hosted', MOCK_HOME_URL: `http://localhost:${VITE}` })
run('node', ['mock/plugin.mjs'], { MOCK_PLUGIN_PORT: RELAY, MOCK_PLUGIN_KIND: 'relay' })
run('npx', ['vite', '--port', String(VITE), '--strictPort'], { CLUSTER_PROXY: `http://localhost:${DIR}` })
const stop = () => kids.forEach((k) => k.kill())
process.on('exit', stop)

const setState = (s) => fetch(`http://localhost:${CHAT}/__state`, { method: 'POST', body: JSON.stringify(s) })
const LINKS = [
  { conversation: 'support', channel: 'C4', channel_name: '#help', state: 'running', reason: '' },
  { conversation: 'design-review', channel: 'C2', channel_name: '#design', state: 'running', reason: '' },
]

try {
  await Promise.all([wait(`http://localhost:${DIR}/api/v1/version`), wait(`http://localhost:${CHAT}/v1/plugin`), wait(`http://localhost:${VITE}/`)])
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
  for (const scheme of ['light', 'dark']) {
    const context = await browser.newContext({ viewport: { width: 1280, height: 860 }, colorScheme: scheme })
    await context.addInitScript((t) => { try { localStorage.setItem('statefs.console.theme', t) } catch { /* private window */ } }, scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${scheme}.png`) })
    // Add to Slack goes to slack.com; the fake authorize page stands in for
    // it: the mock plugin's /fake-slack/authorize, which redirects back home.
    let result = 'connected'
    await page.route('https://slack.com/**', (route) => route.fulfill({ status: 302, headers: { Location: `http://localhost:${CHAT}/fake-slack/authorize?result=${result}` } }))
    await setState({ state: 'disconnected', links: [], fail: false, finishDelayMs: 0 })
    await page.goto(`http://localhost:${VITE}/`)
    await page.getByPlaceholder('username').fill('alice')
    await page.getByPlaceholder('password').fill('demo')
    await page.getByRole('button', { name: 'Sign in' }).click()
    await page.getByRole('button', { name: 'Continue' }).click({ timeout: 3000 }).catch(() => {})
    await page.waitForSelector('text=Plugins')
    await page.getByRole('button', { name: /Plugins/ }).first().click()
    await page.waitForSelector('text=Webhook relay')
    await page.waitForTimeout(600)
    await shot('1-list')

    await page.getByRole('button', { name: 'Open' }).first().click()
    await page.getByRole('button', { name: 'Add to Slack' }).waitFor()
    await shot('2-not-connected')

    await page.getByRole('button', { name: 'Use your own Slack app' }).click()
    await page.waitForSelector('text=Create the Slack app')
    await shot('3-advanced')

    // Add to Slack; once the member exists (after the first install),
    // home asks before it reuses it, and the admin confirms.
    const addToSlack = async () => {
      await page.getByRole('button', { name: 'Add to Slack' }).click()
      await page.getByRole('button', { name: 'Confirm' }).click({ timeout: 1500 }).catch(() => {})
    }

    // Cancelled: the admin clicks Add to Slack, then Cancel in Slack.
    result = 'cancelled'
    await page.getByRole('button', { name: 'Use your own Slack app' }).click()
    await addToSlack()
    await page.waitForSelector('text=You did not allow statefs in Slack')
    await page.waitForTimeout(400)
    await shot('4-returned-cancelled')

    // Allowed: back home with ?finish=<handle>. home calls the finish step
    // (held 3 s by the mock, to show it), then reads the state.
    result = 'connected'
    await setState({ finishDelayMs: 3000 })
    await addToSlack()
    await page.waitForSelector('text=Finishing the install')
    await page.waitForTimeout(300)
    await shot('5-finishing')
    await page.waitForSelector('text=Finished for acme.slack.com', { timeout: 10000 })
    await page.waitForTimeout(400)
    await shot('6-finished')
    await setState({ finishDelayMs: 0 })

    await setState({ state: 'connected', links: LINKS })
    await page.getByRole('button', { name: 'All plugins' }).click()
    await page.getByRole('button', { name: 'Open' }).first().click()
    await page.waitForSelector('text=support → #help')
    await page.waitForTimeout(500)
    await shot('7-connected')

    // Show a channel: find the statefs channel by name (searched on the
    // server), pick it (by id), and a Slack channel the bot has not joined,
    // to show the refusal's words.
    await page.getByLabel('Find a channel').fill('release')
    await page.waitForSelector('text=1 shown')
    const [channel, room] = await page.locator('select').all()
    await channel.selectOption({ label: 'release-notes' })
    await room.selectOption({ label: '#support (not joined yet)' })
    await shot('8-show-a-channel')
    await page.getByRole('button', { name: 'Show a channel' }).click()
    await page.waitForSelector('text=Not shown yet')
    await shot('9-channel-refused')

    await setState({ state: 'paused', links: LINKS })
    await page.getByRole('button', { name: 'All plugins' }).click()
    await page.getByRole('button', { name: 'Open' }).first().click()
    await page.waitForSelector('text=Reconnect')
    await shot('10-paused')

    // The state cannot be read: the error and Retry, and no Connect.
    await setState({ fail: true })
    await page.getByRole('button', { name: 'All plugins' }).click()
    await page.getByRole('button', { name: 'Open' }).first().click()
    await page.getByRole('button', { name: 'Retry' }).waitFor()
    await page.waitForTimeout(300)
    await shot('11-state-error')
    await setState({ fail: false })
    await page.context().close()
  }
  await browser.close()
} finally { stop() }
