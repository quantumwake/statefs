import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// In dev, proxy /api to the cluster so the browser hits the same origin (matches
// the nginx setup used in the container). Override target with CLUSTER_PROXY.
//
// CLUSTER_PROXY_HOST sets the Host header the proxy sends, for when the
// target is reached by ADDRESS but served by NAME. That is the shape of
// every ingress: the kind rig's console lives on
// http://console.statefs.localhost but only 127.0.0.1:80 is dialable, and
// `.localhost` names do not resolve through node's own resolver — so
// `CLUSTER_PROXY=http://127.0.0.1:80 CLUSTER_PROXY_HOST=console.statefs.localhost`
// is how this dev server is pointed at a real deployment. Unset, nothing
// changes.
const proxyHost = process.env.CLUSTER_PROXY_HOST

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: process.env.CLUSTER_PROXY || 'http://localhost:9000',
        // changeOrigin rewrites Host to the TARGET's host; an explicit
        // CLUSTER_PROXY_HOST has to win over that, so the two are exclusive.
        changeOrigin: !proxyHost,
        ...(proxyHost ? { headers: { Host: proxyHost } } : {}),
      },
    },
  },
})
