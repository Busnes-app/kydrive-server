import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { test, expect } from '@playwright/test';
import { transformWithOxc } from 'vite';

// src/vault/stored.ts over a real IndexedDB: what a browser keeps of its workspaces' sealed
// histories, and that nothing which goes wrong with it is more than a history to read again.
const ORIGIN = 'http://history.localhost'; // a secure context, as the vault needs
const source = fileURLToPath(new URL('../src/vault/stored.ts', import.meta.url));

test.beforeEach(async ({ page, context }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one run is enough');
  const { code } = await transformWithOxc(await readFile(source, 'utf8'), 'stored.ts');
  await context.route(`${ORIGIN}/**`, route => route.request().url().endsWith('.js')
    ? route.fulfill({ contentType: 'text/javascript', body: code }) : route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>history</title>' }));
  await load(page);
});

// load is a page of the browser: another one is another tab. my is the mark of its session.
async function load(page) {
  await page.goto(ORIGIN);
  await page.addScriptTag({ type: 'module', content: `import * as s from '${ORIGIN}/stored.js';
    window.of = (n, size = 4) => new Uint8Array(size).fill(n);
    window.my = s.mark(); window.first = async (u, v, m = my) => { const b = await s.stored(u, v, m); return b && [b[0], b.length]; };
    window.rows = () => new Promise(done => { const open = indexedDB.open('kydrive-vault-sealed'); open.onsuccess = () => {
      const all = open.result.transaction('sealed').objectStore('sealed').getAllKeys(); all.onsuccess = () => { open.result.close(); done(all.result); }; }; });
    window.s = s;` });
  await page.waitForFunction(() => window.s);
}

test('keeps each account\'s workspaces apart until they are forgotten', async ({ page }) => {
  const got = await page.evaluate(async () => {
    await s.store('u1', 'a', of(1), my); await s.store('u1', 'b', of(2), my); await s.store('u2', 'a', of(3), my);
    await s.store('u1', 'a', of(4, 9), my);
    const before = [await first('u1', 'a'), await first('u1', 'b'), await first('u2', 'a'), await first('u2', 'b')];
    await s.forget('u1', 'a');
    const one = [await first('u1', 'a'), await first('u1', 'b')];
    await s.forgetAll();
    return [before, one, [await first('u1', 'b'), await first('u2', 'a')], await rows()];
  });
  expect(got).toEqual([[[4, 9], [2, 4], [3, 4], null], [null, [2, 4]], [null, null], []]);
});

test('makes room by dropping what was used longest ago', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const third = Math.floor(s.MAX_STORED / 3), wait = () => new Promise(r => setTimeout(r, 5));
    for (const v of ['a', 'b', 'c']) { await s.store('u', v, of(1, third), my); await wait(); }
    const all = [];
    for (const v of ['b', 'c', 'a']) { all.push(!!await first('u', v)); await wait(); } // a is the newest used now
    await s.store('u', 'd', of(1, third), my);
    const left = []; for (const v of ['a', 'b', 'c', 'd']) left.push(!!await first('u', v));
    await s.store('u', 'e', of(1, s.MAX_STORED + 1), my); // more than all of the room
    const over = [!!await first('u', 'e'), !!await first('u', 'd')];
    await s.store('u', 'd', of(1, s.MAX_STORED), my);
    const alone = []; for (const v of ['a', 'c', 'd']) alone.push(!!await first('u', v));
    return { all, left, over, alone };
  });
  expect(got).toEqual({ all: [true, true, true], left: [true, false, true, true], over: [false, true], alone: [false, false, true] });
});

