import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import { expect, test } from '@playwright/test';

// src/vault/history.ts on the browser's own IndexedDB, which the page tests lack.
const code = stripTypeScriptTypes(readFileSync(new URL('../src/vault/history.ts', import.meta.url), 'utf8'));

async function tab(context) {
  const page = await context.newPage();
  await page.goto('/blank');
  await page.evaluate(async code => { window.h = (await import(URL.createObjectURL(new Blob([code], { type: 'text/javascript' })))).histories; }, code);
  return page;
}

test.beforeEach(async ({ context }) => {
  await context.route('**/blank', route => route.fulfill({ contentType: 'text/html', body: '<!doctype html>' }));
});

test('a history saved after a wipe in another tab is not kept, until the account is linked again', async ({ context }) => {
  const a = await tab(context), b = await tab(context);
  const get = (page, user) => page.evaluate(user => h.get(user, 'v'), user);
  const put = (page, user, n) => page.evaluate(([user, n]) => h.put(user, 'v', { records: [n], keys: {}, recovery: {} }), [user, n]);
  await put(a, 'u1', 1);
  await put(a, 'u2', 2);
  expect(await get(b, 'u1')).toMatchObject({ records: [1] });
  await a.evaluate(() => h.forget('u1'));
  await put(b, 'u1', 3);
  expect(await get(a, 'u1')).toBeUndefined();
  expect(await get(a, 'u2')).toMatchObject({ records: [2] });
  // Side by side, whichever comes first.
  for (let i = 0; i < 20; i++) {
    await a.evaluate(() => h.allow('u1'));
    await Promise.all([put(b, 'u1', i), a.evaluate(() => h.forget('u1'))]);
    expect(await get(a, 'u1')).toBeUndefined();
  }
  await a.evaluate(() => h.allow('u1'));
  await put(b, 'u1', 4);
  expect(await get(a, 'u1')).toMatchObject({ records: [4] });
});

test('a database without its store is an error, not a wait without end', async ({ context }) => {
  const page = await tab(context);
  await page.evaluate(() => new Promise((ok, no) => {
    const open = indexedDB.open('kydrive-vault-history', 1);
    open.onsuccess = () => { open.result.close(); ok(); };
    open.onerror = () => no(open.error);
  }));
  for (const call of ['h.get("u1", "v")', 'h.put("u1", "v", {})', 'h.forget("u1")', 'h.allow("u1")']) {
    expect(await page.evaluate(call + '.then(() => "ok", e => e.name)')).toBe('NotFoundError');
  }
  // It holds the database open no longer.
  expect(await page.evaluate(() => new Promise(ok => { const r = indexedDB.deleteDatabase('kydrive-vault-history'); r.onsuccess = () => ok('gone'); r.onblocked = () => ok('blocked'); }))).toBe('gone');
});
