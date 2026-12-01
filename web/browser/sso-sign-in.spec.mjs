import { test, expect } from '@playwright/test';

const app = 'http://127.0.0.1:5392';

async function route(page, email) {
  await page.goto(app);
  await expect(page.getByLabel('Password')).toHaveCount(0);
  await page.getByLabel('Email address').fill(email);
  await page.getByRole('button', { name: 'Continue', exact: true }).click();
}

test('an existing SSO install without suite domains offers both sign-in methods immediately', async ({ page }) => {
  await page.goto('http://127.0.0.1:5393');
  await expect(page.getByLabel('Username')).toBeVisible();
  await expect(page.getByLabel('Password')).toBeVisible();
  await expect(page.getByLabel('Email address')).toHaveCount(0);
  const next = page.getByRole('link', { name: 'Continue with single sign-on' });
  await next.focus();
  await next.press('Enter');
  await expect(page.getByText('Test identity provider')).toBeVisible();
  expect(new URL(page.url()).searchParams.has('login_hint')).toBe(false);
});

test('email in the suite domain continues to the identity provider with a login hint', async ({ page }) => {
  const email = 'member+drive@Suite.Test';
  await route(page, email);
  await expect(page.getByLabel('Password')).toHaveCount(0);
  const next = page.getByRole('link', { name: 'Continue to single sign-on' });
  await next.focus();
  await next.press('Enter');
  await expect(page.getByText('Test identity provider')).toBeVisible();
  expect(new URL(page.url()).searchParams.get('login_hint')).toBe(email);
});

test('other domains go to passwords and suite-domain local users can choose the same form', async ({ page }) => {
  await route(page, 'admin@outside.test');
  await expect(page.getByLabel('Password')).toBeVisible();
  await expect(page.getByRole('link', { name: 'Continue to single sign-on' })).toHaveCount(0);
  await page.getByRole('button', { name: 'Use a different email address' }).click();
  await page.getByLabel('Email address').fill('admin@suite.test');
  await page.getByRole('button', { name: 'Continue', exact: true }).click();
  await expect(page.getByRole('link', { name: 'Continue to single sign-on' })).toBeVisible();
  await page.getByRole('button', { name: 'Use a password instead' }).click();
  await expect(page.getByLabel('Username')).toBeFocused();
  await page.getByLabel('Username').fill('admin');
  await page.getByLabel('Password').fill('BrowserInitial123!');
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.getByRole('heading', { name: /change your password/i })).toBeVisible();
});