test('a write that fails or is cut short leaves what was there', async ({ page }) => {
  const got = await page.evaluate(async () => {
    await s.store('u', 'a', of(1), my);
    const put = IDBObjectStore.prototype.put, out = [];
    // Full at the first or the second of a write's two stores, by an exception or a later abort.
    for (const [store, how] of [['sealed', 'throw'], ['use', 'throw'], ['use', 'abort']]) {
      IDBObjectStore.prototype.put = function (...a) {
        if (this.name !== store) return put.apply(this, a);
        if (how === 'throw') throw new DOMException('full', 'QuotaExceededError');
        const r = put.apply(this, a); this.transaction.abort(); return r;
      };
      await s.store('u', 'a', of(2), my);
      IDBObjectStore.prototype.put = put;
      out.push(await first('u', 'a'));
    }
    // Reading needs no room: noting that it was used may fail.
    IDBObjectStore.prototype.put = () => { throw new DOMException('full', 'QuotaExceededError'); };
    out.push(await first('u', 'a'));
    await new Promise(r => setTimeout(r, 50));
    out.push(await first('u', 'a'));
    IDBObjectStore.prototype.put = put;
    return out;
  });
  expect(got).toEqual([[1, 4], [1, 4], [1, 4], [1, 4], [1, 4]]);
});

test('storage that is missing, refused or never answers holds nobody up', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const out = {}, real = Object.getOwnPropertyDescriptor(window, 'indexedDB') ?? Object.getOwnPropertyDescriptor(Window.prototype, 'indexedDB');
    for (const [name, value] of [['missing', undefined], ['refused', { open() { throw new DOMException('no', 'SecurityError'); } }], ['silent', { open: () => ({}) }]]) {
      Object.defineProperty(window, 'indexedDB', { configurable: true, value });
      const t = performance.now();
      const answers = await Promise.all([s.stored('u', 'a', my), s.store('u', 'a', of(1), my), s.forget('u', 'a'), s.forgetAll()]);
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
      const mine = s.mark(), storing = s.store('u', 'a', of(1, 1 << 20), mine);
      for (let n = 0; n < i; n++) await null;
      if (i % 2) await new Promise(r => setTimeout(r, i / 4));
      await Promise.all([storing, s.forgetAll()]);
      out.push(await first('u', 'a', mine), (await rows()).length);
    }
    return out.every(x => !x);
  });
  expect(got).toBe(true);
});

test('a tab unlocked before a sign-out in another one stores and reads nothing after it', async ({ page, context }) => {
  const other = await context.newPage();
  await load(other);
  await page.evaluate(() => s.store('u', 'a', of(1), my));
  expect(await other.evaluate(() => first('u', 'a'))).toEqual([1, 4]);
  await other.evaluate(() => s.forgetAll());
  // The first tab goes on for a while, then somebody unlocks again in the other one.
  expect(await page.evaluate(async () => { await s.store('u', 'a', of(2), my); return [await first('u', 'a'), await rows()]; })).toEqual([null, []]);
  await other.evaluate(async () => { window.my = s.mark(); await s.store('u', 'b', of(3), my); });
  expect(await page.evaluate(async () => { await s.store('u', 'a', of(2), my); return [await first('u', 'a'), await first('u', 'b'), await rows()]; })).toEqual([null, null, ['u:b']]);
  expect(await other.evaluate(() => first('u', 'b'))).toEqual([3, 4]);
  // Even one that landed because its tab still saw the old mark goes with the next that is stored.
  expect(await other.evaluate(async () => {
    localStorage.setItem('kydrive-vault-keeping', 'old'); await s.store('u', 'late', of(2), 'old');
    localStorage.setItem('kydrive-vault-keeping', my); await s.store('u', 'b', of(4), my); await s.store('u', 'c', of(5), my);
    return [await first('u', 'late'), await rows()];
  })).toEqual([null, ['u:b', 'u:c']]);
  await other.close();
});

