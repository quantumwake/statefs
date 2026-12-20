#!/usr/bin/env node
// shot-grants-remove.mjs: screenshots of the ways to take access away on the
// Grants page, against the dev mock, from the BUILT console (vite preview of
// dist/): a row that a team gives, open with its actions; the confirm of each
// action with its effective result; a direct grant over a team grant, before
// and after Revoke; the "Shared with" row of a namespace with the same actions (the result line stays on the page; access goes up).
// DEV-ONLY (playwright is a dev dependency). It starts, and stops, only its
// own servers, all on 127.0.0.1. The mock restarts for each size and theme, so
// each set starts from the same grants.
//
//   npm run build && node mock/shot-grants-remove.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5304, dir: 9304 }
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

    await signIn(page, 'alice')
    await section(page, 'Grants')
    // a row that a team gives (carol, team reviewers, not on release-notes)
    const teamRow = page.getByRole('row').filter({ hasText: /^carol/ }).filter({ hasText: /Team reviewers/ }).filter({ hasNotText: 'release-notes' }).first().getByRole('button', { name: /^carol on / })
    await teamRow.waitFor()
    await teamRow.click()
    await button(page, 'No access for carol here').waitFor()
    await shot('20-remove-team-row-actions')
    const ask = async (name, text, file) => {
      await button(page, name).click()
      await page.getByText(text).first().waitFor()
      await shot(file)
      await page.keyboard.press('Escape')
      await page.getByRole('dialog').waitFor({ state: 'detached' }).catch(() => {})
    }
    await ask('No access for carol here', /carol loses access|carol keeps/, '21-remove-confirm-none')
    const grantButton = page.getByRole('button', { name: /^Remove the grant of team reviewers on/ }).first()
    await grantButton.click()
    await page.getByText(/It ends for \d+ seats? in the team/).waitFor()
    await shot('22-remove-confirm-team-grant')
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: /^Remove carol from team reviewers/ }).first().click()
    await page.getByText(/This changes every namespace that the team grants/).waitFor()
    await shot('23-remove-confirm-seat')
    await page.keyboard.press('Escape')
    // a direct grant over a team grant (carol, release-notes): before and after Revoke
    const direct = page.getByRole('row').filter({ hasText: /^carol/ }).filter({ hasText: 'release-notes' }).first().getByRole('button', { name: /^carol on / })
    await direct.click()
    await button(page, 'Revoke').last().waitFor()
    await shot('24-remove-direct-over-team-row')
    await button(page, 'Revoke').last().click()
    await page.getByText(/more than now/).waitFor()
    await shot('25-remove-revoke-confirm-up')
    await accept(page)
    await page.getByRole('status').getByText(/no longer has a direct grant here/).waitFor()
    await page.waitForTimeout(500)
    await shot('26-remove-revoke-after')
    // the same actions in the namespace's open area: "Shared with" on support (carol, from team writers)
    await section(page, 'Namespaces')
    const space = page.getByRole('button', { name: /^support/ }).first()
    await space.waitFor()
    await space.click()
    const shared = page.getByText('Shared with').first()
    await shared.waitFor()
    await button(page, 'No access for carol here').first().waitFor()
    await button(page, 'No access for carol here').first().evaluate((el) => el.closest('[id^="shared-"]').scrollIntoView({ block: 'center' }))
    await page.waitForTimeout(300)
    await shot('27-remove-namespace-shared-with')
    // and in a member's open row, "Granted": carol (team rows and a direct row over a team grant)
    await section(page, 'Members')
    await page.getByRole('button', { name: /^carol/ }).first().click()
    const granted = page.getByText(/^Granted/).first()
    await granted.waitFor()
    await granted.scrollIntoViewIfNeeded()
    await button(page, 'No access for carol here').first().waitFor()
    await button(page, 'No access for carol here').first().evaluate((el) => el.closest('[id^="granted-"]').scrollIntoView({ block: 'center' }))
    await page.waitForTimeout(300)
    await shot('28-remove-member-granted')
    await context.close()
    dir.kill()
    await new Promise((r) => setTimeout(r, 500))
  }
}
await browser.close()
process.exit(0)
