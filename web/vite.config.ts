// Vite for the dashboard (govengers/ui templates/project/vite.config.ts): `@` is src, the build goes
// into internal/web/dist where the binary embeds it, and the dev server proxies the API, the socket
// and the OIDC routes to a running vibemon serve (BACKEND_URL), so the browser sees one origin.
import { fileURLToPath, URL } from 'node:url'
import vue from '@vitejs/plugin-vue'
import { defineConfig } from 'vite'

const backend = process.env['BACKEND_URL'] ?? 'http://127.0.0.1:6661'

export default defineConfig({
  plugins: [vue()],
  resolve: { alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) } },
  build: { outDir: fileURLToPath(new URL('../internal/web/dist', import.meta.url)), emptyOutDir: true },
  server: {
    proxy: {
      '^/api/': { target: backend, ws: true },
      '^/auth/': { target: backend },
    },
  },
})