test('a sign-out whose page is gone before anything is deleted is finished at the next start', async ({ page }) => {
  // Another tab's work holds the storage for longer than a sign-out waits.
  const got = await page.evaluate(async () => {
    await s.store('u', 'a', of(1), my); await s.store('u', 'b', of(2), my);
    const db = await new Promise(r => { const o = indexedDB.open('kydrive-vault-sealed'); o.onsuccess = () => r(o.result); });
    const tx = db.transaction(['sealed', 'use'], 'readwrite'), store = tx.objectStore('sealed');
    let hold = true;
    const spin = () => { if (hold) store.get('x').onsuccess = spin; };
    spin();
    const t = performance.now();
    await s.forgetAll();
    const waited = performance.now() - t;
    window.release = () => { hold = false; db.close(); };
    return [waited > 1500 && waited < 3500, localStorage.getItem('kydrive-vault-keeping'), localStorage.getItem('kydrive-vault-forgetting')];
  });
  expect(got).toEqual([true, null, '1']);
  await page.goto('about:blank');
  // The deletion may or may not have run as the page went; put a row of before back to be sure.
  await load(page);
  const after = await page.evaluate(async () => {
    localStorage.setItem('kydrive-vault-keeping', 'before'); await s.store('u', 'a', of(1), 'before');
    localStorage.removeItem('kydrive-vault-keeping'); localStorage.setItem('kydrive-vault-forgetting', '1');
    window.my = s.mark(); await s.store('u', 'c', of(3), my); // somebody unlocked before the sweep
    const seen = await first('u', 'a');
    await s.finishForgetting();
    const left = await rows();
    await s.finishForgetting();
    return [seen, left, await first('u', 'c'), localStorage.getItem('kydrive-vault-forgetting')];
  });
  expect(after).toEqual([null, ['u:c'], [3, 4], null]);
});

test('a connection never stands in the way of a newer layout or of deleting the database', async ({ page }) => {
  const got = await page.evaluate(async () => {
    const real = indexedDB.open.bind(indexedDB), opened = [];
    // Every connection is held open by a page that is slow to finish.
    IDBFactory.prototype.open = new Proxy(IDBFactory.prototype.open, { apply(open, self, args) { const r = Reflect.apply(open, self, args); r.addEventListener('success', () => { opened.push(r.result); }); return r; } });
    const close = IDBDatabase.prototype.close;
    let slow = true; IDBDatabase.prototype.close = function () { if (!slow) close.call(this); };
    await s.store('u', 'a', of(1), my);
    slow = false; // the connection is still open, as in a tab that was suspended
    const blocked = await new Promise(r => { const d = indexedDB.deleteDatabase('kydrive-vault-sealed'); d.onblocked = () => r('blocked'); d.onsuccess = () => r('deleted'); });
    // One that must wait for another's connection opens once that is gone, and is closed again.
    const old = await new Promise(r => { const o = real('kydrive-vault-sealed', 1); o.onupgradeneeded = () => { o.result.createObjectStore('sealed'); o.result.createObjectStore('use'); }; o.onsuccess = () => r(o.result); });
    const wipe = indexedDB.deleteDatabase('kydrive-vault-sealed'), wiped = new Promise(r => { wipe.onsuccess = r; });
    const storing = s.store('u', 'a', of(2), my);
    setTimeout(() => { old.close(); }, 200);
    await wiped; await storing;
    return [blocked, opened.length > 1, await first('u', 'a')];
  });
  expect(got).toEqual(['deleted', true, [2, 4]]);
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
    await s.store('u', 'a', of(1), my);
    const beside = await first('u', 'a');
    await s.forgetAll();
    const out = [beside, await first('u', 'a'), await read('kydrive-vault-history', 'history')];
    await new Promise(r => { indexedDB.deleteDatabase('kydrive-vault-sealed').onsuccess = r; });
    await make('kydrive-vault-sealed', ['other']); // a layout this release doesn't know
    const t = performance.now();
    await s.store('u', 'a', of(1), my);
    return [...out, await first('u', 'a'), performance.now() - t < 1000];
  });
  expect(got).toEqual([[1, 4], null, 'kept', null, true]);
});
