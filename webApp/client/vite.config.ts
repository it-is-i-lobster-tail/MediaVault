import { defineConfig } from 'vitest/config';

// Two pages, one build: the media pages at the root and the admin console
// under /admin. webApp/host serves the output folder (MEDIAVAULT_WEB_DIR);
// there is no dev server proxy.
export default defineConfig({
  oxc: { jsx: { runtime: 'automatic' } },
  build: {
    outDir: 'dist',
    rollupOptions: { input: { index: 'index.html', admin: 'admin/index.html' } },
    emptyOutDir: true,
    target: 'es2022',
    sourcemap: false,
    // No inline modulepreload polyfill: the CSP allows no inline script.
    modulePreload: { polyfill: false },
    assetsInlineLimit: 0,
    reportCompressedSize: true,
  },
  test: {
    environment: 'jsdom',
    environmentOptions: { jsdom: { url: 'https://mediavault.test/' } },
    globals: true,
    setupFiles: ['./src/test/setup.ts'],
    include: ['src/**/*.test.{ts,tsx}'],
    restoreMocks: true,
  },
});
