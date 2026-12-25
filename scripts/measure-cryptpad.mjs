// CryptPad stack cost harness (whole-drive E2E decision D7). Synthetic documents and accounts only.
//   node scripts/measure-cryptpad.mjs --dry-run              check profiles and the summarizer
//   node scripts/measure-cryptpad.mjs --summarize run*.json  print median and range tables
// TestVaultCryptPadMeasure launches it with the staged stack; scripts/measure-cryptpad.sh runs the matrix.
import assert from 'node:assert/strict';
import { readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { execFileSync } from 'node:child_process';

// real = Office editors in their own Chrome; the rest are protocol editors (see the spec's Method).
export const PROFILES = {
  'docx-1': { format: 'docx', docs: 1, editors: 1, real: 1 },
  'docx-5': { format: 'docx', docs: 1, editors: 5, real: 3 },
  'docx-20': { format: 'docx', docs: 1, editors: 20, real: 3 },
  'docx-10x2': { format: 'docx', docs: 10, editors: 2, real: 3 },
  'docx-20x1': { format: 'docx', docs: 20, editors: 1, real: 3 },
  'xlsx-5': { format: 'xlsx', docs: 1, editors: 5, real: 3 },
  'pptx-5': { format: 'pptx', docs: 1, editors: 5, real: 3 },
};
const FIXTURES = { docx: 'edit.docx', xlsx: 'budget.xlsx', pptx: 'deck.pptx' };
const CHARS_PER_SECOND = 3; // per editor, continuous: about 36 words per minute
const WARMUP_SECONDS = 30;
const SAMPLE_MS = 1000;
const SOCKETS_PER_PAGE = 6; // protocol editors per linked browser page
const MiB = 1 << 20;

export function profileFrom(env) {
  const base = PROFILES[env.KYDRIVE_CRYPTPAD_PROFILE];
  assert.ok(base, 'Set KYDRIVE_CRYPTPAD_PROFILE to one of ' + Object.keys(PROFILES).join(', '));
  const exportMinutes = Number(env.KYDRIVE_CRYPTPAD_EXPORT_MINUTES ?? 0);
  const seconds = Number(env.KYDRIVE_CRYPTPAD_SECONDS ?? 180);
  assert.ok([0, 1, 2, 5].includes(exportMinutes), 'Export interval is 0 (off), 1, 2 or 5 minutes');
  assert.ok(Number.isInteger(seconds) && seconds >= 30, 'Run for at least 30 seconds');
  assert.ok(base.real >= 1 && base.real <= base.docs * base.editors);
  // Exports need an Office editor in every document, or the run would understate their cost.
  assert.ok(!exportMinutes || Math.ceil(base.real / base.editors) >= base.docs,
    'Export runs need an Office editor in every document');
  const accounts = base.real + Math.ceil((base.docs * base.editors - base.real) / SOCKETS_PER_PAGE);
  return { name: env.KYDRIVE_CRYPTPAD_PROFILE, ...base, accounts, exportMinutes, seconds, charsPerSecond: CHARS_PER_SECOND };
}

export function quantile(values, q) {
  const sorted = values.filter(Number.isFinite).sort((a, b) => a - b);
  if (!sorted.length) return NaN;
  return sorted[Math.min(sorted.length - 1, Math.ceil(q * sorted.length) - 1)];
}
const median = values => quantile(values, 0.5);

// Largest count in any rolling window of `width` ms over cumulative [t, total] samples.
export function windowMax(samples, width) {
  let best = 0;
  for (let i = 0, j = 0; i < samples.length; i++) {
    while (samples[i][0] - samples[j][0] > width) j++;
    best = Math.max(best, samples[i][1] - samples[j][1]);
  }
  return best;
}

// ---- Host samplers -------------------------------------------------------------------------
function readText(path) {
  try { return readFileSync(path, 'utf8'); } catch { return ''; }
}
// A container's cgroup v2 directory, from its init process, whatever the Docker cgroup driver.
function cgroupDir(id) {
  const pid = execFileSync('docker', ['inspect', '-f', '{{.State.Pid}}', id], { encoding: 'utf8' }).trim();
  const path = /^0::(\/.*)$/m.exec(readText('/proc/' + pid + '/cgroup'))?.[1];
  assert.ok(path, 'No cgroup v2 path for container ' + id);
  return '/sys/fs/cgroup' + path + '/';
}
function cgroupSample(dir) {
  const stat = Object.fromEntries(readText(dir + 'memory.stat').trim().split('\n').map(line => line.split(' ')));
  const cpu = Object.fromEntries(readText(dir + 'cpu.stat').trim().split('\n').map(line => line.split(' ')));
  const events = Object.fromEntries(readText(dir + 'memory.events').trim().split('\n').map(line => line.split(' ')));
  const current = Number(readText(dir + 'memory.current'));
  assert.ok(current > 0 && cpu.usage_usec && stat.inactive_file !== undefined && events.oom_kill !== undefined &&
    readText(dir + 'memory.peak'), 'Unreadable cgroup counters in ' + dir);
  return {
    ws: current - Number(stat.inactive_file ?? 0), anon: Number(stat.anon ?? 0), peak: Number(readText(dir + 'memory.peak')),
    cpu: Number(cpu.usage_usec ?? 0) / 1e6, oom: Number(events.oom_kill ?? 0),
  };
}
const ticks = 100; // USER_HZ on Linux
function procTable() {
  const table = new Map();
  for (const name of readdirSync('/proc')) {
    if (!/^\d+$/.test(name)) continue;
    const raw = readText('/proc/' + name + '/stat');
    const fields = raw.slice(raw.lastIndexOf(')') + 2).split(' ');
    if (fields.length > 13) table.set(Number(name), { ppid: Number(fields[1]), cpu: (Number(fields[11]) + Number(fields[12])) / ticks });
  }
  return table;
}
function tree(root, table) {
  const out = new Set([root]);
  for (let grew = true; grew;) {
    grew = false;
    for (const [pid, { ppid }] of table) if (out.has(ppid) && !out.has(pid)) { out.add(pid); grew = true; }
  }
  return [...out].filter(pid => table.has(pid));
}
function pss(pid) {
  return Number(/^Pss:\s+(\d+)/m.exec(readText('/proc/' + pid + '/smaps_rollup'))?.[1] ?? 0) * 1024;
}
// CPU of a Chrome tree, including exited children up to their last sample.
function browserMeter(root) {
  const seen = new Map();
  return table => {
    let memory = 0;
    for (const pid of tree(root, table)) {
      seen.set(pid, table.get(pid).cpu);
      memory += pss(pid);
    }
    return { pss: memory, cpu: [...seen.values()].reduce((a, b) => a + b, 0) };
  };
}
function relayStorage(id) {
  const out = execFileSync('docker', ['exec', id, 'du', '-sb', '/cryptpad/datastore', '/cryptpad/data', '/cryptpad/blob'], { encoding: 'utf8' });
  return Object.fromEntries(out.trim().split('\n').map(line => {
    const [bytes, path] = line.split('\t');
    return [path.split('/').pop(), Number(bytes)];
  }));
}

// ---- In-page protocol editor ----------------------------------------------------------------
// Uses the page's own linked device and witness checkpoint, like a CryptPad client: one socket,
// JOIN every binding room, answer relay PINGs, renew every 25 seconds and send MSGs at the real
// editors' rate. In an Office room it replays recent signed frames from that room; a room with no
// validate key (protocol-only documents) gets random ciphertext of the calibrated size.
async function protocolEditor({ drive, gateway, witness, file, invite, create }) {
  const call = (action, data) => {
    const result = JSON.parse(globalThis.kyDriveVault(action, JSON.stringify(data)));
    if (result.error) throw Error(result.error);
    return result.value;
  };
  const api = async (method, path, data) => {
    const body = data === undefined ? undefined : JSON.stringify(data);
    const headers = { ...call('sign', { Origin: drive, Method: method, Path: path, Body: body ? new TextEncoder().encode(body).toBase64() : '' }), 'KyDrive-Vault-Format': '2' };
    if (body) headers['Content-Type'] = 'application/json';
    const result = await fetch(drive + path, { method, body, headers, credentials: 'omit', redirect: 'error' });
    if (!result.ok) throw Error('Vault request failed (' + result.status + ')');
    return result;
  };
  const path = '/api/vaults/' + invite.vault + '/files/' + file + '/editor';
  if (create) {
    const room = crypto.randomUUID().replaceAll('-', '');
    const binding = call('bindEditor', { File: file, Source: 1, Rooms: [room], EditCapability: crypto.randomUUID() });
    await api('PUT', path, { binding, checkpoint: call('openEditor', { File: file, Binding: binding }).checkpoint });
  }
  const session = call('openEditor', { File: file, Binding: await (await api('GET', path)).json() });
  let checkpoint = session.checkpoint;
  const lease = async () => {
    const fresh = await fetch(witness + '/v1/logs/' + checkpoint.head.log, { credentials: 'omit' });
    if (!fresh.ok) throw Error('Witness refused (' + fresh.status + ')');
    checkpoint = await fresh.json();
    call('refreshCheckpoint', checkpoint);
    return (await (await api('POST', path + '/session', { checkpoint, edit: true })).json()).token;
  };
  const s = { sent: 0, sentBytes: 0, received: 0, receivedBytes: 0, errors: 0, renewals: 0, renewFailures: 0, closed: 0 };
  let seq = 0;
  const joined = new Set();
  const rings = new Map();
  const socket = new WebSocket(gateway.replace(/^https/, 'wss') + '/cryptpad_websocket?room=' + session.rooms[0],
    ['kydrive-vault', 'grant.' + await lease()]);
  socket.addEventListener('close', () => { s.closed++; });
  const ready = new Promise((resolve, reject) => {
    setTimeout(() => reject(Error('Protocol editor join timed out')), 15000);
    socket.addEventListener('close', event => reject(Error('Gateway closed (' + event.code + ')')));
    socket.addEventListener('message', event => {
      const frame = JSON.parse(event.data);
      if (frame[2] === 'IDENT') for (const room of session.rooms) socket.send(JSON.stringify([++seq, 'JOIN', room]));
      else if (frame[1] === 'JACK') { joined.add(frame[2]); if (joined.size === session.rooms.length) resolve(); }
      else if (frame[1] === 'ERROR') { s.errors++; s.lastError = event.data.slice(0, 300); }
      else if (frame[1] === '' && frame[2] === 'PING') { frame[2] = 'PONG'; socket.send(JSON.stringify(frame)); }
      else if (frame[2] === 'MSG') {
        s.received++; s.receivedBytes += event.data.length;
        // Keep recent signed frames: the relay verifies each against the room's validate key.
        const ring = rings.get(frame[3]) ?? [];
        rings.set(frame[3], ring);
        if (ring.push(frame[4]) > 64) ring.shift();
      }
    });
  });
  await ready;
  const renew = setInterval(async () => {
    try { socket.send(JSON.stringify({ grant: await lease() })); s.renewals++; } catch { s.renewFailures++; }
  }, 25000);
  let typing;
  globalThis.protocolEditors ??= [];
  globalThis.protocolEditors.push({
    stats: () => ({ ...s, open: socket.readyState === WebSocket.OPEN }),
    start(room, intervalMs, size, replayOnly) {
      const bytes = new Uint8Array(Math.ceil(size * 3 / 4));
      typing = setInterval(() => {
        if (socket.readyState !== WebSocket.OPEN) return;
        const ring = rings.get(room);
        if (replayOnly && !ring?.length) return; // a validated room refuses unsigned frames
        const payload = ring?.length ? ring[Math.floor(Math.random() * ring.length)] : crypto.getRandomValues(bytes).toBase64().slice(0, size);
        const frame = JSON.stringify([++seq, 'MSG', room, payload]);
        socket.send(frame);
        s.sent++; s.sentBytes += frame.length;
      }, intervalMs);
    },
    stop() { clearInterval(typing); clearInterval(renew); socket.close(); },
  });
  return { rooms: session.rooms, index: globalThis.protocolEditors.length - 1 };
}

// ---- Office editors --------------------------------------------------------------------------
function sdkFrame(page) {
  const frame = page.frames().find(frame => /\/apps\/(document|spreadsheet|presentation)editor\/main\//.test(frame.url()));
  assert.ok(frame, 'Office iframe must be open');
  return frame;
}
// One steady typing loop per real editor. DOCX types keys; XLSX and PPTX edit through the SDK
// (as deploy/vault-browser/cryptpad-proof.mjs does), then push the change as CryptPad's save does.
// Types until control.stop is set at the end of the measurement window.
async function typeLoop(client, format, cps, control, label) {
  const { page } = client;
  const sdk = sdkFrame(page);
  let typed = 0;
  if (format === 'docx') {
    await sdk.getByText('Got it', { exact: true }).click({ timeout: 600 }).catch(() => {});
    await sdk.locator('#id_viewer_overlay').click({ position: { x: 400, y: 135 }, timeout: 5000 });
    await page.keyboard.press('Control+End');
    await page.keyboard.insertText(' ' + label + ' ');
  } else if (format === 'pptx') {
    await sdk.evaluate(label => {
      const api = window.AscBuilder.Slide.Api;
      window.AscCommon.History.Create_NewPoint(0);
      const shape = api.CreateShape('rect', 4400000, 480000, api.CreateNoFill(), api.CreateStroke(0, api.CreateNoFill()));
      shape.SetPosition(1900000, 3300000);
      shape.GetDocContent().GetElement(0).AddText(label + ' ');
      api.GetPresentation().GetSlideByIndex(0).AddObject(shape);
      globalThis.measureShape = shape;
      window.Asc.editor.asc_Save();
    }, label);
  }
  const interval = format === 'docx' ? 1000 / cps : 1000;
  for (let next = Date.now(); !control.stop; next += interval) {
    await new Promise(resolve => setTimeout(resolve, Math.max(0, next - Date.now())));
    if (control.stop) break;
    const chars = format === 'docx' ? 'x' : 'x'.repeat(cps);
    typed += chars.length;
    if (format === 'docx') await page.keyboard.insertText(chars);
    else await sdk.evaluate(({ format, label, typed }) => {
      if (format === 'xlsx') window.AscBuilder.Cell.Api.GetActiveSheet().GetRange('H10').SetValue(label + ' ' + 'x'.repeat(typed));
      else {
        window.AscCommon.History.Create_NewPoint(0);
        globalThis.measureShape.GetDocContent().GetElement(0).AddText('x'.repeat(typed % 7 + 1));
      }
      window.Asc.editor.asc_Save();
    }, { format, label, typed });
  }
  return typed;
}

async function run(stack, profile) {
  const { chromium } = await import('../web/node_modules/playwright-core/index.mjs');
  const { stageCryptPad } = await import('../deploy/vault-browser/cryptpad-proof.mjs');
  const { drive, editor, witness, gateway, pin, fixture, stats, containers } = stack;
  const total = profile.docs * profile.editors;
  assert.ok(stack.users.length >= profile.accounts, 'Not enough staged accounts');
  const label = profile.format.toUpperCase();
  const args = ['--ignore-certificate-errors-spki-list=' + pin];
  const servers = [];
  const launch = async () => {
    const server = await chromium.launchServer({ channel: 'chrome', args });
    servers.push(server);
    return { browser: await chromium.connect(server.wsEndpoint()), pid: server.process().pid };
  };
  const stopOffice = await stageCryptPad(fixture, editor, gateway);
  const result = { profile: { ...profile, relayLimit: stack.relayLimit }, project: stack.project, started: new Date().toISOString(), errors: [] };
  try {
    const shared = await launch();
    // Editor slots fill documents in order; the first `real` slots are Office editors in their own
    // Chrome. Protocol slots share linked pages in the shared Chrome, SOCKETS_PER_PAGE per page.
    const slots = Array.from({ length: total }, (_, i) => ({ i, doc: Math.floor(i / profile.editors), real: i < profile.real }));
    const clients = [];
    for (const slot of slots) {
      if (!slot.real && clients.at(-1)?.slots.length < SOCKETS_PER_PAGE && !clients.at(-1).real) {
        clients.at(-1).slots.push(slot);
        continue;
      }
      const host = slot.real ? await launch() : shared;
      const context = await host.browser.newContext();
      clients.push({ ...slot, slots: [slot], user: stack.users[clients.length], host, context, page: await context.newPage(), closes: 0, frames: [] });
    }
    const status = client => client.page.getByRole('status');
    const passphrase = 'qa-measure-vault-passphrase';
    for (const client of clients) {
      const login = await client.context.request.post(drive + '/api/auth/login', {
        data: { username: client.user, password: 'SuperSecretPass123!' },
      });
      assert.equal(login.status(), 200, 'login ' + client.user);
      await client.page.goto(editor);
      await client.page.getByRole('button', { name: 'Link this browser' }).click();
      await client.page.getByRole('button', { name: 'Approve', exact: true }).click();
      await client.page.waitForURL(editor + '/');
      await client.page.getByLabel('Vault passphrase').fill(passphrase);
      await client.page.getByRole('button', { name: 'Create vault key' }).click();
      await status(client).filter({ hasText: 'Vault key ready' }).waitFor();
    }
    const [owner, ...members] = clients;
    await owner.page.getByRole('button', { name: 'Create personal vault', exact: true }).click();
    await status(owner).filter({ hasText: 'Verified and opened personal vault' }).waitFor();
    for (const member of members) {
      const [user, fingerprint] = (await member.page.locator('#identity').textContent()).split(' · ');
      await owner.page.getByLabel('Member account ID').fill(user);
      await owner.page.getByLabel('Independently verified member fingerprint').fill(fingerprint);
      await owner.page.getByRole('button', { name: 'Add editor' }).click();
      await owner.page.locator('#members').filter({ hasText: user + ' (' }).waitFor();
      await status(owner).filter({ hasText: 'Verified and opened shared vault' }).waitFor();
    }
    const invite = await owner.page.getByLabel('Invitation to share independently').inputValue();
    for (const member of members) {
      await member.page.getByLabel('Verified vault invitation').fill(invite);
      await member.page.getByRole('button', { name: 'Open shared vault' }).click();
      await status(member).filter({ hasText: 'Verified and opened shared vault' }).waitFor();
    }
    const source = readFileSync(fixture + '/fixtures/' + FIXTURES[profile.format]);
    const files = [];
    for (let doc = 0; doc < profile.docs; doc++) {
      await owner.page.getByLabel('File ID').fill('');
      await owner.page.getByLabel('Revision', { exact: true }).fill('1');
      await owner.page.getByLabel('File to encrypt').setInputFiles({ name: FIXTURES[profile.format], mimeType: 'application/octet-stream', buffer: source });
      await owner.page.getByRole('button', { name: 'Save encrypted revision' }).click();
      await status(owner).filter({ hasText: 'Saved encrypted revision 1' }).waitFor();
      files.push(await owner.page.getByLabel('File ID').inputValue());
      await status(owner).filter({ hasText: 'Saved encrypted revision 1' }).evaluate(node => { node.textContent = ''; });
    }

    // Real Office editors first, one at a time, as the runbook requires.
    for (const client of clients.filter(c => c.real)) {
      client.page.on('websocket', socket => {
        if (new URL(socket.url()).origin !== gateway.replace(/^https/, 'wss')) return;
        socket.on('close', () => { client.closes++; });
        socket.on('framesent', ({ payload }) => {
          if (typeof payload !== 'string' || payload[0] !== '[') return;
          const frame = JSON.parse(payload);
          if (frame[1] === 'MSG') client.frames.push([Date.now(), 'sent', frame[2], payload.length]);
        });
        socket.on('framereceived', ({ payload }) => {
          if (typeof payload !== 'string') return;
          const frame = JSON.parse(payload);
          if (frame[2] === 'MSG') client.frames.push([Date.now(), 'received', frame[3], payload.length]);
        });
      });
      await client.page.getByLabel('File ID').fill(files[client.doc]);
      await client.page.getByLabel('Revision', { exact: true }).fill('1');
      await client.page.getByLabel('Office format', { exact: true }).selectOption(profile.format);
      await client.page.getByRole('button', { name: 'Edit together' }).click();
      await status(client).filter({ hasText: label + ' editor ready' }).waitFor({ timeout: 60000 });
    }
    const typingControl = { stop: false };
    const typing = clients.filter(c => c.real).map(c => typeLoop(c, profile.format, profile.charsPerSecond, typingControl, 'editor' + c.i)
      .catch(error => { result.errors.push('typing ' + c.i + ': ' + error.message); return 0; }));
    // Calibrate protocol editors on the real editors' own traffic.
    await new Promise(resolve => setTimeout(resolve, WARMUP_SECONDS * 1000));
    const sent = clients.filter(c => c.real).flatMap(c => c.frames.filter(f => f[1] === 'sent' && f[0] > Date.now() - (WARMUP_SECONDS - 10) * 1000));
    const rooms = Object.entries(Object.groupBy(sent, f => f[2])).sort((a, b) => b[1].length - a[1].length);
    // The room each document's Office editors type into.
    const typedRoom = new Map(clients.filter(c => c.real).map(c => [c.doc,
      Object.entries(Object.groupBy(c.frames.filter(f => f[1] === 'sent'), f => f[2])).sort((a, b) => b[1].length - a[1].length)[0]?.[0]]));
    const perEditorPerSecond = sent.length / profile.real / (WARMUP_SECONDS - 10);
    assert.ok(perEditorPerSecond > 0, 'Real editors sent no room messages while typing');
    result.calibration = {
      msgPerEditorPerSecond: perEditorPerSecond, medianFrameBytes: median(sent.map(f => f[3])),
      p95FrameBytes: quantile(sent.map(f => f[3]), 0.95), busiestRoomShare: rooms[0][1].length / sent.length,
    };
    const intervalMs = Math.round(1000 / perEditorPerSecond);
    for (const client of clients.filter(c => !c.real)) {
      for (const slot of client.slots) {
        const create = !slots.some(other => other.doc === slot.doc && other.i < slot.i);
        const { rooms: bound, index } = await client.page.evaluate(protocolEditor,
          { drive, gateway, witness, file: files[slot.doc], invite: JSON.parse(invite), create });
        const typed = typedRoom.get(slot.doc);
        assert.ok(!typed || bound.includes(typed), 'Office room outside the signed binding');
        await client.page.evaluate(([index, room, ms, size, replayOnly]) => globalThis.protocolEditors[index].start(room, ms, size, replayOnly),
          [index, typed ?? bound[0], intervalMs, result.calibration.medianFrameBytes, Boolean(typed)]);
      }
    }

    // Measurement window. Setup spread source addresses (see TestVaultCryptPadMeasure); from here
    // every browser shares one address again, as behind one office NAT.
    assert.equal((await fetch(stats, { method: 'POST' })).status, 204);
    const table0 = procTable();
    const meters = clients.filter(c => c.real).map(c => ({ c, read: browserMeter(c.host.pid) }));
    const sharedMeter = browserMeter(shared.pid);
    const cgroups = { gateway: cgroupDir(containers.gateway), relay: cgroupDir(containers.relay) };
    const samples = [];
    const read = async () => {
      const table = procTable();
      samples.push({
        t: Date.now(), drive: await (await fetch(stats)).json(),
        gateway: cgroupSample(cgroups.gateway), relay: cgroupSample(cgroups.relay),
        real: meters.map(m => m.read(table)), shared: sharedMeter(table),
      });
    };
    void table0;
    const storage0 = relayStorage(containers.relay);
    await read();
    const start = Date.now();
    const exports = [];
    const exporters = profile.exportMinutes ? clients.filter(c => c.real && !clients.some(o => o.real && o.doc === c.doc && o.i < c.i)) : [];
    const exportLoops = exporters.map(async (client, n) => {
      const every = profile.exportMinutes * 60000;
      for (let at = start + every * (n + 1) / exporters.length; at < start + profile.seconds * 1000; at += every) {
        await new Promise(resolve => setTimeout(resolve, at - Date.now()));
        const upload = client.page.waitForRequest(r => r.method() === 'PUT' && r.url().includes('/versions/'), { timeout: 60000 });
        const t0 = Date.now();
        const cpu0 = browserMeter(client.host.pid)(procTable()).cpu;
        await client.page.evaluate(() => document.querySelector('#save-office').click());
        try {
          const bytes = (await upload).postDataBuffer().length;
          await status(client).filter({ hasText: new RegExp('Saved encrypted ' + label + ' revision') }).waitFor({ timeout: 60000 });
          exports.push({ doc: client.doc, ms: Date.now() - t0, bytes, exporterCpu: browserMeter(client.host.pid)(procTable()).cpu - cpu0 });
          await status(client).evaluate(node => { node.textContent = ''; });
        } catch (error) {
          result.errors.push('export ' + client.doc + ': ' + error.message);
        }
      }
    });
    while (Date.now() < start + profile.seconds * 1000) {
      await new Promise(resolve => setTimeout(resolve, SAMPLE_MS - ((Date.now() - start) % SAMPLE_MS)));
      await read();
    }
    await Promise.all(exportLoops);
    const storage1 = relayStorage(containers.relay);
    const protocol = (await Promise.all(clients.filter(c => !c.real)
      .map(c => c.page.evaluate(() => globalThis.protocolEditors.map(editor => editor.stats()))))).flat();
    const real = clients.filter(c => c.real).map(c => {
      const window = c.frames.filter(f => f[0] >= start);
      return {
        doc: c.doc, closes: c.closes, sent: window.filter(f => f[1] === 'sent').length,
        received: window.filter(f => f[1] === 'received').length,
      };
    });
    typingControl.stop = true;
    await Promise.all(typing);
    // A loop that stopped early (an error, a closed page) would understate the load.
    const expected = result.calibration.msgPerEditorPerSecond * profile.seconds;
    for (const r of real) if (!r.closes && r.sent < 0.9 * expected) result.errors.push(`editor on doc ${r.doc} sent ${r.sent} of ~${Math.round(expected)} messages`);
    result.window = summarizeSamples(samples, profile.seconds);
    result.driveTotals = samples.at(-1).drive; // since KyDrive started, setup included
    result.history = Object.fromEntries(Object.keys(storage1).map(key => [key, storage1[key] - storage0[key]]));
    result.exports = exports;
    result.realEditors = real;
    result.protocolEditors = protocol;
    result.cleanly = real.every(r => r.closes === 0) && protocol.every(p => p.open && !p.closed && !p.renewFailures && !p.errors) && !result.errors.length;
  } finally {
    for (const server of servers) await server.close().catch(() => {});
    await stopOffice();
  }
  return result;
}

export function summarizeSamples(samples, seconds) {
  const first = samples[0], last = samples.at(-1);
  const span = (last.t - first.t) / 1000;
  const service = key => ({
    peakMiB: Math.max(...samples.map(s => s[key].ws)) / MiB, p95MiB: quantile(samples.map(s => s[key].ws), 0.95) / MiB,
    cgroupPeakMiB: last[key].peak / MiB, cpuSeconds: last[key].cpu - first[key].cpu, oomKills: last[key].oom,
  });
  const serviceBytes = samples.map(s => s.gateway.ws + s.relay.ws);
  const stackBytes = samples.map((s, n) => serviceBytes[n] + s.drive.rss_kib * 1024);
  const d = key => last.drive[key] - first.drive[key];
  const checks = samples.map(s => [s.t, s.drive.relay_checks]);
  const requests = samples.map(s => [s.t, s.drive.requests]);
  const realBrowsers = first.real.map((_, n) => ({
    peakPssMiB: Math.max(...samples.map(s => s.real[n].pss)) / MiB, p95PssMiB: quantile(samples.map(s => s.real[n].pss), 0.95) / MiB,
    cpuSeconds: last.real[n].cpu - first.real[n].cpu,
  }));
  return {
    seconds: span, samples: samples.length, plannedSeconds: seconds,
    gateway: service('gateway'), relay: service('relay'),
    drive: {
      peakMiB: Math.max(...samples.map(s => s.drive.rss_kib)) / 1024, p95MiB: quantile(samples.map(s => s.drive.rss_kib), 0.95) / 1024,
      hwmMiB: last.drive.hwm_kib / 1024, cpuSeconds: d('cpu_s'),
      requestsPerMinute: d('requests') / span * 60, peakRequestsPerMinute: windowMax(requests, 60000),
      relayChecksPerMinute: d('relay_checks') / span * 60, peakRelayChecksPerMinute: windowMax(checks, 60000),
      relayRefused: d('relay_refused'), limited: d('limited'), sessions: d('sessions'),
      firstRefusedSecond: ((samples.find(s => s.drive.relay_refused > first.drive.relay_refused)?.t ?? NaN) - first.t) / 1000,
      versionPuts: d('version_puts'), versionBytes: d('version_bytes'),
      checkpointPuts: d('checkpoint_puts'), checkpointBytes: d('checkpoint_bytes'), dataBytes: d('data_bytes'),
    },
    services: { peakMiB: Math.max(...serviceBytes) / MiB, p95MiB: quantile(serviceBytes, 0.95) / MiB },
    stack: { peakMiB: Math.max(...stackBytes) / MiB, p95MiB: quantile(stackBytes, 0.95) / MiB },
    realBrowsers,
    protocolBrowser: {
      peakPssMiB: Math.max(...samples.map(s => s.shared.pss)) / MiB, cpuSeconds: last.shared.cpu - first.shared.cpu,
    },
  };
}

// ---- Summary tables --------------------------------------------------------------------------
const fmt = (values, digits = 0) => {
  const m = median(values);
  if (!Number.isFinite(m)) return 'n/a';
  const lo = Math.min(...values), hi = Math.max(...values);
  return m.toFixed(digits) + (values.length > 1 ? ` (${lo.toFixed(digits)}–${hi.toFixed(digits)})` : '');
};
export function summarize(results) {
  const groups = Object.groupBy(results, r => r.profile.name + (r.profile.exportMinutes ? ` export ${r.profile.exportMinutes} min` : '') +
    (r.profile.relayLimit === 'spread' ? ' (limit spread)' : '') + (r.profile.seconds !== 180 ? ` ${r.profile.seconds} s` : ''));
  const lines = [];
  const table = (title, header, row) => {
    lines.push('', '### ' + title, '', '| Run | n | ' + header.join(' | ') + ' |', '|---|---:|' + header.map(() => '---:').join('|') + '|');
    for (const [name, runs] of Object.entries(groups)) lines.push(`| ${name} | ${runs.length} | ` + row(runs).join(' | ') + ' |');
  };
  const w = (runs, f) => runs.map(r => f(r.window));
  table('Server memory, MiB (median, range)', ['Relay + gateway peak', 'Stack peak', 'Stack p95', 'Relay peak', 'Relay p95', 'Relay cgroup peak', 'Gateway peak', 'KyDrive peak', 'OOM kills'], runs => [
    fmt(w(runs, x => x.services.peakMiB)), fmt(w(runs, x => x.stack.peakMiB)), fmt(w(runs, x => x.stack.p95MiB)), fmt(w(runs, x => x.relay.peakMiB)), fmt(w(runs, x => x.relay.p95MiB)),
    fmt(w(runs, x => x.relay.cgroupPeakMiB)), fmt(w(runs, x => x.gateway.peakMiB)), fmt(w(runs, x => x.drive.peakMiB)),
    String(Math.max(...w(runs, x => x.relay.oomKills + x.gateway.oomKills))),
  ]);
  table('Server CPU seconds per minute of load', ['Relay', 'Gateway', 'KyDrive'], runs => [
    fmt(w(runs, x => x.relay.cpuSeconds / x.seconds * 60), 1), fmt(w(runs, x => x.gateway.cpuSeconds / x.seconds * 60), 1),
    fmt(w(runs, x => x.drive.cpuSeconds / x.seconds * 60), 1),
  ]);
  table('KyDrive request and relay-check rates per minute (limit 6,000 relay checks per IP)', ['Requests', 'Peak 60 s requests', 'Relay checks', 'Peak 60 s relay checks', 'Vault API 429s', 'Refused relay checks'], runs => [
    fmt(w(runs, x => x.drive.requestsPerMinute)), fmt(w(runs, x => x.drive.peakRequestsPerMinute)),
    fmt(w(runs, x => x.drive.relayChecksPerMinute)), fmt(w(runs, x => x.drive.peakRelayChecksPerMinute)),
    String(Math.max(...w(runs, x => x.drive.limited))), String(Math.max(...w(runs, x => x.drive.relayRefused))),
  ]);
  table('Bytes stored per hour, MiB', ['KyDrive revisions', 'KyDrive checkpoints', 'KyDrive data dir', 'CryptPad history', 'CryptPad blobs'], runs => [
    fmt(w(runs, x => x.drive.versionBytes / x.seconds * 3600 / MiB), 2), fmt(w(runs, x => x.drive.checkpointBytes / x.seconds * 3600 / MiB), 2),
    fmt(w(runs, x => x.drive.dataBytes / x.seconds * 3600 / MiB), 2),
    fmt(runs.map(r => r.history.datastore / r.window.seconds * 3600 / MiB), 2), fmt(runs.map(r => r.history.blob / r.window.seconds * 3600 / MiB), 2),
  ]);
  table('Browser cost per real Office editor', ['Peak PSS MiB', 'p95 PSS MiB', 'CPU s per minute', 'Protocol editors PSS MiB each'], runs => {
    const each = runs.flatMap(r => r.window.realBrowsers);
    const protocol = runs.map(r => r.protocolEditors.length ? r.window.protocolBrowser.peakPssMiB / r.protocolEditors.length : NaN).filter(Number.isFinite);
    return [fmt(each.map(b => b.peakPssMiB)), fmt(each.map(b => b.p95PssMiB)),
      fmt(runs.flatMap(r => r.window.realBrowsers.map(b => b.cpuSeconds / r.window.seconds * 60)), 1), protocol.length ? fmt(protocol) : 'none'];
  });
  table('Traffic and exports', ['MSG per editor per s', 'Median frame bytes', 'Exports', 'Export ms', 'Export ciphertext KiB', 'Exporter CPU s', 'Clean'], runs => {
    const ex = runs.flatMap(r => r.exports);
    return [fmt(runs.map(r => r.calibration.msgPerEditorPerSecond), 2), fmt(runs.map(r => r.calibration.medianFrameBytes)),
      fmt(runs.map(r => r.exports.length)), ex.length ? fmt(ex.map(e => e.ms)) : 'n/a', ex.length ? fmt(ex.map(e => e.bytes / 1024), 1) : 'n/a',
      ex.length ? fmt(ex.map(e => e.exporterCpu), 2) : 'n/a', runs.filter(r => r.cleanly).length + '/' + runs.length];
  });
  lines.push('', '### Every run', '', 'Refused relay checks and closed sockets count from KyDrive start, setup included, where recorded.', '',
    '| Run | Started | Clean | Relay+gateway peak MiB | Stack peak MiB | Relay checks/min | Refused relay checks | Closed sockets | Exports | Errors |',
    '|---|---|---|---:|---:|---:|---:|---:|---:|---|');
  for (const [name, runs] of Object.entries(groups)) {
    for (const r of runs) {
      lines.push(`| ${name} | ${r.started} | ${r.cleanly ? 'yes' : 'no'} | ${r.window.services.peakMiB.toFixed(0)} | ${r.window.stack.peakMiB.toFixed(0)} | ` +
        `${r.window.drive.relayChecksPerMinute.toFixed(0)} | ${r.driveTotals?.relay_refused ?? 'n/r'} | ` +
        `${r.realEditors.reduce((n, e) => n + e.closes, 0) + r.protocolEditors.reduce((n, e) => n + e.closed, 0)} | ` +
        `${r.exports.length} | ${r.errors.length ? r.errors.join('; ').slice(0, 120) : '–'} |`);
    }
  }
  return lines.join('\n');
}

function dryRun() {
  const exportable = Object.keys(PROFILES).filter(name => {
    profileFrom({ KYDRIVE_CRYPTPAD_PROFILE: name });
    try { return profileFrom({ KYDRIVE_CRYPTPAD_PROFILE: name, KYDRIVE_CRYPTPAD_EXPORT_MINUTES: '1' }); } catch { return false; }
  });
  assert.deepEqual(exportable, ['docx-1', 'docx-5', 'docx-20', 'xlsx-5', 'pptx-5']);
  assert.throws(() => profileFrom({ KYDRIVE_CRYPTPAD_PROFILE: 'docx-5', KYDRIVE_CRYPTPAD_EXPORT_MINUTES: '3' }));
  assert.throws(() => profileFrom({ KYDRIVE_CRYPTPAD_PROFILE: 'docx-20x1', KYDRIVE_CRYPTPAD_EXPORT_MINUTES: '1' }), /every document/);
  assert.throws(() => cgroupSample('/nonexistent/'), /Unreadable cgroup/);
  assert.equal(quantile([5, 1, 4, 2, 3], 0.95), 5);
  assert.equal(median([4, 1, 3]), 3);
  assert.equal(windowMax([[0, 0], [30000, 10], [60000, 40], [90000, 45]], 60000), 40);
  const cg = (ws, cpu) => ({ ws, anon: ws, peak: ws, cpu, oom: 0 });
  const drive = (t, n) => ({ rss_kib: 1024, hwm_kib: 1024, cpu_s: n, requests: 10 * n, relay_checks: 100 * n, relay_refused: 0, limited: 0,
    sessions: n, version_puts: n, version_bytes: 1000 * n, checkpoint_puts: 0, checkpoint_bytes: 0, data_bytes: 1000 * n });
  const samples = [0, 1, 2].map(n => ({ t: n * 60000, drive: drive(n * 60000, n), gateway: cg(MiB, n), relay: cg(2 * MiB, n),
    real: [{ pss: MiB, cpu: n }], shared: { pss: MiB, cpu: n } }));
  const window = summarizeSamples(samples, 120);
  assert.equal(window.stack.peakMiB, 4);
  assert.equal(window.services.peakMiB, 3);
  assert.equal(window.drive.relayChecksPerMinute, 100);
  const sample = { profile: profileFrom({ KYDRIVE_CRYPTPAD_PROFILE: 'docx-5' }), window, history: { datastore: 0, blob: 0, data: 0 },
    exports: [], realEditors: [], protocolEditors: [], cleanly: true, errors: [], started: 'dry', calibration: { msgPerEditorPerSecond: 1, medianFrameBytes: 100 } };
  assert.match(summarize([sample, sample]), /\| docx-5 \| 2 \| 3 \(3–3\) \| 4 \(4–4\)/);
  console.log('dry run ok:', Object.keys(PROFILES).join(', ') + '; export runs: ' + exportable.join(', '));
}

if (import.meta.url === 'file://' + process.argv[1]) {
  const [mode, ...rest] = process.argv.slice(2);
  if (mode === '--dry-run') dryRun();
  else if (mode === '--accounts') console.log(profileFrom({ KYDRIVE_CRYPTPAD_PROFILE: rest[0] }).accounts);
  else if (mode === '--summarize') console.log(summarize(rest.map(path => JSON.parse(readFileSync(path, 'utf8')))));
  else {
    const stack = JSON.parse(mode);
    const result = await run(stack, profileFrom(process.env));
    result.finished = new Date().toISOString();
    writeFileSync(stack.out, JSON.stringify(result, null, 1));
    console.log(JSON.stringify({ profile: result.profile.name, export: result.profile.exportMinutes, cleanly: result.cleanly,
      stackPeakMiB: result.window.stack.peakMiB, errors: result.errors }));
    process.exit(0);
  }
}
