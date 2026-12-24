import { readFileSync } from 'node:fs';
import { expect, test } from 'vitest';
import { brandHtml, brandManifest } from './brandBuild';
import { askForHelp, brandLine, names, profile } from './brand';

// ky-launch#11: each build flavour's names and brand lines. `npm test` runs this file again
// with KY_BRAND=krotri, so a drift in either profile fails here.
const FLAVOURS = {
  ky: { drive: 'KyDrive', short: 'KyDrive', mail: 'KyPost', account: 'KyIdentity', line: 'Built on Ky Technologies.', operated: 'Built on Ky Technologies.', help: 'tell your administrator' },
  krotri: { drive: 'Krotri Drive', short: 'Drive', mail: 'Krotri Mail', account: 'Krotri Account', line: 'Built on Ky Technologies.', operated: 'Krotri, built on Ky Technologies.', help: 'contact Krotri support' },
};
const want = FLAVOURS[profile];
const plain = (s: string) => s.replace(/ /g, ' ');

test('HTML titles and the manifest name come from the profile brand-build.json', () => {
  expect(brandHtml(readFileSync('index.html', 'utf8'))).toContain(`<title>${want.drive}</title>`);
  expect(brandHtml(readFileSync('whiteboard.html', 'utf8'))).toContain(`<title>${want.drive} · Whiteboard</title>`);
  const manifest = JSON.parse(brandManifest(readFileSync('public/manifest.json', 'utf8')));
  expect([manifest.name, manifest.short_name, manifest.start_url]).toEqual([want.drive, want.short, '/']);
});

test('display names and the brand line follow the build profile', () => {
  expect(names).toEqual({ drive: want.drive, mail: want.mail, account: want.account });
  expect(plain(brandLine(false))).toBe(profile === 'krotri' ? want.operated : want.line);
  expect(plain(brandLine(true))).toBe(want.operated);
  expect(askForHelp).toBe(want.help);
});
