import { defineConfig, loadEnv } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

// Dev: the browser talks to the Vite server, which proxies to an ApiServer
// (or an Ingress in front of it). Set VITE_PROXY_TARGET, e.g.
//   VITE_PROXY_TARGET=http://<host> npm run dev
// Build: relative asset paths, so the app works under any mount prefix
// (the ApiServer serves it at /ui/).
export default defineConfig(({ command, mode }) => {
  const env = loadEnv(mode, process.cwd(), '')
  const target = env.VITE_PROXY_TARGET || 'http://127.0.0.1:10000'
  const proxy = { target, changeOrigin: true }
  return {
    base: command === 'build' ? './' : '/',
    plugins: [react(), tailwindcss()],
    server: {
      proxy: { '/admin': proxy, '/api': proxy, '/healthz': proxy },
    },
  }
})
