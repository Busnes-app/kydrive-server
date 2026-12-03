/// <reference types="vitest/config" />
import { cpSync, readFileSync, writeFileSync } from 'node:fs';
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import { brandHtml, brandManifest } from './src/brandBuild';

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

// Product name in the HTML titles and the install manifest, from ky-ui brand-build.json.
function brandNames(whiteboard: boolean): Plugin {
  return {
    name: 'brand-names',
    transformIndexHtml: { order: 'pre', handler: brandHtml },
    writeBundle() {
      if (!whiteboard) writeFileSync('dist/manifest.json', brandManifest(readFileSync('dist/manifest.json', 'utf8')));
    },
  };
}

export default defineConfig(({ mode }) => ({
  plugins: [react(), mode === 'whiteboard' && excalidrawSelfHosted(), brandNames(mode === 'whiteboard')],
  server: {
    port: 5173,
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
