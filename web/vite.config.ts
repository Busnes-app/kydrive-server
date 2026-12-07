/// <reference types="vitest/config" />
import { createHash } from 'node:crypto';
import { cpSync, existsSync, readFileSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import { brandHtml, brandManifest } from './src/brandBuild';

// Only KY_BRAND=krotri (the private hosted build) selects Krotri; anything else is Ky (ky-ui
// README "Brand"). The alias swaps every import of ky-ui's brand.json and brand-build.json for
// the Krotri pair, so a build ships one profile only. The Docker build takes it as a build arg.
const profile = process.env.KY_BRAND === 'krotri' ? 'krotri' : 'ky';
const suffix = profile === 'krotri' ? '-krotri' : '';
const drive = JSON.parse(readFileSync(new URL(`./src/ky-ui/brand-build${suffix}.json`, import.meta.url), 'utf8')).products.kydrive;

// Canvas fonts fetched by Excalidraw must come from the same built and hashed tree as the page.
function excalidrawSelfHosted(): Plugin {
  const patches = [
    [/`https:\/\/esm\.sh\/.*?\/dist\/prod\/`/, 'window.location.origin + "/excalidraw/"'],
    ['features:["js","wasm"]', 'features:["js"]'],
    ['.setAttribute("style","white-space: pre;")', '.style.whiteSpace = "pre"'],
    // SVG export embeds whole fonts instead of subsetting with a worker or WebAssembly.
    ['return await qd(i,t)', `return await new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(reader.result);
      reader.onerror = () => reject(reader.error);
      reader.readAsDataURL(new Blob([i], { type: 'font/woff2' }));
    })`],
  ] as const;
  const applied = new Set<string | RegExp>();
  return {
    name: 'excalidraw-self-hosted',
    apply: 'build',
    transform(code, id) {
      if (!id.includes('@excalidraw/excalidraw/dist/prod/')) return null;
      for (const [before, after] of patches) {
        code = code.replace(before, () => {
          if (applied.has(before)) this.error(`Unexpected duplicate Excalidraw build patch: ${before}`);
          applied.add(before);
          return after;
        });
      }
      return code;
    },
    buildEnd() {
      for (const [before] of patches) {
        if (!applied.has(before)) this.error(`Excalidraw build patch no longer applies: ${before}`);
      }
    },
    writeBundle() {
      const fonts = 'node_modules/@excalidraw/excalidraw/dist/prod/fonts';
      cpSync(fonts, 'dist/excalidraw/fonts', { recursive: true });
      // go:embed needs the tracked placeholder when the frontend has not been built.
      writeFileSync('dist/.gitkeep', '');
    },
  };
}

// The vault WebAssembly (npm run build:vault) becomes a hashed asset of the main bundle. Its
// SHA-384 is baked into the entry script, which is itself integrity-checked, and the page
// fetches the file with that integrity. Tests and the dev server get no file and no hash.
function vaultWasm(main: boolean): Plugin {
  const id = 'virtual:vault-wasm';
  let build = false;
  return {
    name: 'vault-wasm',
    configResolved(config) { build = config.command === 'build' && main; },
    resolveId(source) { return source === id ? '\0' + id : null; },
    load(source) {
      if (source !== '\0' + id) return null;
      if (!build) return 'export const url = ""; export const integrity = "";';
      if (!existsSync('vault.wasm')) this.error('Missing web/vault.wasm: run npm run build:vault first (needs Go)');
      const bytes = readFileSync('vault.wasm');
      const fileName = `assets/vault-${createHash('sha256').update(bytes).digest('hex').slice(0, 16)}.wasm`;
      this.emitFile({ type: 'asset', fileName, source: bytes });
      const integrity = `sha384-${createHash('sha384').update(bytes).digest('base64')}`;
      return `export const url = ${JSON.stringify('/' + fileName)}; export const integrity = ${JSON.stringify(integrity)};`;
    },
  };
}

// Product name in the HTML titles and the install manifest, from ky-ui brand-build.json.
function brandNames(whiteboard: boolean): Plugin {
  return {
    name: 'brand-names',
    transformIndexHtml: { order: 'pre', handler: html => brandHtml(html, drive) },
    writeBundle() {
      if (!whiteboard) writeFileSync('dist/manifest.json', brandManifest(readFileSync('dist/manifest.json', 'utf8'), drive));
    },
  };
}

export default defineConfig(({ mode }) => ({
  plugins: [react(), vaultWasm(mode !== 'whiteboard'), mode === 'whiteboard' && excalidrawSelfHosted(), brandNames(mode === 'whiteboard')],
  define: { __KY_BRAND__: JSON.stringify(profile) },
  resolve: { alias: suffix ? [{ find: /^(.*\/ky-ui\/brand(?:-build)?)\.json$/, replacement: `$1${suffix}.json` }] : [] },
  server: {
    port: 5173,
    // Allow vaultBrowser.test.ts to import the standalone staging script from ../deploy/vault-browser.
    ...(mode === 'test'
      ? {
          fs: {
            allow: [
              fileURLToPath(new URL('.', import.meta.url)),
              fileURLToPath(new URL('../deploy/vault-browser', import.meta.url)),
            ],
          },
        }
      : {}),
    proxy: {
      '/api': 'http://localhost:8080',
      '/scim': 'http://localhost:8080',
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: mode !== 'whiteboard',
    copyPublicDir: mode !== 'whiteboard',
    modulePreload: false,
    rolldownOptions: {
      input: mode === 'whiteboard' ? 'whiteboard.html' : 'index.html',
      output: { codeSplitting: false },
    },
  },
  test: {
    include: ['src/**/*.test.{ts,tsx}'],
    environment: 'jsdom',
  },
}));
