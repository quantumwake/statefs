#!/usr/bin/env node
// shot-kinds.mjs: screenshots of the limit screens (RFC-0035 §4.7) of the two
// consoles, light and dark, at desktop width and at 400 px, against the dev
// mocks. DEV-ONLY (playwright is a dev dependency). It starts, and stops,
// only its own servers, all on 127.0.0.1.
//
//   node mock/shot-kinds.mjs <outDir> [home|ops]
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const only = process.argv[3] || ''
const HOST = '127.0.0.1'
const PORTS = { home: 5297, homeDir: 9297, failDir: 9298, fail: 5298, ops: 5299, opsDir: 9299 }
const at = (port, p = '/') => `http://${HOST}:${port}${p}`
const WIDTHS = { desktop: { width: 1280, height: 860 }, phone: { width: 400, height: 820 } }
mkdirSync(out, { recursive: true })

const kids = []
const run = (args, env, cwd = '.') => kids.push(spawn('node', args, { cwd, env: { ...process.env, MOCK_HOST: HOST, ...env }, stdio: 'ignore' }))
const vite = (port, dir, cwd) => run(['node_modules/vite/bin/vite.js', '--host', HOST, '--port', String(port), '--strictPort'], { CLUSTER_PROXY: at(dir, '') }, cwd)
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
process.on('exit', () => kids.forEach((k) => k.kill()))

const button = (page, name, exact = true) => page.getByRole('button', { name, exact })

async function signIn(page, port, user) {
  await page.goto(at(port))
  await page.getByPlaceholder('username').fill(user)
  await page.getByPlaceholder('password').fill('demo')
  await button(page, 'Sign in').click()
  // alice has two organizations: choose acme.
  if (user === 'alice') await button(page, 'Continue').click({ timeout: 3000 }).catch(() => {})
  await page.getByText('Connected').first().waitFor({ state: 'attached' })
}

async function section(page, name) {
  const menu = page.getByRole('button', { name: new RegExp('^' + name) }).first()
  if (!(await menu.isVisible().catch(() => false))) await page.getByRole('button', { name: /menu|navigation/i }).first().click()
  await menu.click()
}

async function openNamespace(page, name) {
  await page.locator('[data-window-id="inspector"] button[aria-label*="lose"], button[aria-label^="Close"]').first().click({ timeout: 800 }).catch(() => {})
  await section(page, 'Namespaces')
  await page.getByPlaceholder('Search by name, tag or id').first().fill(name)
  await page.getByText(name, { exact: true }).first().click()
  await page.getByText('Allowed kinds').first().waitFor()
  await page.getByText('Allowed kinds').first().scrollIntoViewIfNeeded()
}

const dialog = (page) => page.getByRole('dialog')
const bottom = (page) => dialog(page).locator('.overflow-y-auto').first().evaluate((e) => { e.scrollTop = e.scrollHeight })
const pick = (page, type, who) => page.getByRole('radio', { name: `${type}: ${who}`, exact: true }).check()

async function admin(page, shot) {
  // The section, then the rules dialog: choose, check, turn off.
  await openNamespace(page, 'release-notes')
  await page.getByText('Change the limits').scrollIntoViewIfNeeded()
  await shot('01-section-administrator')
  await button(page, 'Change the limits').click()
  await page.getByText('For each type of post').waitFor()
  await shot('02-limits-choose')
  await button(page, 'How it works').click()
  await shot('03-limits-how-it-works')
  await bottom(page)
  await shot('04-limits-choose-end')
  await page.getByPlaceholder('post.deploy').fill('post deploy')
  await button(page, 'Add this type').click()
  await bottom(page)
  await shot('05-limits-wrong-name')
  await pick(page, 'Claim work', 'Only accounts that I choose')
  await pick(page, 'Ask to merge', 'Nobody')
  await button(page, 'Continue').click()
  await shot('06-limits-check')
  await button(page, 'Back').click()
  await page.getByRole('switch', { name: /Limit what can be posted/ }).click()
  await button(page, 'Continue').click()
  await shot('07-limits-turn-off')
  await button(page, 'Cancel').click({ timeout: 500 }).catch(() => page.keyboard.press('Escape'))

  // A channel with no limits: turn them on, with the recommended choices.
  await openNamespace(page, 'support')
  await page.getByText('Set limits').scrollIntoViewIfNeeded()
  await shot('08-section-no-limits')
  await button(page, 'Set limits').click()
  await page.getByRole('switch', { name: /Limit what can be posted/ }).waitFor()
  await shot('09-limits-off')
  await page.getByRole('switch', { name: /Limit what can be posted/ }).click()
  await button(page, 'Continue').click()
  await shot('10-limits-turn-on')
  await page.keyboard.press('Escape')

  // One account.
  await page.keyboard.press('Escape')
  await page.locator('button[aria-label^="Close"]').first().click({ timeout: 800 }).catch(() => {})
  await section(page, 'Grants')
  await page.getByText('release-notes').first().waitFor()
  await shot('11-grants')
  const row = (who, where) => page.getByRole('row').filter({ hasText: who }).filter({ hasText: where })
  await row('coder', 'release-notes').getByRole('button', { name: 'Change' }).click()
  await page.getByText('Allow more types of posts for this account', { exact: true }).waitFor()
  await shot('12-account')
  await bottom(page)
  await shot('13-account-end')
  await button(page, 'Change the limits of this channel').click()
  await page.getByRole('switch', { name: /Limit what can be posted/ }).waitFor()
  await dialog(page).locator('.overflow-y-auto:has(table)').last().evaluate((e) => { e.scrollTop = e.querySelector('table').offsetTop + 300 })
  await shot('13a-account-limits')
  await button(page, 'Back to the access').click()
  await dialog(page).getByRole('radio', { name: 'Read', exact: true }).check()
  await shot('13b-account-read-loses')
  await dialog(page).getByRole('radio', { name: 'Read and write', exact: true }).check()
  await dialog(page).getByRole('checkbox', { name: 'Approve requests' }).click()
  await button(page, 'Save').click()
  await shot('14-account-agent-decides')
  await page.keyboard.press('Escape')
  await row('bob', 'support').getByRole('button', { name: 'Change' }).click()
  await page.getByText('This channel has no limits').waitFor()
  await shot('15-account-no-limits')
  await page.keyboard.press('Escape')
}

