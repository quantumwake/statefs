import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// In dev, proxy /api, /auth and the runtime /config.json to the directory so
// the browser hits the same origin (matches the nginx setup used in the
// container). Override the target with CLUSTER_PROXY — e.g. the dev-only
// mock directory: `node mock/server.mjs` + CLUSTER_PROXY=http://localhost:9100.
const target = process.env.CLUSTER_PROXY || 'http://localhost:9000'

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      '/api': { target, changeOrigin: true },
      '/auth': { target, changeOrigin: true },
      '/config.json': { target, changeOrigin: true },
    },
  },
  test: {
    environment: 'jsdom',
    include: ['src/**/*.test.{js,jsx}', 'mock/**/*.test.mjs'],
  },
})
