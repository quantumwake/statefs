#!/usr/bin/env node
// shot-grants-list.mjs: screenshots of the Grants list, against the dev mock,
// from the BUILT console (vite preview of dist/): the filters set (source and
// access chips) with a sort, a row open; a filter that hides everything, with
// Clear filters; a row after an action, in the place it had, marked Changed,
// with the result line.
// DEV-ONLY (playwright is a dev dependency). It starts, and stops, only its
// own servers, all on 127.0.0.1. The mock restarts for each size and theme, so
// each set starts from the same grants.
//
//   npm run build && node mock/shot-grants-list.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5305, dir: 9305 }
const at = (port, p = '/') => `http://${HOST}:${port}${p}`
mkdirSync(out, { recursive: true })

const kids = []
const run = (args, env) => { const k = spawn('node', args, { env: { ...process.env, MOCK_HOST: HOST, ...env }, stdio: 'ignore' }); kids.push(k); return k }
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
process.on('exit', () => kids.forEach((k) => k.kill()))

const button = (page, name, exact = true) => page.getByRole('button', { name, exact })
const accept = (page) => page.getByRole('button', { name: /^(Accept|OK|Yes|Confirm)/i }).click()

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

// sortBy: a click on the header of the column, as often as asked (the second
// click reverses). A stacked table (a phone) has no header: the sort select and
// the direction button do the same.
async function sortBy(page, column, clicks) {
  const header = page.getByRole('button', { name: new RegExp('^Sort by ' + column, 'i') })
  if (await header.isVisible().catch(() => false)) { for (let i = 0; i < clicks; i++) await header.click(); return }
  await page.locator('select').filter({ has: page.locator('option[value="' + column + '"]') }).selectOption(column)
  if (clicks > 1) await page.getByRole('button', { name: /^(Ascending|Descending)$/ }).click()
}

run(['node_modules/vite/bin/vite.js', 'preview', '--host', HOST, '--port', String(PORTS.home), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.home))

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
for (const [width, size] of [[1440, 'wide'], [400, 'phone']]) {
  for (const scheme of ['dark', 'light']) {
    const tag = `${size}-${scheme}`
    const dir = run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir) })
    await wait(at(PORTS.dir, '/healthz'))
    const context = await browser.newContext({ viewport: { width, height: width > 800 ? 900 : 820 }, deviceScaleFactor: 2, colorScheme: scheme, reducedMotion: 'reduce' })
    await context.addInitScript((t) => localStorage.setItem('statefs.console.theme', t), scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${tag}.png`) })
    const chip = (group, name) => page.getByRole('group', { name: group }).getByRole('button', { name: new RegExp('^' + name) }).click()

    await signIn(page, 'alice')
    await section(page, 'Grants')
    await page.getByRole('group', { name: 'Source' }).waitFor()
    await page.getByRole('button', { name: /^carol on / }).first().waitFor()

    // filters and a sort: the grants that team reviewers gives or that a direct grant replaces, by access, highest first
    await chip('Source', 'team reviewers')
    await sortBy(page, 'access', 2)
    await page.getByRole('button', { name: /^carol on / }).first().click()
    await page.waitForTimeout(300)
    await shot('30-grants-filters-sort')
    console.log(tag, page.url())

    // a filter that hides everything
    await chip('Access', 'No access')
    await chip('Source', 'Teams')
    await page.getByText('No grant matches these filters.').waitFor()
    await shot('31-grants-filters-empty')
    await page.getByRole('button', { name: 'Clear filters' }).click()

    // after an action: the row keeps its place, is marked, and shows the result line
    await sortBy(page, 'access', 1)
    const team = page.getByRole('row').filter({ hasText: /^carol/ }).filter({ hasText: /Team reviewers/ }).filter({ hasNotText: 'release-notes' }).first().getByRole('button', { name: /^carol on / })
    await team.waitFor()
    if ((await team.getAttribute('aria-expanded')) !== 'true') await team.click()
    await button(page, 'No access for carol here').click()
    await accept(page)
    await page.getByRole('status').getByText(/carol now has a direct no-access grant/).waitFor()
    await page.waitForTimeout(500)
    await shot('32-grants-after-action-in-place')

    await context.close()
    dir.kill()
    await new Promise((r) => setTimeout(r, 300))
  }
}
await browser.close()
process.exit(0)
