import react from '@vitejs/plugin-react';
import { defineConfig } from 'vitest/config';

const hubUrl = process.env.CRUCIBLE_HUB_URL ?? 'http://127.0.0.1:8800';

// The hub accepts WebSocket upgrades with no Origin header or an Origin whose
// host matches the request's Host. Rewriting the browser's Origin (the dev
// server) to the proxy target makes the two match; changeOrigin does the same
// for Host. The target never comes from the browser.
const hubProxy = {
  '/v1': {
    target: hubUrl,
    ws: true,
    changeOrigin: true,
    rewriteWsOrigin: true,
  },
};

export default defineConfig({
  plugins: [react()],
  base: '/',
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
    proxy: hubProxy,
  },
  preview: {
    host: '127.0.0.1',
    port: 4173,
    strictPort: true,
    proxy: hubProxy,
  },
  build: {
    outDir: 'dist',
    sourcemap: false,
  },
  test: {
    environment: 'jsdom',
    setupFiles: ['./src/test/setup.ts'],
    include: ['src/**/*.test.{ts,tsx}'],
    restoreMocks: true,
    css: {
      include: [/tokens\.css/],
    },
  },
});
