import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { test, expect } from '@playwright/test';

// Shares file-management's saved session to stay under the server's 20 sign-ins a minute.
const sessionFile = 'test-results/file-management-session.json';

async function signIn(page) {
  await page.goto('/');
  const saved = await readFile(sessionFile, 'utf8').then(JSON.parse, () => null);
  if (saved) {
    await page.context().addCookies(saved);
    if ((await page.request.get('/api/auth/me')).ok()) return { 'X-CSRF-Token': saved.find(c => c.name === 'ky_csrf').value };
  }
  expect((await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } })).ok()).toBe(true);
  const cookies = await page.context().cookies();
  await mkdir('test-results', { recursive: true });
  await writeFile(sessionFile, JSON.stringify(cookies));
  return { 'X-CSRF-Token': cookies.find(c => c.name === 'ky_csrf').value };
}

// The gear opens a menu of the Settings sections (ky-ui 0.11.0), in the footer and the phone header.
test('settings menu: keyboard, current section and closing', async ({ page }) => {
  await signIn(page);
  await page.reload();
  const gear = page.getByRole('button', { name: 'Settings', exact: true });
  const menu = page.getByRole('menu', { name: 'Settings' });
  const items = menu.getByRole('menuitem');
  await expect(gear).toHaveCount(1); // the other placement is hidden at this width
  await expect(gear).toHaveAttribute('aria-expanded', 'false');
  await expect(menu).toBeHidden();
  // The gear and Sign out sit side by side, inside the sidebar.
  const [g, out, bar] = [await gear.boundingBox(), await page.getByRole('button', { name: 'Sign out' }).boundingBox(), await page.locator('.ky-sidebar').boundingBox()];
  expect(Math.abs(g.y - out.y)).toBeLessThan(1);
  expect(out.x + out.width).toBeLessThanOrEqual(bar.x + bar.width);

  await gear.focus();
  await page.keyboard.press('Enter');
  await expect(menu).toBeVisible();
  await expect(items).toHaveText(['Account', 'Phones & apps', 'Appearance', 'Files']);
  await expect(items.first()).toBeFocused();
  // The panel stays inside the window.
  const box = await menu.boundingBox();
  const { width, height } = page.viewportSize();
  expect(box.x).toBeGreaterThanOrEqual(0);
  expect(box.y).toBeGreaterThanOrEqual(0);
  expect(box.x + box.width).toBeLessThanOrEqual(width);
  expect(box.y + box.height).toBeLessThanOrEqual(height);
  await page.keyboard.press('ArrowDown');
  await expect(items.nth(1)).toBeFocused();
  await page.keyboard.press('End');
  await expect(items.nth(3)).toBeFocused();
  await page.keyboard.press('ArrowDown');
  await expect(items.first()).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(menu).toBeHidden();
  await expect(gear).toBeFocused();

  // Space opens too; Enter on an item follows it and leaves focus on the gear.
  await page.keyboard.press('Space');
  await expect(items.first()).toBeFocused();
  await page.keyboard.press('End');
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL(/#\/settings\/files$/);
  await expect(menu).toBeHidden();
  await expect(gear).toBeFocused();
  await expect(gear).toHaveAttribute('aria-current', 'page');
  await expect(page.getByRole('navigation', { name: 'Settings sections' }).getByRole('link', { name: 'Files' })).toHaveAttribute('aria-current', 'page');

  await page.keyboard.press('ArrowDown');
  await expect(menu.getByRole('menuitem', { name: 'Files' })).toHaveAttribute('aria-current', 'page');
  await expect(menu.locator('[aria-current]')).toHaveCount(1);
  await page.keyboard.press('Tab');
  await expect(menu).toBeHidden();
  await gear.click();
  await expect(menu).toBeVisible();
  // A corner outside the menu (on phones it covers the page head).
  await page.mouse.click(4, height - 4);
  await expect(menu).toBeHidden();
});

// A hosted server confirms an administrator's change at KyIdentity: the page is left and loaded anew.
test('a server setting survives the confirmation at the identity provider', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/server-settings');
  await page.reload();
  await page.getByRole('tab', { name: 'Office networks' }).click();
  const field = page.getByRole('textbox', { name: /Networks that skip/ });
  const before = await field.inputValue();
  let puts = 0;
  await page.route('**/api/settings/rate-limit-networks', route => {
    if (route.request().method() !== 'PUT') return route.continue();
    if (puts++) return route.continue();
    return route.fulfill({ status: 403, json: { error: "Confirm it's you to continue", code: 'step_up_required', method: 'sso', action: '' } });
  });
  await page.route('**/api/sso/kysignon/login?*', route => route.fulfill({
    contentType: 'text/html', body: `<a href="${new URL(route.request().url()).searchParams.get('return')}">Confirmed</a>`,
  }));
  await field.fill('203.0.113.0/24');
  await page.getByRole('button', { name: 'Save networks' }).click();
  await page.getByRole('button', { name: /^Continue to/ }).click();
  await page.getByRole('link', { name: 'Confirmed' }).click();

  await expect(page.getByText("isn't saved yet")).toBeVisible();
  await expect(field).toHaveValue('203.0.113.0/24');
  expect(puts).toBe(1);
  await page.getByRole('button', { name: 'Save networks' }).click();
  await expect(page.getByText('Saved. These networks now skip')).toBeVisible();
  await expect(page.getByText("isn't saved yet")).toHaveCount(0);
  await field.fill(before);
  await page.getByRole('button', { name: 'Save networks' }).click();
  await expect(field).toHaveValue(before);
  await page.reload();
  await expect(page.getByRole('tab', { name: 'Trash' })).toHaveAttribute('aria-selected', 'true');
});
