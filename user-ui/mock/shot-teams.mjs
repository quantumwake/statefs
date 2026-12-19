#!/usr/bin/env node
// shot-teams.mjs: screenshots of the teams of home (RFC-0039 U1 to U3)
// against the dev mock, from the BUILT console (vite preview of dist/).
// DEV-ONLY (playwright is a dev dependency). It starts, and stops, only its
// own servers, all on 127.0.0.1.
//
//   npm run build && node mock/shot-teams.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
//
// For each of light and dark, at 1440 px and at 400 px: the Teams page, a
// team open under its row (then two teams open), the window of a team, the window of a team grant, the Grants page,
// the grant window of a seat that a team gives access to (its source, and
// what a direct grant loses), a refusal of the directory, and the member
// with its teams.
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5302, dir: 9302 }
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

// grantRow: the row of the Grants page for a seat and a namespace. The row is a button;
// a click opens it, and Change is in the open row.
const grantRow = (page, who, ns) => page.getByRole('button', { name: new RegExp('^' + who) }).filter({ hasText: ns }).first()

async function changeGrant(page, who, ns) {
  await fresh(page) // no other row is open, so there is one Change button
  await section(page, 'Grants')
  const row = grantRow(page, who, ns)
  await row.waitFor()
  await row.click()
  await button(page, 'Change').click()
  await page.getByText(/^Now:/).waitFor()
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

    // An administrator.
    await signIn(page, 'alice')
    await section(page, 'Teams')
    await page.getByText('reviewers', { exact: true }).first().waitFor()
    await shot('01-teams-page')
    await page.getByText('reviewers', { exact: true }).first().click()
    await page.getByText(/^Seats · /).first().waitFor()
    await shot('02-team-reviewers')
    // a second team opens too: both stay open
    await page.getByText('writers', { exact: true }).first().click()
    await page.getByText(/^Seats · /).nth(1).waitFor()
    await shot('02b-two-teams-open')
    await page.getByText('writers', { exact: true }).first().click()
    await button(page, 'Show namespaces').click()
    await page.getByText(/The namespaces that the team reviewers/).waitFor()
    await shot('02c-team-namespaces')
    await fresh(page)
    await section(page, 'Teams')
    await page.getByText('reviewers', { exact: true }).first().click()
    await button(page, 'Show in graph').click()
    await page.getByText(/Centred on the team/).waitFor()
    await page.waitForTimeout(900)
    await shot('02d-team-graph')
    await fresh(page)
    await section(page, 'Teams')
    await page.getByText('reviewers', { exact: true }).first().click()
    await page.getByText(/^Seats · /).first().waitFor()
    await page.getByRole('button', { name: 'Set a grant' }).click()
    await page.getByText(/Choose the namespace/).waitFor()
    await page.getByRole('dialog').last().getByRole('button', { name: /^release-notes/ }).first().click()
    await page.getByText(/What can the seats in reviewers do/).waitFor()
    await page.getByText(/Result:/).waitFor()
    await shot('03-team-grant-dialog')
    await page.keyboard.press('Escape')
    await fresh(page)
    await section(page, 'Teams')
    await button(page, 'New team').click()
    await page.getByPlaceholder('reviewers').fill('ops')
    await shot('04-team-dialog')
    await page.keyboard.press('Escape')

    await fresh(page)
    await section(page, 'Grants')
    await grantRow(page, 'carol', 'support').waitFor()
    await shot('05-grants-page')
    // carol: only the team reviewers gives her the decisions on bob-talk; a grant of her own would take them.
    await changeGrant(page, 'carol', 'bob-talk')
    await page.getByText(/is in the team reviewers/).waitFor()
    await page.getByText(/can no longer/).waitFor()
    await shot('06-grant-dialog-loses')
    await page.keyboard.press('Escape')
    // carol: only the team writers gives her access on support.
    await changeGrant(page, 'carol', 'support')
    await shot('07-grant-dialog-team-source')
    await page.keyboard.press('Escape')

    await fresh(page)
    await section(page, 'Members')
    await page.getByText('carol', { exact: true }).first().click()
    await page.getByRole('button', { name: 'writers', exact: true }).waitFor()
    await shot('08-member-teams')
    await page.close()

    // bob owns bob-talk but is not an administrator: the directory refuses a
    // grant of his over what the team reviewers gives.
    const bob = await context.newPage()
    await signIn(bob, 'bob')
    // the Grants page does not offer Change on this pair to an owner (rule 8):
    // the way left is Share with a member, and the directory refuses the save.
    await section(bob, 'Namespaces')
    await bob.getByPlaceholder('Search by name, tag or id').first().fill('bob-talk')
    await bob.getByText('bob-talk', { exact: true }).first().click()
    await button(bob, 'Share with a member').click()
    // opened from its row, the namespace is already chosen: the dialog starts at the seat
    await bob.getByText('Not chosen').first().waitFor()
    await bob.getByRole('checkbox', { name: /^coder/ }).check()
    await button(bob, 'Next').click()
    await bob.getByText(/^Now:/).waitFor()
    await button(bob, 'Save').click()
    await bob.getByRole('alert').first().waitFor()
    await bob.screenshot({ path: path.join(out, `09-refusal-${tag}.png`) })
    await context.close()
  }
}
await browser.close()
process.exit(0)
