// shot-talk.mjs: people and link permissions (description version 3,
// SPEC-0005 of statefs-slack), light and dark, against the dev mocks: the
// connect card a person sees from a Slack link, Connected, a link's Talk
// setting with selected people, and the People panel.
// DEV-ONLY (playwright is a dev dependency).
//   node mock/shot-talk.mjs [outDir]   default ../docs/images/user-console-plugins
//   MOCK_PLUGIN_KIND=instruct node mock/shot-talk.mjs <outDir>   the preview with
//   sub-permissions
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

const out = path.resolve(process.argv[2] || '../docs/images/user-console-plugins')
const VITE = 5195, DIR = 9170, GW = 9171
mkdirSync(out, { recursive: true })
const kids = []
const run = (cmd, args, env) => { const c = spawn(cmd, args, { env: { ...process.env, ...env }, stdio: 'ignore' }); kids.push(c); return c }
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
run('node', ['mock/server.mjs'], { MOCK_PORT: DIR, MOCK_PLUGINS: `http://localhost:${GW}` })
run('node', ['mock/plugin.mjs'], { MOCK_PLUGIN_PORT: GW, MOCK_PLUGIN_KIND: process.env.MOCK_PLUGIN_KIND || 'talk', MOCK_HOME_URL: `http://localhost:${VITE}` })
run('npx', ['vite', '--port', String(VITE), '--strictPort'], { CLUSTER_PROXY: `http://localhost:${DIR}` })
process.on('exit', () => kids.forEach((k) => k.kill()))
const setState = (s) => fetch(`http://localhost:${GW}/__state`, { method: 'POST', body: JSON.stringify(s) })
try {
  await Promise.all([wait(`http://localhost:${DIR}/api/v1/version`), wait(`http://localhost:${GW}/v1/plugin`), wait(`http://localhost:${VITE}/`)])
  await setState({ state: 'connected', links: [{ conversation: 'support', channel: 'C4', channel_name: '#help', state: 'running', reason: '' }] })
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
  for (const scheme of ['light', 'dark']) {
    const context = await browser.newContext({ viewport: { width: 1280, height: 860 }, colorScheme: scheme })
    await context.addInitScript((t) => { try { localStorage.setItem('statefs.console.theme', t) } catch { /* private window */ } }, scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${scheme}.png`) })
    // The link from /statefs connect: home holds the code, signs in, then
    // shows the card.
    await page.goto(`http://localhost:${VITE}/plugins/slack/connect#code=c0de_ABCDEFGHIJKLMNOP&org=acme`)
    await page.getByPlaceholder('username').fill('alice')
    await page.getByPlaceholder('password').fill('demo')
    await page.getByRole('button', { name: 'Sign in' }).click()
    await page.getByRole('button', { name: 'Continue' }).click({ timeout: 3000 }).catch(() => {})
    await page.waitForSelector('text=Connect the Slack user')
    if (page.url().includes('#')) throw new Error('the code is still in the address')
    await page.waitForTimeout(300)
    await shot('13-connect')
    await page.getByRole('button', { name: 'Connect', exact: true }).click()
    await page.waitForSelector('text=is connected to your account')
    await shot('14-connected')

    await page.getByRole('button', { name: 'Go to my organization' }).click()
    await page.getByRole('button', { name: /Plugins/ }).first().click()
    await page.getByRole('button', { name: 'Open' }).first().click()
    await page.getByRole('button', { name: 'Permissions' }).click()
    await page.getByRole('columnheader', { name: 'Talk' }).waitFor()
    await page.getByLabel('Add a person').fill('da')
    await page.waitForSelector('text=Dana Smith', { timeout: 3000 }).catch(() => {})
    await page.waitForTimeout(500)
    await shot('15-talk')
    await page.getByText(/^People ·/).scrollIntoViewIfNeeded()
    await page.waitForTimeout(300)
    await shot('16-people')
    await context.close()
  }
  await browser.close()
} finally { kids.forEach((k) => k.kill()) }
