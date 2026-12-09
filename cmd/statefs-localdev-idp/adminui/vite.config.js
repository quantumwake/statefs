// The admin page of statefs-localdev-idp. The binary embeds dist/
// (../admin.go) and serves it at /admin/, so every asset URL starts there.
//
// In dev, `npm run dev` proxies /admin/api to a running provider started
// with -dev-admin (IDP_PROXY, default http://127.0.0.1:5556); the browser
// asks for the admin password once.
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

const target = process.env.IDP_PROXY || 'http://127.0.0.1:5556'

export default defineConfig({
  base: '/admin/',
  plugins: [react()],
  build: { outDir: 'dist', emptyOutDir: true, chunkSizeWarningLimit: 1500 },
  server: { port: 5174, proxy: { '/admin/api': { target, changeOrigin: true } } },
  test: { environment: 'jsdom', include: ['src/**/*.test.{js,jsx}'] },
})
