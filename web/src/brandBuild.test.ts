import { readFileSync } from 'node:fs';
import { expect, test } from 'vitest';
import { brandHtml, brandManifest } from './brandBuild';

test('HTML titles and the manifest name come from brand-build.json', () => {
  expect(brandHtml(readFileSync('index.html', 'utf8'))).toContain('<title>Zentri.me Drive</title>');
  expect(brandHtml(readFileSync('whiteboard.html', 'utf8'))).toContain('<title>Zentri.me Drive · Whiteboard</title>');
  const manifest = JSON.parse(brandManifest(readFileSync('public/manifest.json', 'utf8')));
  expect([manifest.name, manifest.short_name, manifest.start_url]).toEqual(['Zentri.me Drive', 'Drive', '/']);
});