const create = async (page, shot) => {
  await section(page, 'Namespaces')
  await page.getByRole('button', { name: /New namespace/ }).first().click()
  await page.getByText('Conversation channel').click()
  await page.getByPlaceholder('design-review').fill('release-2')
  await shot('16-create')
  await page.getByRole('switch', { name: /Limit what can be posted/ }).click()
  await page.getByRole('img').first().scrollIntoViewIfNeeded()
  await shot('17-create-with-limits')
  await bottom(page)
  await shot('18-create-with-limits-end')
}

async function failing(page, shot) {
  await create(page, async () => {})
  await button(page, 'Create').click()
  await page.getByText('exists, but it has no limits yet').waitFor()
  await shot('19-create-limits-not-set')
}

async function owner(page, shot) {
  await openNamespace(page, 'bob-talk')
  await page.getByText('Only an administrator can change this.').scrollIntoViewIfNeeded()
  await shot('20-section-owner')
  await button(page, 'change').first().click()
  await page.getByText('Only an administrator can allow more types of posts.').waitFor()
  await shot('21-account-owner')
}

async function viewer(page, shot) {
  await openNamespace(page, 'release-notes')
  await page.getByText('Only an administrator can change this.').scrollIntoViewIfNeeded()
  await shot('22-section-viewer')
}

async function operator(page, shot) {
  await page.goto(at(PORTS.ops, '/#/namespaces'))
  const select = page.locator('select').first()
  if (!(await select.isVisible({ timeout: 3000 }).catch(() => false))) await section(page, 'Namespaces')
  await select.selectOption({ label: await select.locator('option', { hasText: 'dev.example' }).first().innerText() })
  await page.getByLabel('name contains', { exact: true }).fill('limits-demo')
  const open = button(page, 'what can be posted in limits-demo')
  await open.waitFor({ state: 'attached' })
  await page.waitForTimeout(500)
  await shot('23-operator-list')
  await open.click()
  await page.getByText('For each type of post').waitFor()
  await shot('24-operator-choose')
  await bottom(page)
  await shot('25-operator-accounts')
  await pick(page, 'Write comments', 'Nobody')
  await button(page, 'Continue').click()
  await shot('26-operator-check')
}

const STORIES = [
  ['home', PORTS.home, 'alice', admin], ['home', PORTS.home, 'alice', create], ['home', PORTS.fail, 'alice', failing],
  ['home', PORTS.home, 'bob', owner], ['home', PORTS.home, 'carol', viewer], ['ops', PORTS.ops, '', operator],
]

try {
  run(['mock/server.mjs'], { MOCK_PORT: PORTS.homeDir })
  run(['mock/server.mjs'], { MOCK_PORT: PORTS.failDir, MOCK_KINDS_FAIL: '1000' })
  run(['mock/server.mjs'], { MOCK_PORT: PORTS.opsDir }, '../ui')
  vite(PORTS.home, PORTS.homeDir); vite(PORTS.fail, PORTS.failDir); vite(PORTS.ops, PORTS.opsDir, '../ui')
  await Promise.all([wait(at(PORTS.home)), wait(at(PORTS.fail)), wait(at(PORTS.ops)), wait(at(PORTS.homeDir)), wait(at(PORTS.failDir)), wait(at(PORTS.opsDir))])
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
  for (const scheme of ['light', 'dark']) {
    for (const [size, viewport] of Object.entries(WIDTHS)) {
      for (const [app, port, user, story] of STORIES) {
        if (only && only !== app) continue
        const context = await browser.newContext({ viewport, colorScheme: scheme })
        await context.addInitScript((t) => { for (const k of ['statefs.console.theme', 'statefs.ops.theme']) localStorage.setItem(k, t) }, scheme === 'dark' ? 'graphite' : 'light')
        const page = await context.newPage()
        page.setDefaultTimeout(8000)
        const errors = []
        page.on('pageerror', (e) => errors.push(String(e)))
        const shot = async (name) => { await page.waitForTimeout(350); await page.screenshot({ path: path.join(out, `${name}-${size}-${scheme}.png`) }) }
        try {
          if (user) await signIn(page, port, user)
          await story(page, shot)
        } catch (e) {
          await shot(`zz-failed-${story.name}`)
          console.error(`${story.name} ${size} ${scheme}: ${String(e).split('\n').slice(0, 6).join(' | ')}`)
          process.exitCode = 1
        }
        if (errors.length) console.error(`${story.name} ${size} ${scheme}: page errors`, errors.slice(0, 3))
        await context.close()
      }
    }
  }
  await browser.close()
} finally { process.exit() }
