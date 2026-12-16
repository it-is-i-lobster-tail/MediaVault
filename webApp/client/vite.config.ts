import { defineConfig } from 'vitest/config';

// The build is embedded in the neptone-console binary (go:embed), so it goes
// straight into webApp/server/assets/dist. No dev server proxy: the app is
// only ever served by the console, which does sign-in, CSRF and the API relay.
export default defineConfig({
  oxc: { jsx: { runtime: 'automatic' } },
  build: {
    outDir: '../server/assets/dist',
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
    environmentOptions: { jsdom: { url: 'https://console.test/' } },
    globals: true,
    setupFiles: ['./src/test/setup.ts'],
    include: ['src/**/*.test.{ts,tsx}'],
    restoreMocks: true,
  },
});
