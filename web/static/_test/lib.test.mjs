// Unit tests for the pure UI helpers in lib.js:
//
//   node --test web/static/_test/lib.test.mjs     (or plain "node --test" in the repo)
//
// This folder starts with "_", so go:embed leaves it out of the binary.

import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { test } from 'node:test';

import {
  MAX_WINDOW_MANIFEST_BYTES,
  WINDOW_CHANNEL,
  cleanLabel,
  escapeHTML,
  hmacSha256Hex,
  isNewerClaim,
  isStaleSnapshot,
  itemCount,
  itemsTitle,
  pagePort,
  parseHash,
  peerStatus,
  proofMatches,
  proofMessage,
  relaunchProgress,
  sha256,
  sha256Lines,
  singleURL,
  standalonePage,
  textBytes,
  toHex,
  tooBigForWindow,
  transferTitle,
  validToken,
  verifyCodeOf,
  waitingCodes,
} from '../lib.js';

// The core's side of GET /api/local/proof (docs/SPEC.md §4), as the Go code computes it.
const coreProof = (token, port, nonce) =>
  crypto.createHmac('sha256', Buffer.from(token, 'utf8')).update(`chimeralink-proof-v1\n${port}\n${nonce}`, 'utf8').digest('hex');

test('proofMessage: the exact bytes the core authenticates', () => {
  assert.equal(proofMessage('47475', 'ab'.repeat(16)), `chimeralink-proof-v1\n47475\n${'ab'.repeat(16)}`);
  assert.equal(proofMessage(80, '00'), 'chimeralink-proof-v1\n80\n00');
});

test('pagePort: location.port, or 80 without one', () => {
  assert.equal(pagePort('47475'), '47475');
  assert.equal(pagePort(''), '80');
  assert.equal(pagePort(undefined), '80');
  assert.equal(pagePort(8080), '8080');
  assert.equal(pagePort('12a'), '80');
});

