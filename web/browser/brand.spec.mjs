import { test, expect } from '@playwright/test';

// ky-launch#11: the build flavour the server embeds. CI runs this file once against the Ky build
// (with every spec) and once against KY_BRAND=krotri, and keeps the screenshots as the
// brand-gallery artifact.
const krotri = process.env.KY_BRAND === 'krotri';
const want = krotri
  ? { name: 'Krotri Drive', line: 'Krotri, built on Ky Technologies.', pair: 'Heather', other: 'Busnes', theme: 'heather' }
  : { name: 'KyDrive', line: 'Built on Ky Technologies.', pair: 'Busnes', other: 'Heather', theme: 'busnes' };
const plain = (s) => s.replace(/ /g, ' ');
const shot = (page, testInfo, name) => page.screenshot({ path: testInfo.outputPath(`${krotri ? 'krotri' : 'ky'}-${name}.png`), fullPage: true });

test('brand: sign-in names, brand line and default theme', async ({ page }, testInfo) => {
  await page.goto('/');
  await expect(page).toHaveTitle(want.name);
  await expect(page.getByRole('heading', { level: 1 })).toHaveText(want.name);
  const signIn = page.locator('.ky-auth > .ky-legal-footer:last-child');
  expect(plain(await signIn.locator('.ky-legal-line').textContent())).toBe(want.line);
  await expect(signIn.getByRole('link')).toHaveCount(krotri ? 2 : 0);
  await expect(signIn.getByRole('note')).toHaveCount(krotri ? 1 : 0);
  const scheme = testInfo.project.use.colorScheme;
  await expect(page.locator('html')).toHaveAttribute('data-theme', `${want.theme}-${scheme}`);
  expect((await (await page.request.get('/manifest.json')).json()).name).toBe(want.name);
  await expect(page.getByText(krotri ? 'KyDrive' : 'Krotri', { exact: false })).toHaveCount(0);
  await shot(page, testInfo, 'sign-in');
});

test('brand: the signed-in shell ends its main column with the legal footer', async ({ page }, testInfo) => {
  await page.goto('/');
  expect((await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } })).ok()).toBe(true);
  await page.goto('/');
  const footer = page.locator('.ky-content > .ky-legal-footer:last-child');
  await expect(footer.locator('.ky-legal-line')).toBeVisible();
  expect(plain(await footer.locator('.ky-legal-line').textContent())).toBe(want.line);
  await expect(footer.getByRole('link')).toHaveCount(krotri ? 2 : 0);
  await expect(footer.getByRole('note')).toHaveCount(krotri ? 1 : 0);
  // Never under the sidebar: beside it on desktop, below it on phones.
  const [side, foot] = await Promise.all([page.locator('.ky-sidebar').boundingBox(), footer.boundingBox()]);
  if (page.viewportSize().width > 720) expect(foot.x).toBeGreaterThanOrEqual(side.x + side.width - 1);
  else expect(foot.y).toBeGreaterThanOrEqual(side.y + side.height - 1);
  await shot(page, testInfo, 'shell');
});

test('brand: Appearance offers the build brand pair only, following the OS', async ({ page }, testInfo) => {
  await page.goto('/');
  // Every playwright run starts fresh servers, and globalSetup (setup.mjs) has already replaced
  // the bootstrap password with this one, so this works alone, first, or after other specs.
  expect((await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } })).ok()).toBe(true);
  await page.goto('/#/settings/appearance');
  await page.reload();
  const pair = page.getByRole('group', { name: want.pair, exact: true });
  await expect(pair.getByRole('radio', { name: /^Match system/ })).toBeChecked();
  await expect(page.getByRole('group', { name: want.other, exact: true })).toHaveCount(0);
  await expect(page.locator('input[name="kydrive-theme"]:checked')).toHaveCount(1);
  await shot(page, testInfo, 'appearance');
});
