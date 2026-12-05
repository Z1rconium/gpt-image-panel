import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';

export default defineConfig({
  resolve: {
    alias: [
      {
        find: '$app/environment',
        replacement: fileURLToPath(new URL('./tests/unit/stubs/app-environment.ts', import.meta.url))
      },
      {
        find: '$lib/i18n/seed',
        replacement: fileURLToPath(new URL('./tests/unit/stubs/i18n-seed.ts', import.meta.url))
      },
      {
        find: '$lib',
        replacement: fileURLToPath(new URL('./src/lib', import.meta.url))
      }
    ]
  },
  test: {
    include: ['tests/unit/**/*.test.ts'],
    environment: 'node'
  }
});
