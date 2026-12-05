import adapter from '@sveltejs/adapter-static';
import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';
import { sveltekit } from '@sveltejs/kit/vite';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vite';
import { visualizer } from 'rollup-plugin-visualizer';

export default defineConfig({
  plugins: [
    tailwindcss(),
    sveltekit({
      adapter: adapter(),
      preprocess: vitePreprocess(),
      alias: { $lib: 'src/lib' },
      paths: { relative: false }
    }),
    ...(process.env.ANALYZE ? [visualizer({ filename: 'stats.html', gzipSize: true, open: false })] : [])
  ],
  environments: {
    client: {
      build: {
        rolldownOptions: {
          output: {
            codeSplitting: {
              groups: [
                {
                  name: 'workspace-shared',
                  tags: ['$initial'],
                  minShareCount: 2,
                  test: /src[\\/]lib[\\/]|node_modules[\\/]lucide-svelte[\\/]/
                }
              ]
            }
          }
        }
      }
    }
  },
  build: {
    cssMinify: 'lightningcss',
    cssTarget: ['chrome111', 'safari16.4', 'firefox128']
  },
  server: {
    proxy: {
      '/api': {
        target: 'http://127.0.0.1:9090',
        changeOrigin: false,
        xfwd: true
      },
      '/health': {
        target: 'http://127.0.0.1:9090',
        changeOrigin: false,
        xfwd: true
      }
    }
  }
});
