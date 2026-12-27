import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// `yarn dev` only (server.proxy does not exist in the built app). With VITE_API_URL empty the app
// requests /api, /ws and /readyz on the dev server's own origin, exactly as it does behind nginx
// in the container, so the dev server forwards them to a locally running BFF. Production is
// unaffected: nginx.conf does the same job there. Override the target with DEV_PROXY_TARGET.
const target = process.env.DEV_PROXY_TARGET || 'http://localhost:8080'

// https://vite.dev/config/
export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      '/api': target,
      '/readyz': target,
      '/ws': { target, ws: true },
    },
  },
})
