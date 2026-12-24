import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { test, expect } from '@playwright/test';
import { transformWithOxc } from 'vite';

// src/vault/stored.ts over a real IndexedDB: what a browser keeps of its workspaces' sealed
// histories, and that nothing which goes wrong with it is more than a history to read again.
const ORIGIN = 'http://history.test';
const source = fileURLToPath(new URL('../src/vault/stored.ts', import.meta.url));

test.beforeEach(async ({ page }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one run is enough');
  const { code } = await transformWithOxc(await readFile(source, 'utf8'), 'stored.ts');
  await page.route(`${ORIGIN}/**`, route => route.request().url().endsWith('.js')
    ? route.fulfill({ contentType: 'text/javascript', body: code }) : route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>history</title>' }));
  await page.goto(ORIGIN);
  await page.addScriptTag({ type: 'module', content: `import * as s from '${ORIGIN}/stored.js';
    window.s = s; window.yes = () => true; window.of = (n, size = 4) => new Uint8Array(size).fill(n);
    window.first = async (u, v) => { const b = await s.stored(u, v); return b && [b[0], b.length]; };` });
  await page.waitForFunction(() => window.s);
});

test('keeps each account\'s workspaces apart until they are forgotten', async ({ page }) => {
  const got = await page.evaluate(async () => {
    await s.store('u1', 'a', of(1), yes); await s.store('u1', 'b', of(2), yes); await s.store('u2', 'a', of(3), yes);
    await s.store('u1', 'a', of(4, 9), yes);
    const before = [await first('u1', 'a'), await first('u1', 'b'), await first('u2', 'a'), await first('u2', 'b')];
    await s.forget('u1', 'a');
    const one = [await first('u1', 'a'), await first('u1', 'b')];
    await s.forgetAll();
    return [before, one, [await first('u1', 'b'), await first('u2', 'a')]];
  });
  expect(got).toEqual([[[4, 9], [2, 4], [3, 4], null], [null, [2, 4]], [null, null]]);
});

test('makes room by dropping what was used longest ago', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const third = Math.floor(s.MAX_STORED / 3), wait = () => new Promise(r => setTimeout(r, 5));
    for (const v of ['a', 'b', 'c']) { await s.store('u', v, of(1, third), yes); await wait(); }
    const all = [];
    for (const v of ['b', 'c', 'a']) { all.push(!!await first('u', v)); await wait(); } // a is the newest used now
    await s.store('u', 'd', of(1, third), yes);
    const left = []; for (const v of ['a', 'b', 'c', 'd']) left.push(!!await first('u', v));
    await s.store('u', 'e', of(1, s.MAX_STORED + 1), yes); // more than all of the room
    const over = [!!await first('u', 'e'), !!await first('u', 'd')];
    await s.store('u', 'd', of(1, s.MAX_STORED), yes);
    const alone = []; for (const v of ['a', 'c', 'd']) alone.push(!!await first('u', v));
    return { all, left, over, alone };
  });
  expect(got).toEqual({ all: [true, true, true], left: [true, false, true, true], over: [false, true], alone: [false, false, true] });
});

test('a write that fails or is cut short leaves what was there', async ({ page }) => {
  const got = await page.evaluate(async () => {
    await s.store('u', 'a', of(1), yes);
    const put = IDBObjectStore.prototype.put, out = [];
    // Full at the first or the second of a write's two stores, by an exception or a later abort.
    for (const [store, how] of [['sealed', 'throw'], ['use', 'throw'], ['use', 'abort']]) {
      IDBObjectStore.prototype.put = function (...a) {
        if (this.name !== store) return put.apply(this, a);
        if (how === 'throw') throw new DOMException('full', 'QuotaExceededError');
        const r = put.apply(this, a); this.transaction.abort(); return r;
      };
      await s.store('u', 'a', of(2), yes);
      IDBObjectStore.prototype.put = put;
      out.push(await first('u', 'a'));
    }
    return out;
  });
  expect(got).toEqual([[1, 4], [1, 4], [1, 4]]);
});

test('storage that is missing, refused or never answers holds nobody up', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const out = {}, real = Object.getOwnPropertyDescriptor(window, 'indexedDB') ?? Object.getOwnPropertyDescriptor(Window.prototype, 'indexedDB');
    for (const [name, value] of [['missing', undefined], ['refused', { open() { throw new DOMException('no', 'SecurityError'); } }], ['silent', { open: () => ({}) }]]) {
      Object.defineProperty(window, 'indexedDB', { configurable: true, value });
      const t = performance.now();
      const answers = await Promise.all([s.stored('u', 'a'), s.store('u', 'a', of(1), yes), s.forget('u', 'a'), s.forgetAll()]);
      out[name] = [answers.every(a => a == null), performance.now() - t < 3000];
    }
    Object.defineProperty(window, 'indexedDB', real);
    return out;
  });
  expect(got).toEqual({ missing: [true, true], refused: [true, true], silent: [true, true] });
});

test('nothing stays when everything is forgotten while something is being stored', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const out = [];
    for (let i = 0; i < 20; i++) {
      let open = true;
      const storing = s.store('u', 'a', of(1, 1 << 20), () => open);
      for (let n = 0; n < i; n++) await null;
      if (i % 2) await new Promise(r => setTimeout(r, i / 4));
      open = false;
      await Promise.all([storing, s.forgetAll()]);
      out.push(await first('u', 'a'));
    }
    return out.every(x => x === null);
  });
  expect(got).toBe(true);
});

test('a database left by an older release is neither needed nor touched', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const make = (name, stores) => new Promise((resolve, reject) => {
      const open = indexedDB.open(name, 1);
      open.onupgradeneeded = () => { for (const st of stores) open.result.createObjectStore(st).put('kept', 'u:a'); };
      open.onsuccess = () => { open.result.close(); resolve(); };
      open.onerror = () => reject(open.error);
    });
    const read = (name, store) => new Promise((resolve, reject) => {
      const open = indexedDB.open(name);
      open.onsuccess = () => {
        const get = open.result.transaction(store).objectStore(store).get('u:a');
        get.onsuccess = () => { open.result.close(); resolve(get.result); };
      };
      open.onerror = () => reject(open.error);
    });
    await make('kydrive-vault-history', ['history']); // history.ts, which releases before this one have
    await s.store('u', 'a', of(1), yes);
    const beside = await first('u', 'a');
    await s.forgetAll();
    const out = [beside, await first('u', 'a'), await read('kydrive-vault-history', 'history')];
    await new Promise(r => { indexedDB.deleteDatabase('kydrive-vault-sealed').onsuccess = r; });
    await make('kydrive-vault-sealed', ['other']); // a layout this release doesn't know
    const t = performance.now();
    await s.store('u', 'a', of(1), yes);
    return [...out, await first('u', 'a'), performance.now() - t < 1000];
  });
  expect(got).toEqual([[1, 4], null, 'kept', null, true]);
});
