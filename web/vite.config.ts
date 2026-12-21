import { defineConfig } from 'vite'
import preact from '@preact/preset-vite'

// Build output is embedded into the Go binary via internal/server/static.go (embed.FS).
export default defineConfig({
  plugins: [preact()],
  build: {
    outDir: '../internal/server/web/dist',
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 300,
  },
  server: {
    port: 5173,
    proxy: { '/api': { target: 'http://127.0.0.1:18890', changeOrigin: false } },
  },
})
