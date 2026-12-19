#!/usr/bin/env node
// shot-lists.mjs: screenshots of the lists of home that open in place: a click
// on a row opens it under the row. Against the dev mock, from the BUILT console
// (vite preview of dist/). DEV-ONLY (playwright is a dev dependency). It starts,
// and stops, only its own servers, all on 127.0.0.1.
//
//   npm run build && node mock/shot-lists.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
//
// For each of light and dark, at 1440 px and at 400 px: Members, Credentials,
// Sessions, Invitations, Enrollment, Grants, Namespaces and the Overview, each
// with one item open, and Members and Namespaces with two open. Motion is off
// (reducedMotion), so a picture never shows a chevron half turned.
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5303, dir: 9303, plugin: 9304 }
const at = (port, p = '/') => `http://${HOST}:${port}${p}`
mkdirSync(out, { recursive: true })

const kids = []
const run = (args, env) => kids.push(spawn('node', args, { env: { ...process.env, MOCK_HOST: HOST, ...env }, stdio: 'ignore' }))
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
process.on('exit', () => kids.forEach((k) => k.kill()))

const button = (page, name, exact = true) => page.getByRole('button', { name, exact })

async function signIn(page, user) {
  await page.goto(at(PORTS.home))
  await page.getByPlaceholder('username').fill(user)
  await page.getByPlaceholder('password').fill('demo')
  await button(page, 'Sign in').click()
  if (user === 'alice') await button(page, 'Continue').click({ timeout: 3000 }).catch(() => {})
  await page.getByText('Connected').first().waitFor({ state: 'attached' })
}

async function section(page, name) {
  const menu = page.getByRole('button', { name: new RegExp('^' + name) }).first()
  if (!(await menu.isVisible().catch(() => false))) await page.getByRole('button', { name: /menu|navigation/i }).first().click()
  await menu.click()
}

// fresh: the page again, with nothing selected (the inspector closed).
async function fresh(page) {
  await page.reload()
  await page.getByText('Connected').first().waitFor({ state: 'attached' })
}

run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir), MOCK_PLUGINS: at(PORTS.plugin, '') })
run(['mock/plugin.mjs'], { MOCK_PLUGIN_PORT: String(PORTS.plugin), MOCK_PLUGIN_KIND: 'talk', MOCK_HOME_URL: at(PORTS.home, '') })
run(['node_modules/vite/bin/vite.js', 'preview', '--host', HOST, '--port', String(PORTS.home), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.dir, '/healthz'))
await wait(at(PORTS.plugin, '/v1/plugin'))
await fetch(at(PORTS.plugin, '/__state'), { method: 'POST', body: JSON.stringify({ state: 'connected', links: [{ conversation: 'support', channel: 'C4', channel_name: '#help', state: 'running', reason: '' }] }) })
await wait(at(PORTS.home))


// opened: click a row by its text and wait for its details (a button in them).
async function opened(page, text, waitFor) {
  const row = page.getByRole('button', { name: text }).first()
  await row.click()
  await page.getByRole('button', { name: waitFor }).first().waitFor({ timeout: 8000 }).catch(() => {})
  await page.waitForTimeout(300)
  return row
}

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
for (const [width, size] of [[1440, 'wide'], [400, 'phone']]) {
  for (const scheme of ['dark', 'light']) {
    const tag = `${size}-${scheme}`
    const context = await browser.newContext({ viewport: { width, height: width > 800 ? 900 : 820 }, deviceScaleFactor: 2, colorScheme: scheme, reducedMotion: 'reduce' })
    await context.addInitScript((t) => localStorage.setItem('statefs.console.theme', t), scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${tag}.png`) })
    await signIn(page, 'alice')

    await section(page, 'Overview')
    await page.getByText('Get started').waitFor()
    await page.waitForTimeout(600)
    await shot('01-overview')
    await page.getByRole('button', { name: /^release-notes/ }).first().click().catch(() => {})
    await page.waitForTimeout(400)
    await shot('01b-overview-namespace-open')

    await fresh(page); await section(page, 'Members')
    await opened(page, /^carol/, 'Add a grant')
    await shot('02-members-open')
    await opened(page, /^coder/, 'Enrollment URL')
    await shot('02b-members-two-open')

    await fresh(page); await section(page, 'Credentials')
    await page.getByRole('list', { name: 'Credentials' }).getByRole('button').first().click()
    await page.waitForTimeout(400)
    // A session that the credential minted opens in the card, under its own row.
    await page.getByRole('button', { name: /until/ }).first().click().catch(() => {})
    await page.waitForTimeout(400)
    await shot('03-credentials-open')

    await fresh(page); await section(page, 'Sessions')
    await page.getByRole('button', { name: /until/ }).first().click()
    await page.waitForTimeout(400)
    await shot('04-sessions-open')

    await fresh(page); await section(page, 'Invitations')
    await page.getByRole('button', { name: /dana@example.com/ }).first().click()
    await page.waitForTimeout(300)
    await shot('05-invitations-open')

    await fresh(page); await section(page, 'Enrollment')
    await page.getByRole('button', { name: /^scout/ }).first().click()
    await page.waitForTimeout(300)
    await shot('06-enrollment-open')

    await fresh(page); await section(page, 'Grants')
    await page.getByRole('button', { name: /^carol/ }).first().click()
    await page.waitForTimeout(400)
    await shot('07-grants-open')

    await fresh(page); await section(page, 'Namespaces')
    await opened(page, /^release-notes/, 'Query')
    await shot('08-namespaces-open')
    await opened(page, /^support/, 'Query')
    await shot('08b-namespaces-two-open')

    await fresh(page); await section(page, 'Plugins')
    await page.getByRole('button', { name: /Open plugin|^Slack|^Talk/ }).first().waitFor().catch(() => {})
    const plugin = page.getByRole('list', { name: 'Plugins' }).getByRole('button').first()
    await plugin.click()
    await page.getByRole('button', { name: 'Open plugin' }).waitFor()
    await page.waitForTimeout(500)
    await shot('09-plugins-open')
    await page.getByRole('button', { name: 'Open plugin' }).click()
    await page.getByText(/^People ·/).waitFor()
    await page.getByRole('list', { name: 'People' }).getByRole('button').first().click()
    await page.getByText(/^People ·/).scrollIntoViewIfNeeded()
    await page.waitForTimeout(500)
    await shot('09b-plugin-page-person-open')
    await page.getByRole('list', { name: 'Links' }).getByRole('button').first().click().catch(() => {})
    await page.waitForTimeout(700)
    await shot('09c-plugin-page-link-open')
    await context.close()
  }
}
await browser.close()
process.exit(0)
