import { fileURLToPath, URL } from 'node:url'
import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// The Go binary serves this bundle from /admin/, and web/embed.go embeds it from
// web/console/dist. Both paths are load-bearing: `base` has to match the mount
// point or the hashed asset URLs 404, and `outDir` has to match the embed
// pattern or `make build` bakes in a stale bundle.
export default defineConfig({
  base: '/admin/',
  plugins: [vue()],
  resolve: {
    alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) },
  },
  optimizeDeps: {
    esbuildOptions: { target: 'es2022' },
  },
  build: {
    outDir: '../web/console/dist',
    emptyOutDir: true,
    // noVNC 1.7 probes WebCodecs using top-level await. Match tsconfig's target.
    target: 'es2022',
    // The console is served over intranet links where a stale chunk is worse
    // than a slightly larger download, so chunk splitting is left to Vite.
    chunkSizeWarningLimit: 900,
  },
  server: {
    port: 5173,
    proxy: {
      '/admin/api': { target: 'http://localhost:8080', ws: true },
      '/api/v1': 'http://localhost:8080',
      '/api/v2': 'http://localhost:8080',
    },
  },
})
