// Checks that a running ChimeraLink core speaks the parts of the local API the web UI
// relies on: launch codes and redeem, the server proof (GET /api/local/proof),
// Env.instance, the rev / item_count of transfer snapshots, the device fingerprints
// (and no per-device verification code) and the SHA-256 of shared builds. No browser needed
// (the page itself is covered by e2e.mjs against a fake core). Run it next to a core
// that uses a throw-away HOME and CHIMERALINK_HOME, for example in Docker (loopback only):
//
//   CHIMERALINK_HOME=/tmp/c HOME=/tmp/h chimeralink serve --headless --ui-port 48701 &
//   node web/static/_test/core-contract.mjs --home /tmp/c [--expiry]
//
// --home reads ui_port and token from runtime.json (or pass --base URL --token T).
// --expiry also checks that a launch code stops working after 60 s (waits 61 s).
// Exit status 1 when a check fails.
//
// This folder starts with "_", so go:embed leaves it out of the binary.

import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

const args = process.argv.slice(2);
function opt(name, fallback) {
  const i = args.indexOf(`--${name}`);
  return i >= 0 && i + 1 < args.length ? args[i + 1] : fallback;
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const EXPIRED = 'This link has expired. Open ChimeraLink again.';
const CODE_URL = /^http:\/\/127\.0\.0\.1:(\d+)\/#code=([A-Za-z0-9_-]{22})$/;

let base = opt('base', '');
let token = opt('token', '');
const home = opt('home', '');
if (home) {
  const file = path.join(home, 'runtime.json');
  for (let i = 0; i < 150 && !fs.existsSync(file); i++) await sleep(100);
  const info = JSON.parse(fs.readFileSync(file, 'utf8'));
  base ||= `http://127.0.0.1:${info.ui_port}`;
  token ||= info.token;
}
if (!base || !token) {
  console.error('usage: core-contract.mjs --home CHIMERALINK_HOME | --base URL --token TOKEN [--expiry]');
  process.exit(2);
}

const checks = [];
function check(ok, what) {
  checks.push(Boolean(ok));
  console.log(`${ok ? 'ok  ' : 'FAIL'} ${what}`);
}

async function call(method, p, { body, headers = {}, auth = true } = {}) {
  const h = { ...headers };
  if (auth) h['X-ChimeraLink-Token'] = token;
  if (body !== undefined) h['Content-Type'] = 'application/json';
  const r = await fetch(base + p, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  let data = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = text;
  }
  return { status: r.status, data };
}

const launch = () => call('POST', '/api/local/launch');
const codeOf = (reply) => CODE_URL.exec(reply?.data?.url ?? '')?.[2] ?? '';
// The page posts {"code"} without the token; the browser adds its Origin.
const redeem = (code, origin = base) => call('POST', '/api/local/redeem', { body: { code }, headers: { Origin: origin }, auth: false });

// --- launch codes
const first = await launch();
const m = CODE_URL.exec(first.data?.url ?? '');
check(first.status === 200 && m, `POST /api/local/launch → {"url":"http://127.0.0.1:<port>/#code=<22 chars>"} (${first.status} ${JSON.stringify(first.data)})`);
check(m && base.endsWith(`:${m[1]}`), "the launch URL uses this core's UI port");
check(m && !first.data.url.includes(token), 'the launch URL does not contain the token');
check((await call('POST', '/api/local/launch', { auth: false })).status === 401, 'launch needs the token');
if (m) {
  const r1 = await redeem(m[2]);
  check(r1.status === 200 && r1.data?.token === token, `redeem without the token → 200 {"token":…} (${r1.status})`);
  const r2 = await redeem(m[2]);
  check(r2.status === 403 && r2.data?.error === EXPIRED, `a used code → 403 ${JSON.stringify({ error: EXPIRED })} (${r2.status} ${JSON.stringify(r2.data)})`);
}
const unknown = await redeem('AAAAAAAAAAAAAAAAAAAAAA');
check(unknown.status === 403 && unknown.data?.error === EXPIRED, `an unknown code → 403 (${unknown.status})`);
const foreign = await redeem(codeOf(await launch()), 'http://evil.example');
check(foreign.status === 403 && !foreign.data?.token, `a foreign Origin is refused (${foreign.status})`);
const many = [];
for (let i = 0; i < 17; i++) many.push(codeOf(await launch()));
check((await redeem(many[0])).status === 403, 'with 17 outstanding codes the oldest one is dropped');
check((await redeem(many[16])).status === 200, 'the newest one still works');

// --- server proof: what the page checks before it sends the token anywhere
const port = new URL(base).port || '80';
const proofOf = (nonce) =>
  crypto.createHmac('sha256', Buffer.from(token, 'utf8')).update(`chimeralink-proof-v1\n${port}\n${nonce}`, 'utf8').digest('hex');
const proof = (query, headers = {}) => call('GET', `/api/local/proof${query}`, { headers, auth: false });
for (const nonce of [crypto.randomBytes(16).toString('hex'), '0123456789abcdef', 'f'.repeat(64)]) {
  const r = await proof(`?nonce=${nonce}`);
  check(
    r.status === 200 && r.data?.proof === proofOf(nonce),
    `GET /api/local/proof?nonce=<${nonce.length} hex> without the token → 200 {"proof": HMAC-SHA256(token, "chimeralink-proof-v1\\n${port}\\n<nonce>")} (${r.status} ${JSON.stringify(r.data)})`,
  );
}
for (const [query, what] of [
  ['', 'no nonce'],
  ['?nonce=', 'an empty nonce'],
  [`?nonce=${'a'.repeat(15)}`, '15 characters'],
  [`?nonce=${'a'.repeat(65)}`, '65 characters'],
  [`?nonce=${'A'.repeat(32)}`, 'uppercase'],
  [`?nonce=${'g'.repeat(32)}`, 'not hex'],
]) {
  const r = await proof(query);
  check(r.status === 400 && !r.data?.proof, `a bad nonce (${what}) → 400 (${r.status})`);
}
const foreignProof = await proof(`?nonce=${'c'.repeat(32)}`, { Origin: 'http://evil.example' });
check(foreignProof.status === 403 && !foreignProof.data?.proof, `a foreign Origin gets no proof (${foreignProof.status})`);

// --- Env.instance, in the state and in the event stream's hello
const state = await call('GET', '/api/local/state');
const instance = state.data?.env?.instance;
check(/^[0-9a-f]{16}$/.test(instance ?? ''), `env.instance is 16 hex characters (${instance})`);
const hello = await firstHello();
check(instance && hello?.env?.instance === instance, 'the SSE hello carries the same env.instance');

// --- transfer snapshots: rev and item_count
for (const t of state.data?.transfers ?? []) {
  const items = Array.isArray(t.items) ? t.items.length : -1;
  check(Number.isSafeInteger(t.rev) && t.rev >= 0, `transfer ${t.id}: numeric rev (${t.rev})`);
  check(Number.isSafeInteger(t.item_count) && items >= 0 && items <= 50 && (t.item_count === 0 || t.item_count >= items), `transfer ${t.id}: item_count ${t.item_count} with ${items} listed items`);
}

// --- fingerprints: devices are told apart by their key's fingerprint (the verification
// code is worked out per transfer, so there is none per device)
const fingerprintOf = (id) => (typeof id === 'string' && /^[0-9a-f]{64}$/.test(id) ? id.slice(0, 20).toUpperCase().match(/.{4}/g).join(' ') : null);
const me = state.data?.self;
check(fingerprintOf(me?.id) !== null && me.fingerprint === fingerprintOf(me.id), `self.fingerprint is the device ID's first 20 hex characters (80 bits), uppercase, in 5 groups of 4 (${me?.fingerprint})`);
check(typeof me?.fingerprint === 'string' && hello?.self?.fingerprint === me.fingerprint, `the SSE hello carries the same self.fingerprint (${hello?.self?.fingerprint})`);
for (const p of state.data?.peers ?? []) {
  check(p.fingerprint === fingerprintOf(p.id) && !('verify_code' in p), `peer ${p.short_id}: fingerprint ${p.fingerprint} and no verify_code`);
}

// --- shared builds carry their SHA-256 (checked when sharing is on already: turning it on
// here would open the download page on every network interface)
for (const f of state.data?.share?.files ?? []) {
  check(/^[0-9a-f]{64}$/.test(f.sha256 ?? ''), `shared build ${f.name}: sha256 is 64 lowercase hex characters (${f.sha256})`);
}

if (args.includes('--expiry')) {
  const late = codeOf(await launch());
  await sleep(61000);
  check((await redeem(late)).status === 403, 'a launch code stops working after 60 s');
}

console.log(`\n${checks.filter(Boolean).length}/${checks.length} checks passed against ${base}`);
process.exit(checks.every(Boolean) ? 0 : 1);

async function firstHello() {
  const ctrl = new AbortController();
  try {
    const r = await fetch(`${base}/api/local/events?token=${encodeURIComponent(token)}`, { signal: ctrl.signal });
    const reader = r.body.getReader();
    const dec = new TextDecoder();
    let buf = '';
    const end = Date.now() + 5000;
    while (Date.now() < end) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      const frame = /event: hello\ndata: (.*)\n\n/.exec(buf);
      if (frame) return JSON.parse(frame[1]);
    }
    return null;
  } catch {
    return null;
  } finally {
    ctrl.abort();
  }
}
