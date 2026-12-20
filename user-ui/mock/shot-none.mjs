#!/usr/bin/env node
// shot-none.mjs: screenshots of a direct grant of access none in home, against
// the dev mock, from the BUILT console (vite preview of dist/): the grant
// window with "No access" offered (and chosen), the Grants page with a none
// row, the access paths of a seat with a none (a line of the list: the
// directory does not list such a seat, so there is no graph edge), and the
// confirm of Revoke on a none (read from the grants list).
// DEV-ONLY (playwright is a dev dependency). It starts, and stops, only its
// own servers, all on 127.0.0.1.
//
//   npm run build && node mock/shot-none.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5303, dir: 9303 }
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

async function fresh(page) {
  await page.reload()
  await page.getByText('Connected').first().waitFor({ state: 'attached' })
}

const grantRow = (page, who, ns) => page.getByRole('button', { name: new RegExp('^' + who) }).filter({ hasText: ns }).first()

async function changeGrant(page, who, ns) {
  await fresh(page)
  await section(page, 'Grants')
  const row = grantRow(page, who, ns)
  await row.waitFor()
  await row.click()
  await button(page, 'Change').click()
  await page.getByText(/^Now:/).waitFor()
  await page.getByRole('radio', { name: /No access/ }).waitFor()
}

run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir) })
run(['node_modules/vite/bin/vite.js', 'preview', '--host', HOST, '--port', String(PORTS.home), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.dir, '/healthz'))
await wait(at(PORTS.home))

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
for (const [width, size] of [[1440, 'wide'], [400, 'phone']]) {
  for (const scheme of ['dark', 'light']) {
    const tag = `${size}-${scheme}`
    const context = await browser.newContext({ viewport: { width, height: width > 800 ? 900 : 820 }, deviceScaleFactor: 2, colorScheme: scheme, reducedMotion: 'reduce' })
    await context.addInitScript((t) => localStorage.setItem('statefs.console.theme', t), scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${tag}.png`) })

    await signIn(page, 'alice')
    // the Grants page: coder has a direct none over the team reviewers on Clickstream
    await section(page, 'Grants')
    await grantRow(page, 'coder', 'Clickstream').waitFor()
    await grantRow(page, 'coder', 'Clickstream').click()
    await page.getByText('Direct, replaces team reviewers').first().waitFor()
    await shot('10-none-grants-page')
    // the window, opened on the none that coder has
    await changeGrant(page, 'coder', 'Clickstream')
    await shot('11-none-dialog-chosen')
    await page.keyboard.press('Escape')
    // the window for carol, who has a team grant: "No access" is offered, not chosen
    await changeGrant(page, 'carol', 'bob-talk')
    await shot('12-none-dialog-offered')
    await button(page, 'Save').waitFor()
    await page.getByRole('radio', { name: /No access/ }).check()
    await page.getByText(/can no longer read or write/).waitFor()
    await shot('13-none-dialog-chosen-carol')
    await page.keyboard.press('Escape')
    // the access paths of coder
    await fresh(page)
    await section(page, 'Members')
    await page.getByRole('button', { name: /^coder/ }).first().click()
    await page.getByText(/^Access paths/i).first().click().catch(() => {})
    await page.getByText('No access: a direct none over team reviewers').first().waitFor()
    await page.getByText('No access: a direct none over team reviewers').first().scrollIntoViewIfNeeded()
    await shot('14-none-access-paths')
    await page.keyboard.press('Escape')
    // Revoke of the none: the confirm says what the team gives (the biggest step up)
    await fresh(page)
    await section(page, 'Grants')
    await grantRow(page, 'coder', 'Clickstream').click()
    await button(page, 'Revoke').click()
    await page.getByText(/coder gets read access through team reviewers \(more than now\)/).waitFor()
    await shot('16-none-revoke-confirm')
    await context.close()
  }
}
await browser.close()
process.exit(0)
