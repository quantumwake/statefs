#!/usr/bin/env node
// shot-members.mjs: screenshots of the Members list, against the dev mock
// with a fleet of sponsored seats (MOCK_FLEET), from the BUILT console (vite
// preview of dist/): the people first with a count of the seats each sponsors,
// one group open; People only (one click); one sponsor's agents, which sit at
// the top level and name their sponsor; a group open and a seat in it open.
// DEV-ONLY (playwright is a dev dependency). It starts, and stops, only its
// own servers, all on 127.0.0.1. The mock restarts for each size and theme, so
// each set starts from the same grants.
//
//   npm run build && node mock/shot-members.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5306, dir: 9306 }
const at = (port, p = '/') => `http://${HOST}:${port}${p}`
mkdirSync(out, { recursive: true })

const kids = []
const run = (args, env) => { const k = spawn('node', args, { env: { ...process.env, MOCK_HOST: HOST, ...env }, stdio: 'ignore' }); kids.push(k); return k }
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

run(['node_modules/vite/bin/vite.js', 'preview', '--host', HOST, '--port', String(PORTS.home), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.home))

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
try {
  for (const [width, size] of [[1440, 'wide'], [400, 'phone']]) {
    for (const scheme of ['dark', 'light']) {
      const tag = `${size}-${scheme}`
      const dir = run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir), MOCK_FLEET: '40' })
      await wait(at(PORTS.dir, '/healthz'))
      const context = await browser.newContext({ viewport: { width, height: width > 800 ? 900 : 820 }, deviceScaleFactor: 2, colorScheme: scheme, reducedMotion: 'reduce' })
      await context.addInitScript((t) => localStorage.setItem('statefs.console.theme', t), scheme === 'dark' ? 'graphite' : 'light')
      const page = await context.newPage()
      const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${tag}.png`) })
      const chip = (group, name) => page.getByRole('group', { name: group }).getByRole('button', { name: new RegExp('^' + name) }).click()

      await signIn(page, 'alice')
      await section(page, 'Members')
      await page.getByRole('group', { name: 'Kind' }).waitFor()

      // the people first; bob's seats open under him
      await page.getByRole('button', { name: /sponsored by bob/ }).click()
      await page.waitForTimeout(300)
      await shot('40-members-grouped')
      console.log(tag, page.url())

      // People only: one click
      await chip('Kind', 'People')
      await page.waitForTimeout(300)
      await shot('41-members-people')

      // alice's agents: their sponsor is filtered out, so each names her
      await chip('Kind', 'Agents')
      await page.locator('select').filter({ has: page.locator('option[value="alice"]') }).selectOption('alice')
      await page.waitForTimeout(300)
      await shot('42-members-agents-of-alice')
      console.log(tag, page.url())

      // back to all: alice's group open, coder's group in it open, and a seat in that open
      await page.getByRole('button', { name: 'Clear filters' }).click()
      await page.getByRole('button', { name: /sponsored by Alice Moreau/ }).click()
      await page.getByRole('button', { name: /sponsored by coder/ }).click()
      await page.getByRole('list', { name: 'Sponsored by coder' }).getByRole('button', { name: /^agent-/ }).first().click()
      await page.getByRole('button', { name: /^coder/ }).scrollIntoViewIfNeeded()
      await page.waitForTimeout(500)
      await shot('43-members-nested-open')

      await context.close()
      dir.kill()
      await new Promise((r) => setTimeout(r, 300))
    }
  }
  await browser.close()
} finally { kids.forEach((k) => k.kill()) }
process.exit(0)
