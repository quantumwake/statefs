#!/usr/bin/env node
// shot-access.mjs: screenshots of the access paths (views A and C of the
// identity view, RFC-0039 §6.3 Routes) in home, against the dev mock.
// DEV-ONLY (playwright is a dev dependency). It starts, and stops, only its
// own servers, all on 127.0.0.1.
//
//   node mock/shot-access.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { home: 5301, dir: 9301 }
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

async function openMember(page, name) {
  await section(page, 'Members')
  await page.getByText(name, { exact: true }).first().click()
  await page.getByText(/^Access · /).first().waitFor()
  await page.getByText(/^Access · /).first().scrollIntoViewIfNeeded()
}

async function openNamespace(page, name) {
  await section(page, 'Namespaces')
  await page.getByPlaceholder('Search by name, tag or id').first().fill(name)
  await page.getByText(name, { exact: true }).first().click()
  await page.getByText(/^Who has access · /).first().waitFor()
  await page.getByText(/^Who has access · /).first().scrollIntoViewIfNeeded()
}

async function graph(page, shot, name) {
  await button(page, 'Show as a graph').first().click()
  await page.getByText('dashed: replaced, does not count').waitFor()
  await page.waitForTimeout(900)
  await shot(name)
  await page.keyboard.press('Escape')
}

run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir) })
run(['node_modules/vite/bin/vite.js', '--host', HOST, '--port', String(PORTS.home), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.dir, '/healthz'))
await wait(at(PORTS.home))

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
for (const scheme of ['dark', 'light']) {
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2, colorScheme: scheme })
  // The console's own theme switch, as shot-kinds.mjs sets it.
  await context.addInitScript((t) => localStorage.setItem('statefs.console.theme', t), scheme === 'dark' ? 'graphite' : 'light')
  const page = await context.newPage()
  const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${scheme}.png`) })

  // An administrator: a seat with team and replaced routes, then a channel.
  await signIn(page, 'alice')
  await openMember(page, 'carol')
  await shot('01-seat-carol')
  await graph(page, shot, '02-seat-carol-graph')
  await openMember(page, 'bob')
  await graph(page, shot, '03-seat-bob-graph')
  await openNamespace(page, 'release-notes')
  await shot('04-namespace-release-notes')
  await graph(page, shot, '05-namespace-release-notes-graph')
  await page.close()
}

// A phone: the list is the view; the graph window stacks.
const phone = await browser.newPage({ viewport: { width: 400, height: 820 }, deviceScaleFactor: 2, colorScheme: 'dark' })
await signIn(phone, 'alice')
await openMember(phone, 'carol')
await phone.screenshot({ path: path.join(out, '06-seat-carol-phone-dark.png') })
await browser.close()
process.exit(0)
