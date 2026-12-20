#!/usr/bin/env node
// shot-lists.mjs: screenshots of the lists of the operator console that open in
// place: a click on a row opens it under the row. Against the dev mock, from
// the BUILT console (vite preview of dist/). DEV-ONLY (playwright is not a
// dependency of the console: install it with `npm install --no-save playwright`).
// It starts, and stops, only its own servers, both on 127.0.0.1.
//
//   npm run build && node mock/shot-lists.mjs <outDir>
//   PLAYWRIGHT_CHROMIUM=<path>   a browser binary, when playwright's own is not installed
//
// For each of light and dark, at 1440 px and at 400 px: the Groups table of the
// Health page, the members of a tenant, the Applications list and the Namespaces
// table, each with one row open, and each with two rows open. Motion is off
// (reducedMotion), so a picture never shows a chevron half turned. A page is
// reached by its address (#/health/<group>), so the pictures also test the links.
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

if (!process.argv[2]) throw new Error('name a folder for the pictures')
const out = path.resolve(process.argv[2])
const HOST = '127.0.0.1'
const PORTS = { console: 5313, dir: 9313 }
const at = (port, p = '/') => `http://${HOST}:${port}${p}`
mkdirSync(out, { recursive: true })

const kids = []
const run = (args, env) => kids.push(spawn('node', args, { env: { ...process.env, MOCK_HOST: HOST, ...env }, stdio: 'ignore' }))
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
process.on('exit', () => kids.forEach((k) => k.kill()))

run(['mock/server.mjs'], { MOCK_PORT: String(PORTS.dir) })
run(['node_modules/vite/bin/vite.js', 'preview', '--host', HOST, '--port', String(PORTS.console), '--strictPort'], { CLUSTER_PROXY: at(PORTS.dir, '') })
await wait(at(PORTS.dir, '/api/v1/cluster/stats'))
await wait(at(PORTS.console))

// to: go to an address of the console, and let the page draw.
async function to(page, hash) {
  await page.goto(at(PORTS.console, '/') + hash)
  await page.reload()
  await page.getByText('Connected').first().waitFor({ state: 'attached' })
  await page.waitForTimeout(900)
}
const tick = (page, ms = 500) => page.waitForTimeout(ms)

const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
for (const [width, size] of [[1440, 'wide'], [400, 'phone']]) {
  for (const scheme of ['dark', 'light']) {
    const tag = `${size}-${scheme}`
    const context = await browser.newContext({ viewport: { width, height: width > 800 ? 900 : 820 }, deviceScaleFactor: 2, colorScheme: scheme, reducedMotion: 'reduce' })
    await context.addInitScript((t) => localStorage.setItem('statefs.ops.theme', t), scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    const shot = (name) => page.screenshot({ path: path.join(out, `${name}-${tag}.png`) })
    const head = (name) => page.locator(`[id$="${name}"]`).first()

    // Health: the Groups table. A group opens under its row.
    await to(page, '#/health/group-a')
    await page.getByText('Recent events').first().waitFor()
    await tick(page, 900)
    await shot('01-groups-open')
    await head('group-c').click()
    await page.getByText('Recent events').nth(1).waitFor()
    await tick(page)
    await shot('01b-groups-two-open')

    // Tenants: the members table. A member opens under its row.
    await to(page, '#/tenants/quantumwake/alice')
    await page.getByText('Credentials').first().waitFor()
    await tick(page, 700)
    await shot('02-members-open')
    await page.locator('[id="member-quantumwake_bob"]').click()
    await tick(page, 700)
    await shot('02b-members-two-open')

    // Sponsored seats sit under their sponsor: alice's group open, and scout's in it.
    await to(page, '#/tenants/dev.example')
    await page.getByRole('button', { name: /sponsored by alice/ }).click()
    await page.getByRole('button', { name: /sponsored by scout/ }).click()
    await tick(page, 500)
    await shot('02c-members-sponsored')

    // Applications: a list of rows. An application opens under its row.
    await to(page, '#/applications/acme-portal')
    await page.getByText('Delegation').first().waitFor()
    await tick(page, 700)
    await shot('03-applications-open')
    await page.locator('[id="application-retired-importer"] button').first().click()
    await tick(page, 700)
    await shot('03b-applications-two-open')

    // Namespaces: a table. A namespace opens under its row.
    await to(page, '#/namespaces/ns-quantumwake-collision-target')
    await page.getByRole('button', { name: 'Delete everywhere…' }).waitFor()
    await page.getByRole('button', { name: 'Delete everywhere…' }).scrollIntoViewIfNeeded()
    await tick(page)
    await shot('04-namespaces-open')
    await page.getByLabel('name contains').fill('')
    await tick(page, 900)
    await page.locator('tbody tr[id^="namespace-"] button[aria-expanded="false"]').nth(1).click()
    await tick(page, 700)
    await page.getByRole('button', { name: 'Delete everywhere…' }).last().scrollIntoViewIfNeeded()
    await shot('04b-namespaces-two-open')
    await context.close()
  }
}
await browser.close()
process.exit(0)