test('sha256 / hmacSha256Hex match node:crypto (the fallback for pages without crypto.subtle)', () => {
  assert.equal(toHex(sha256(new Uint8Array(0))), 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855');
  assert.equal(toHex(sha256(new TextEncoder().encode('abc'))), 'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
  for (const len of [55, 56, 64, 1000, 100000]) {
    const bytes = crypto.randomBytes(len);
    assert.equal(toHex(sha256(bytes)), crypto.createHash('sha256').update(bytes).digest('hex'), `${len} bytes`);
  }
  // RFC 4231 test case 2.
  assert.equal(hmacSha256Hex('Jefe', 'what do ya want for nothing?'), '5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843');
  // Every length around the 64-byte block (the UI token is 64 hex characters) and the padding edges.
  for (const keyLen of [0, 1, 32, 63, 64, 65, 100, 200]) {
    for (const msgLen of [0, 1, 55, 56, 63, 64, 65, 119, 120, 1000]) {
      const key = crypto.randomBytes(keyLen).toString('hex').slice(0, keyLen);
      const msg = 'é'.repeat(msgLen).slice(0, msgLen);
      const want = crypto.createHmac('sha256', Buffer.from(key, 'utf8')).update(msg, 'utf8').digest('hex');
      assert.equal(hmacSha256Hex(key, msg), want, `key ${keyLen}, message ${msgLen}`);
    }
  }
  for (let i = 0; i < 200; i++) {
    const token = crypto.randomBytes(32).toString('hex');
    const nonce = crypto.randomBytes(16).toString('hex');
    const port = String(1024 + i * 211);
    assert.equal(hmacSha256Hex(token, proofMessage(port, nonce)), coreProof(token, port, nonce));
  }
});

test('proofMatches: exactly the expected 64 lowercase hex characters', () => {
  const token = 'f'.repeat(64);
  const good = coreProof(token, '47475', '0123456789abcdef0123456789abcdef');
  assert.equal(proofMatches(good, good), true);
  assert.equal(proofMatches(good.toUpperCase(), good), false, 'uppercase is not the answer the core gives');
  assert.equal(proofMatches(good.slice(1), good), false);
  assert.equal(proofMatches(`${good}0`, good), false);
  assert.equal(proofMatches(coreProof('e'.repeat(64), '47475', '0123456789abcdef0123456789abcdef'), good), false, 'made with another token');
  assert.equal(proofMatches(coreProof(token, '47476', '0123456789abcdef0123456789abcdef'), good), false, 'another port');
  for (const bad of [undefined, null, '', 42, {}, [], 'z'.repeat(64)]) assert.equal(proofMatches(bad, good), false, String(bad));
  assert.equal(proofMatches(good, undefined), false);
});

test('parseHash: launch code', () => {
  const code = 'Zk3_q-8AbCdEfGhIjKlMnO'; // 22 chars of base64url, like the core's codes
  assert.deepEqual(parseHash(`#code=${code}`), { token: null, code, rest: '', demo: false, firstRun: false, demoOS: 'macos' });
  assert.equal(parseHash('#code=%5Aab').code, 'Zab', 'percent-encoded codes are decoded');
  assert.equal(parseHash('code=abc').code, 'abc', 'the leading # is optional');
});

test('parseHash: invalid codes are dropped and never end up in rest', () => {
  for (const bad of ['#code=', '#code=a!b', '#code=%E0%A4%A', `#code=${'a'.repeat(257)}`, '#code=a%20b', '#code=a/b']) {
    const info = parseHash(bad);
    assert.equal(info.code, null, bad);
    assert.equal(info.rest, '', bad);
  }
  assert.equal(parseHash(`#code=${'a'.repeat(256)}`).code.length, 256);
});

test('parseHash: token, code and other parameters together', () => {
  const info = parseHash('#token=t0k&code=c0d&demo-firstrun-linux');
  assert.equal(info.token, 't0k');
  assert.equal(info.code, 'c0d');
  assert.equal(info.rest, 'demo-firstrun-linux');
  assert.equal(info.demo, true);
  assert.equal(info.firstRun, true);
  assert.equal(info.demoOS, 'linux');
  // A code never makes a page a demo, even if it contains the word.
  assert.equal(parseHash('#code=demo-linux').demo, false);
  // The last valid value wins; invalid ones don't erase it.
  assert.equal(parseHash('#code=first&code=bad!').code, 'first');
  assert.equal(parseHash('#code=first&code=second').code, 'second');
});

test('parseHash: token handling is unchanged', () => {
  assert.deepEqual(parseHash('#token=abc&demo'), { token: 'abc', code: null, rest: 'demo', demo: true, firstRun: false, demoOS: 'macos' });
  assert.equal(parseHash('#token=a b').token, null);
  assert.deepEqual(parseHash(undefined), { token: null, code: null, rest: '', demo: false, firstRun: false, demoOS: 'macos' });
});

test('validToken', () => {
  assert.equal(validToken('a'.repeat(64)), true);
  assert.equal(validToken('A-z_9'), true);
  for (const bad of ['', 'a b', 'a\nb', 'ä', 'a'.repeat(257), null, undefined, 42, {}]) assert.equal(validToken(bad), false, String(bad));
});

test('itemCount: item_count wins, else the list length (older snapshots)', () => {
  const fifty = Array.from({ length: 50 }, (_, i) => ({ name: `f${i}` }));
  assert.equal(itemCount({ items: fifty, item_count: 120 }), 120);
  assert.equal(itemCount({ items: [{ name: 'a' }, { name: 'b' }], item_count: 0 }), 2);
  assert.equal(itemCount({ items: [{ name: 'a' }] }), 1);
  assert.equal(itemCount({ items: [{ name: 'a' }], item_count: -3 }), 1);
  assert.equal(itemCount({ items: [{ name: 'a' }], item_count: 'x' }), 1);
  assert.equal(itemCount({ items: [{ name: 'a' }], item_count: 2.9 }), 2);
  assert.equal(itemCount({ items: 'nope' }), 0);
  assert.equal(itemCount(null), 0);
});

test('itemsTitle / transferTitle use the total count', () => {
  const fifty = Array.from({ length: 50 }, (_, i) => ({ name: `IMG_${i}.HEIC` }));
  assert.equal(transferTitle({ kind: 'files', items: fifty, item_count: 64 }), 'IMG_0.HEIC and 63 more');
  assert.equal(transferTitle({ kind: 'files', items: fifty, item_count: 2000 }), 'IMG_0.HEIC and 1,999 more');
  assert.equal(transferTitle({ kind: 'files', items: [{ name: 'One' }], item_count: 1 }), 'One');
  assert.equal(transferTitle({ kind: 'files', items: [{ name: 'One' }], item_count: 5 }), 'One and 4 more');
  // Older snapshots: no item_count.
  assert.equal(transferTitle({ kind: 'files', items: [{ name: 'a' }, { name: 'b' }, { name: 'c' }] }), 'a and 2 more');
  assert.equal(transferTitle({ kind: 'files', items: [] }), 'Nothing');
  assert.equal(itemsTitle([], 3), '3 items');
  assert.equal(itemsTitle([{ name: 'a' }]), 'a');
  // A count below the list length never hides listed items.
  assert.equal(itemsTitle([{ name: 'a' }, { name: 'b' }], 1), 'a and 1 more');
  assert.equal(transferTitle({ kind: 'text', text: 'hello there', item_count: 9 }), 'hello there');
});

test('isStaleSnapshot: only a smaller, known rev is stale', () => {
  assert.equal(isStaleSnapshot({ rev: 10 }, { rev: 8 }), true);
  assert.equal(isStaleSnapshot({ rev: 10 }, { rev: 10 }), false, 'the same event again is applied');
  assert.equal(isStaleSnapshot({ rev: 10 }, { rev: 11 }), false);
  assert.equal(isStaleSnapshot({ rev: 10 }, { rev: 0 }), false, 'rev 0 is never stale');
  assert.equal(isStaleSnapshot({ rev: 10 }, {}), false, 'a missing rev is never stale');
  assert.equal(isStaleSnapshot({}, { rev: 3 }), false);
  assert.equal(isStaleSnapshot({ rev: 0 }, { rev: 3 }), false);
  assert.equal(isStaleSnapshot(undefined, { rev: 3 }), false, 'a new transfer');
  assert.equal(isStaleSnapshot({ rev: 'x' }, { rev: 3 }), false);
  assert.equal(isStaleSnapshot({ rev: 2 ** 40 }, { rev: 2 ** 40 - 1 }), true);
});

test('isNewerClaim: later time wins, ties by id, total order', () => {
  assert.equal(isNewerClaim({ id: 'a', at: 2 }, { id: 'b', at: 1 }), true);
  assert.equal(isNewerClaim({ id: 'b', at: 1 }, { id: 'a', at: 2 }), false);
  assert.equal(isNewerClaim({ id: 'b', at: 5 }, { id: 'a', at: 5 }), true);
  assert.equal(isNewerClaim({ id: 'a', at: 5 }, { id: 'b', at: 5 }), false);
  assert.equal(isNewerClaim({ id: 'a', at: 5 }, { id: 'a', at: 5 }), false, 'never newer than itself');
  assert.equal(isNewerClaim({ id: 'a', at: 'junk' }, { id: 'b', at: 1 }), false);
  assert.equal(isNewerClaim({ id: 'z' }, { id: 'a', at: 0 }), true);
  // Exactly one of two distinct claims is the newer one.
  const claims = [
    { id: '1', at: 7 },
    { id: '2', at: 7 },
    { id: '3', at: 8 },
  ];
  for (const a of claims) {
    for (const b of claims) {
      if (a === b) continue;
      assert.notEqual(isNewerClaim(a, b), isNewerClaim(b, a), `${a.id} vs ${b.id}`);
    }
  }
});

test('relaunchProgress: done only on a different core instance', () => {
  const asked = { from: 'aaaaaaaaaaaaaaaa', dropped: false, reconnected: false };
  // The old core's own env (first_run:false) and the "relaunching" reply: keep waiting.
  assert.equal(relaunchProgress(asked, { first_run: false, instance: 'aaaaaaaaaaaaaaaa' }, true), 'wait');
  // Disconnected: wait.
  assert.equal(relaunchProgress(asked, { first_run: false, instance: 'bbbbbbbbbbbbbbbb' }, false), 'wait');
  // The new core answered.
  assert.equal(relaunchProgress(asked, { first_run: false, instance: 'bbbbbbbbbbbbbbbb' }, true), 'done');
  // The new core still wants setup.
  assert.equal(relaunchProgress(asked, { first_run: true, instance: 'bbbbbbbbbbbbbbbb' }, true), 'setup');
  // No env yet.
  assert.equal(relaunchProgress(asked, null, true), 'wait');
  // A reconnect alone is not enough while both instances are known.
  assert.equal(relaunchProgress({ ...asked, reconnected: true }, { first_run: false, instance: 'aaaaaaaaaaaaaaaa' }, true), 'wait');
});

test('relaunchProgress: older cores without instance need a reconnect', () => {
  const asked = { from: '', dropped: false, reconnected: false };
  assert.equal(relaunchProgress(asked, { first_run: false }, true), 'wait');
  assert.equal(relaunchProgress({ ...asked, dropped: true, reconnected: true }, { first_run: false }, true), 'done');
  // Old core had an instance, the new one reports none: also fall back to the reconnect.
  assert.equal(relaunchProgress({ from: 'aaaa', reconnected: false }, { first_run: false }, true), 'wait');
  assert.equal(relaunchProgress({ from: 'aaaa', reconnected: true }, { first_run: false }, true), 'done');
  assert.equal(relaunchProgress(null, { first_run: false }, true), 'wait');
});

test('tooBigForWindow: explains the other ways to send', () => {
  const linux = tooBigForWindow('linux', true);
  assert.match(linux, /^This folder is too big to send from the ChimeraLink window\./);
  assert.match(linux, /Right-click it in Files and choose Scripts → Send with ChimeraLink/);
  assert.match(linux, /chimeralink send --to DEVICE PATH/);
  assert.match(tooBigForWindow('macos', false), /^These items are too big.*Right-click them in Finder and choose Quick Actions → Send with ChimeraLink/);
  assert.match(tooBigForWindow('windows', true), /File Explorer and choose Send to → ChimeraLink/);
  assert.match(tooBigForWindow('other', true), /in Files/);
});

test('escapeHTML: text and quoted attribute values', () => {
  assert.equal(escapeHTML(`<a href="x">Tom & Jerry's</a>`), '&lt;a href=&quot;x&quot;&gt;Tom &amp; Jerry&#39;s&lt;/a&gt;');
  assert.equal(escapeHTML("Something else is answering on ChimeraLink's address."), 'Something else is answering on ChimeraLink&#39;s address.');
  assert.equal(escapeHTML(undefined), '');
  assert.equal(escapeHTML(42), '42');
});

test('standalonePage: the notice alone, loading nothing, with no secrets in it', () => {
  const title = "Something else is answering on ChimeraLink's address.";
  const text = 'Close this window and open ChimeraLink again from the app menu or the tray icon.';
  const page = standalonePage(title, text);
  assert.match(page, /^<!doctype html>\n<html lang="en">/);
  assert.ok(page.includes(`<h1 id="notice-title">${escapeHTML(title)}</h1>`), 'the title, as text');
  assert.ok(page.includes(`<p id="notice-text">${escapeHTML(text)}</p>`), 'the text, as text');
  assert.ok(page.includes('<main id="notice" class="notice">'), 'the ids the notice has');
  assert.ok(page.includes('<title>ChimeraLink</title>'));
  // Nothing is loaded from anywhere: the page's own policy, no src at all, only data: links.
  assert.ok(page.includes(`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'">`));
  assert.ok(page.indexOf('Content-Security-Policy') < page.indexOf('<link'), 'the policy comes before anything that could load');
  assert.equal(/\ssrc\s*=/i.test(page), false, 'no src attributes');
  const hrefs = [...page.matchAll(/\shref\s*=\s*"([^"]*)"/gi)].map((m) => m[1]);
  assert.deepEqual(
    hrefs.map((h) => h.slice(0, 19)),
    ['data:image/svg+xml,'],
    `only the inline tab icon (${hrefs.map((h) => h.slice(0, 40)).join(', ')})`,
  );
  assert.equal(/@import|url\((?!#|%23)/i.test(page), false, 'no style loads anything (url() only for the logo gradient)');
  assert.equal((page.match(/<script/g) ?? []).length, 1, 'one inline script');
  // Dark only, like the app (Chimera's graphite): the notice's colours whatever the system scheme.
  assert.match(page, /<meta name="color-scheme" content="dark">/);
  assert.match(page, /:root \{\s*color-scheme: dark;\s*--bg: #1b1e21;\s*--panel: #22262a;[^}]*--text: #dadde0;\s*--text-2: #8f969d;/);
  assert.equal(/prefers-color-scheme|light dark/.test(page), false, 'no light variant to fall back to');
  // The mark (three metal triangles and the link node), drawn inline: no <use>, nothing to load.
  assert.ok(page.includes('<svg class="logo" viewBox="90 130 820 620" aria-hidden="true" focusable="false">'));
  assert.equal((page.match(/<polygon /g) ?? []).length, 3, 'the three triangles');
  assert.ok(page.includes('<circle cx="499.5" cy="540.5" r="36" fill="url(#n)"/>'), 'the link node');
  assert.equal(/<use\b/.test(page), false);
  // It closes itself when a newer window claims the windows' channel, like app.js does.
  assert.equal(WINDOW_CHANNEL, 'chimeralink.windows');
  assert.ok(page.includes(`new BroadcastChannel(${JSON.stringify(WINDOW_CHANNEL)})`));
  assert.match(page, /m\.type === 'claim' && typeof m\.id === 'string' && m\.id !== ''\) window\.close\(\)/);
  // Only the two texts given go in: nothing that looks like a token or a launch code.
  assert.equal(/[0-9a-f]{32}/i.test(page), false, 'no token-like hex');
  assert.equal(/token|code=|sessionStorage|localStorage|fetch\(|XMLHttpRequest|serviceWorker/i.test(page), false);
});

test('standalonePage: untrusted-looking texts stay text', () => {
  const page = standalonePage('<img src=x onerror=alert(1)>', '</p><script>alert(2)</script>');
  assert.ok(page.includes('<h1 id="notice-title">&lt;img src=x onerror=alert(1)&gt;</h1>'));
  assert.ok(page.includes('<p id="notice-text">&lt;/p&gt;&lt;script&gt;alert(2)&lt;/script&gt;</p>'));
  assert.equal((page.match(/<script/g) ?? []).length, 1);
});

test('MAX_WINDOW_MANIFEST_BYTES leaves room below protocol.MaxOfferBytes (64 MiB)', () => {
  assert.equal(MAX_WINDOW_MANIFEST_BYTES, 60 * 1024 * 1024);
  assert.ok(MAX_WINDOW_MANIFEST_BYTES < 64 * 1024 * 1024);
  // The UI measures UTF-8 bytes, not string length.
  assert.equal(textBytes('€'), 3);
});

test('verifyCodeOf: a transfer\'s code as both screens show it, or nothing', () => {
  assert.equal(verifyCodeOf({ verify_code: '482 913' }), '482 913');
  assert.equal(verifyCodeOf({ verify_code: '007123' }), '007 123');
  for (const t of [{ verify_code: '' }, {}, null, undefined, { verify_code: '48 2913x' }, { verify_code: '4829131' }, { verify_code: 482913 }, { verify_code: '４８２９１３' }]) {
    assert.equal(verifyCodeOf(t), '', JSON.stringify(t));
  }
});

test('waitingCodes: outgoing sends that wait with their code, oldest first', () => {
  const t = (id, over) => ({ id, direction: 'out', state: 'waiting', verify_code: '111 111', created_at: '2026-12-01T10:00:00Z', ...over });
  const list = [
    t('a', { created_at: '2026-12-01T10:00:05Z' }),
    t('b', { verify_code: '' }), // the code isn't known yet
    t('c', { direction: 'in', state: 'pending' }), // a request to this device: the request dialog shows it
    t('d', { state: 'transferring' }), // answered
    t('e', { created_at: '2026-12-01T10:00:01Z' }),
  ];
  assert.deepEqual(waitingCodes(list).map((x) => x.id), ['e', 'a']);
  assert.deepEqual(waitingCodes(new Map(list.map((x) => [x.id, x])).values()).map((x) => x.id), ['e', 'a']);
  assert.deepEqual(waitingCodes(undefined), []);
});

test('peerStatus: a send waiting for the answer shows its code once known', () => {
  const peer = 'p1';
  const base = { id: 'x', direction: 'out', state: 'waiting', peer: { id: peer }, created_at: '2026-12-01T10:00:00Z' };
  let st = peerStatus(peer, [{ ...base, verify_code: '' }], undefined, 0);
  assert.equal(st.label, 'Waiting…');
  assert.ok(st.waiting && st.code === '' && st.tone === 'accent' && st.ring === 'spin');
  st = peerStatus(peer, [{ ...base, verify_code: '482 913' }], undefined, 0);
  assert.equal(st.label, 'Waiting · 482 913');
  assert.ok(st.waiting && st.code === '482 913' && st.tone === 'accent');
  // Two at once: the oldest one's code (the other device asks about it first).
  st = peerStatus(peer, [{ ...base, id: 'y', verify_code: '222 222', created_at: '2026-12-01T10:00:09Z' }, { ...base, verify_code: '111 111' }], undefined, 0);
  assert.equal(st.code, '111 111');
  // Another device's send, or one that moves: no code here.
  assert.equal(peerStatus('other', [{ ...base, verify_code: '482 913' }], undefined, 0).code, '');
  st = peerStatus(peer, [{ ...base, state: 'transferring', verify_code: '482 913', total_bytes: 4, done_bytes: 1 }], undefined, 0);
  assert.ok(st.label === 'Sending 25%' && !st.waiting && st.code === '');
  // One moves and another waits with its code: the code comes first, the bar stays.
  st = peerStatus(peer, [{ ...base, id: 'm', state: 'transferring', total_bytes: 4, done_bytes: 2 }, { ...base, verify_code: '482 913' }], undefined, 0);
  assert.ok(st.label === 'Waiting · 482 913' && st.ring === 'progress' && st.fraction === 0.5 && st.waiting && st.code === '482 913', JSON.stringify(st));
  st = peerStatus(peer, [{ ...base, state: 'preparing' }], undefined, 0);
  assert.ok(st.label === 'Preparing…' && !st.waiting && st.tone === 'active');
  assert.deepEqual(peerStatus(peer, [], undefined, 0), { ring: null, fraction: 0, label: '', tone: '', waiting: false, code: '' });
});

test('sha256Lines: two lines of eight groups of four, as people compare it', () => {
  const sum = crypto.createHash('sha256').update('x').digest('hex');
  const lines = sha256Lines(sum);
  assert.equal(lines.length, 2);
  assert.equal(lines.join(' ').replace(/ /g, ''), sum);
  for (const line of lines) assert.match(line, /^([0-9a-f]{4} ){7}[0-9a-f]{4}$/);
  assert.deepEqual(sha256Lines(sum.toUpperCase()), lines);
  for (const bad of ['', sum.slice(1), `${sum}0`, `g${sum.slice(1)}`, null, 42]) assert.equal(sha256Lines(bad), null, String(bad));
});

test('standalonePage: the title wraps balanced, the text pretty', () => {
  const html = standalonePage('ChimeraLink has quit', 'You can close this window.');
  assert.match(html, /h1 \{[^}]*text-wrap: balance;/);
  assert.match(html, /p \{[^}]*text-wrap: pretty;/);
});

// The characters below are made from code points, so that this file holds none of them
// as they are (scripts/sourcetext_test.go).
const fromCodePoints = (...cps) => cps.map((cp) => String.fromCodePoint(cp));

test('cleanLabel: removes bidi embeddings, overrides and isolates, nothing else', () => {
  for (const c of fromCodePoints(0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069)) {
    assert.equal(cleanLabel(`invoice${c}txt.exe`), 'invoicetxt.exe');
  }
  for (const c of fromCodePoints(0x200e, 0x200f, 0x2029, 0xe9, 0x2065, 0x206a)) {
    assert.equal(cleanLabel(`a${c}b`), `a${c}b`);
  }
});

test('singleURL: a link with an invisible formatting character is refused', () => {
  assert.equal(singleURL(' https://example.com/a '), 'https://example.com/a');
  const invisible = [0xad, 0x61c, 0x180e, 0x200b, 0x200c, 0x200d, 0x200e, 0x200f, 0x202a, 0x202e, 0x2060, 0x2064, 0x2066, 0x2069, 0xfeff];
  for (const cp of invisible) {
    assert.equal(singleURL(`https://example.com/${String.fromCodePoint(cp)}a`), null, `U+${cp.toString(16)}`);
  }
});
