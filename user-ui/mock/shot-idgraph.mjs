#!/usr/bin/env node
// shot-idgraph.mjs: screenshots of home's Identity graph in its layouts,
// against the dev mock. DEV-ONLY (playwright is a dev dependency). It
// starts, and stops, only its own servers, all on 127.0.0.1.
//
//   node mock/shot-idgraph.mjs <outDir> [layout ...]
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
//
// alice (an administrator of acme) opens the Identity graph. The layout is
// set the way a viewer's choice is kept: in the browser's storage, under
// the key IdentityGraph reads. For each of dark and light at 1440 px, and
// at 400 px: one picture per layout, then one with a team folded, one with
// a seat's trace, and the team "Show in graph" view.
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const LAYOUTS = process.argv.slice(3).length ? process.argv.slice(3) : ['layered', 'tree', 'radial', 'concentric', 'force', 'circle', 'grid']
const HOST = '127.0.0.1'
const PORTS = { home: 5304, dir: 9304 }
const at = (port, p = '/') => `http://${HOST}:${port}${p}`
const KEY = 'statefs-home:identity-graph:alice'
const TEAM_KEY = 'statefs-home:team-graph:alice'
mkdirSync(out, { recursive: true })

const kids = []
const run = (args, env) => kids.push(spawn('node', args, { env: { ...process.env, MOCK_HOST: HOST, ...env }, stdio: 'ignore' }))
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
process.on('exit', () => kids.forEach((k) => k.kill()))

const button = (page, name, exact = true) => page.getByRole('button', { name, exact })

async function signIn(page) {
  await page.goto(at(PORTS.home))
  await page.getByPlaceholder('username').fill('alice')
  await page.getByPlaceholder('password').fill('demo')
  await button(page, 'Sign in').click()
  await button(page, 'Continue').click({ timeout: 3000 }).catch(() => {})
  await page.getByText('Connected').first().waitFor({ state: 'attached' })
}

async function section(page, name) {
  const menu = page.getByRole('button', { name: new RegExp('^' + name) }).first()
  if (!(await menu.isVisible().catch(() => false))) await page.getByRole('button', { name: /menu|navigation/i }).first().click()
  await menu.click()
}

async function openGraph(page) {
  await section(page, 'Identity graph')
  await page.waitForTimeout(1400)
}

run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir) })
run(['node_modules/vite/bin/vite.js', '--host', HOST, '--port', String(PORTS.home), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.dir, '/healthz'))
await wait(at(PORTS.home))

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
for (const [width, size] of [[1440, 'wide'], [400, 'phone']]) {
  for (const scheme of ['dark', 'light']) {
    const tag = `${size}-${scheme}`
    const context = await browser.newContext({ viewport: { width, height: width > 800 ? 900 : 820 }, deviceScaleFactor: 2, colorScheme: scheme })
    await context.addInitScript((t) => localStorage.setItem('statefs.console.theme', t), scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${tag}.png`) })
    await signIn(page)
    const layouts = size === 'phone' ? LAYOUTS.slice(0, 3) : LAYOUTS
    for (const layout of layouts) {
      await page.evaluate(([k, l]) => localStorage.setItem(k, JSON.stringify({ layout: l })), [KEY, layout])
      await page.reload()
      await page.getByText('Connected').first().waitFor({ state: 'attached' })
      await openGraph(page)
      await shot(`idgraph-${layout}`)
    }
    if (size === 'wide') {
      const fold = page.getByRole('button', { name: 'Fold writers' })
      if (await fold.count()) {
        await fold.first().click()
        await page.waitForTimeout(1200)
        await shot('idgraph-folded-team')
      }
      const carol = page.getByText('carol', { exact: true }).first()
      if (await carol.count()) {
        await carol.hover()
        await page.waitForTimeout(500)
        await shot('idgraph-trace-carol')
      }
    }
    // The team "Show in graph" view, in the layered and radial layouts.
    for (const layout of size === 'wide' ? ['layered', 'radial'] : ['radial']) {
      await page.evaluate(([k, l]) => localStorage.setItem(k, JSON.stringify({ layout: l })), [TEAM_KEY, layout])
      await page.reload()
      await page.getByText('Connected').first().waitFor({ state: 'attached' })
      await section(page, 'Teams')
      await page.getByText('reviewers', { exact: true }).first().click()
      await button(page, 'Show in graph').click()
      await page.getByText(/Centred on the team/).waitFor()
      // On a phone the team's inspector is a window over the page; close
      // it, as a person does, to see the graph under it.
      if (size === 'phone') await page.getByRole('button', { name: /^close/i }).last().click().catch(() => {})
      await page.waitForTimeout(1400)
      await shot(`teamgraph-${layout}`)
    }
    await context.close()
  }
}
await browser.close()
process.exit(0)
