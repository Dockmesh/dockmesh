/// <reference types="vitest/config" />
import adapter from '@sveltejs/adapter-static';
import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';
import { sveltekit } from '@sveltejs/kit/vite';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vite';
import { paraglideVitePlugin } from '@inlang/paraglide-js';
import enMessages from './messages/en.json' with { type: 'json' };

const messageKeySet = new Set(Object.keys(enMessages));

// A message key that does not exist must fail the build instead of shipping
// a call to undefined; svelte-check catches it too, but not every build runs it.
/** @returns {import('vite').Plugin} */
function messageKeys() {
  return {
    name: 'dockmesh-message-keys',
    enforce: 'pre',
    apply: 'build',
    transform(code, id) {
      const path = id.replaceAll('\\', '/').split('?')[0];
      if (!/\/web\/src\/.*\.(svelte|ts|js)$/.test(path) || path.includes('/paraglide/')) return null;
      for (const [, key] of code.matchAll(/\bm\.([a-z][a-z0-9_]*)\(/g)) {
        if (!messageKeySet.has(key)) this.error(`unknown message key m.${key} in ${id}`);
      }
      return null;
    }
  };
}

export default defineConfig(({ command }) => ({
  plugins: [
    messageKeys(),
    paraglideVitePlugin({
      project: './project.inlang',
      outdir: './src/lib/paraglide',
      strategy: ['cookie', 'preferredLanguage', 'baseLocale'],
      // Explicit although it is the default: that also keeps .d.ts files out of
      // dev, matching i18n:compile, which writes to the same folder.
      outputStructure: command === 'build' ? 'virtual-modules' : 'locale-modules'
    }),
    tailwindcss(),
    sveltekit({
      adapter: adapter({
        pages: 'build',
        assets: 'build',
        fallback: 'index.html',
        precompress: false,
        strict: false
      }),
      preprocess: vitePreprocess(),
      // Kit 3 doesn't generate the $lib alias.
      alias: { $lib: 'src/lib' }
    })
  ],
  test: {
    include: ['src/**/*.test.ts']
  },
  server: {
    port: 5173,
    proxy: {
      '/api': {
        target: 'http://localhost:8080',
        changeOrigin: true
      }
    }
  }
}));
