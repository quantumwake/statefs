// shot-unavailable.mjs: the Unavailable state, light and dark, against the
// dev mocks: one live plugin and one listed plugin service that is not
// running. DEV-ONLY (playwright is a dev dependency).
//   node mock/shot-unavailable.mjs [outDir]   default ../docs/images/user-console-plugins
import { spawn } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import path from 'node:path'
import { chromium } from 'playwright'

const out = path.resolve(process.argv[2] || '../docs/images/user-console-plugins')
const VITE = 5194, DIR = 9160, CHAT = 9161, DOWN = 9163
mkdirSync(out, { recursive: true })
const kids = []
const run = (cmd, args, env) => { const c = spawn(cmd, args, { env: { ...process.env, ...env }, stdio: 'ignore' }); kids.push(c); return c }
const wait = async (url) => { for (let i = 0; i < 100; i++) { try { if ((await fetch(url)).status < 500) return } catch { /* not yet */ } await new Promise((r) => setTimeout(r, 200)) } throw new Error('no answer from ' + url) }
run('node', ['mock/server.mjs'], { MOCK_PORT: DIR, MOCK_PLUGINS: `http://localhost:${CHAT},http://localhost:${DOWN}` })
run('node', ['mock/plugin.mjs'], { MOCK_PLUGIN_PORT: CHAT, MOCK_PLUGIN_KIND: 'hosted', MOCK_HOME_URL: `http://localhost:${VITE}` })
run('npx', ['vite', '--port', String(VITE), '--strictPort'], { CLUSTER_PROXY: `http://localhost:${DIR}` })
process.on('exit', () => kids.forEach((k) => k.kill()))
try {
  await Promise.all([wait(`http://localhost:${DIR}/api/v1/version`), wait(`http://localhost:${CHAT}/v1/plugin`), wait(`http://localhost:${VITE}/`)])
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : {})
  for (const scheme of ['light', 'dark']) {
    const context = await browser.newContext({ viewport: { width: 1280, height: 860 }, colorScheme: scheme })
    await context.addInitScript((t) => { try { localStorage.setItem('statefs.console.theme', t) } catch { /* private window */ } }, scheme === 'dark' ? 'graphite' : 'light')
    const page = await context.newPage()
    await page.goto(`http://localhost:${VITE}/`)
    await page.getByPlaceholder('username').fill('alice')
    await page.getByPlaceholder('password').fill('demo')
    await page.getByRole('button', { name: 'Sign in' }).click()
    await page.getByRole('button', { name: 'Continue' }).click({ timeout: 3000 }).catch(() => {})
    await page.waitForSelector('text=Plugins')
    await page.getByRole('button', { name: /Plugins/ }).first().click()
    await page.waitForSelector('text=Unavailable')
    await page.waitForTimeout(600)
    await page.screenshot({ path: path.join(out, `12-unavailable-${scheme}.png`) })
    await context.close()
  }
  await browser.close()
} finally { kids.forEach((k) => k.kill()) }
process.exit(0)
