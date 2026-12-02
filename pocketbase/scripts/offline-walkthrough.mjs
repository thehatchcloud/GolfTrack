// Browser walkthrough for offline play (issue #166).
//
// The Go suite proves /sw.js is served and the offline code ships, but none of
// it runs without a browser. This drives a real Chromium with a service worker
// through the cases that matter on a course with patchy signal, and checks the
// server's copy of the round after each one:
//
//   1. no network at all     — shots and a hole change queue, survive a reload
//                              from the service worker's cache, and sync in
//                              order when the network returns
//   2. weak signal           — the browser still says "online" but requests
//                              fail; the shot is queued, not lost, and the
//                              retry timer sends it once requests get through
//   2b. lost reply           — the server saves the shot but the reply never
//                              arrives; the retry must not record it twice
//   3. a refused shot        — the server rejects one queued shot; it is set
//                              aside and reported, and the shot behind it still
//                              syncs
//   4. expired session       — a 401 while syncing keeps the queue; it syncs
//                              after signing back in
//   5. another golfer        — a queue left by one user is never sent with
//                              another user's session
//   6. sign-out              — clears the queue and the service worker cache
//
// It needs a running instance with password login enabled and two accounts
// (see browser-walkthrough.mjs for how to seed them):
//
//   GOLFTRACK_URL=http://127.0.0.1:8090 \
//   GOLFTRACK_EMAIL=player@example.test GOLFTRACK_OTHER_EMAIL=other@example.test \
//   GOLFTRACK_PASSWORD=… node pocketbase/scripts/offline-walkthrough.mjs
//
// Service workers need a secure context: use http://127.0.0.1 or localhost,
// or HTTPS. It writes a course and rounds to the instance it is pointed at, so
// point it at a scratch instance, never at production. It takes about a
// minute, most of it waiting for the 20-second retry timer in case 2.
import { chromium } from 'playwright';

const BASE = process.env.GOLFTRACK_URL || 'http://127.0.0.1:8090';
const EMAIL = process.env.GOLFTRACK_EMAIL || 'player@example.test';
const OTHER_EMAIL = process.env.GOLFTRACK_OTHER_EMAIL || 'other@example.test';
const PASSWORD = process.env.GOLFTRACK_PASSWORD || '';
const CHROME = process.env.CHROME_PATH || undefined;

if (!PASSWORD) {
  console.error('Set GOLFTRACK_PASSWORD (and GOLFTRACK_EMAIL / GOLFTRACK_OTHER_EMAIL).');
  process.exit(2);
}

const failures = [];
const step = (name) => console.log(`\n=== ${name}`);
function check(cond, what) {
  console.log(`${cond ? 'ok  ' : 'FAIL'} ${what}`);
  if (!cond) failures.push(what);
}
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

const browser = await chromium.launch({ executablePath: CHROME });
const context = await browser.newContext({ viewport: { width: 420, height: 900 } });
const page = await context.newPage();
page.on('pageerror', (err) => failures.push(`pageerror: ${err.message}`));

async function signIn(email) {
  await page.goto(`${BASE}/accounts/login/`);
  await page.fill('#email', email);
  await page.fill('#password', PASSWORD);
  await page.click('button[type=submit]');
  await page.waitForURL((u) => !u.pathname.startsWith('/accounts/login'), { timeout: 10000 });
}

// The server's view of a round: clubs per hole, and the current hole.
async function serverRound(roundId) {
  const round = await page.evaluate((id) => window.gt.api(`/api/rounds/${id}`), roundId);
  const holes = {};
  for (const h of round.holes) {
    if (h.shots.length) holes[h.holeNumber] = h.shots.map((s) => s.club);
  }
  return { holes, currentHole: round.currentHole };
}

const queueOf = (roundId) =>
  page.evaluate((id) => window.gt.offlineQueue.read(window.gt.offlineQueue.prefix + id), roundId);

const clubsOnPage = () => page.locator('[x-text="shot.club"]:visible').allInnerTexts();
const pendingOnPage = () => page.locator('[aria-label="Waiting to sync"]:visible').count();
const currentHoleOnPage = async () => Number(await page.locator('.text-4xl').first().innerText());

// Waits until the play page has synced its queue and reloaded.
async function waitForSync(roundId, timeout = 10000) {
  await page.waitForFunction(
    (id) => !localStorage.getItem('golftrack:offline:' + id),
    roundId,
    { timeout }
  );
  await page.waitForLoadState('load');
  await page.waitForTimeout(500);
}

async function startRound(courseName) {
  await page.goto(`${BASE}/rounds/new/`);
  await page.click(`label:has-text("${courseName}")`);
  await page.click('button[type=submit]');
  await page.waitForURL(/\/rounds\/[a-z0-9]{15}\/play\/$/, { timeout: 10000 });
  return page.url().match(/\/rounds\/([a-z0-9]{15})\/play\/$/)[1];
}

async function cancelRound(roundId) {
  await page.evaluate((id) => window.gt.api(`/api/rounds/${id}/cancel`, { method: 'POST', body: '{}' }), roundId);
}

// --- setup -----------------------------------------------------------------
step('setup');
await signIn(EMAIL);
// One in-progress round per player: clear any left by an earlier, aborted run.
const leftover = await page.evaluate(() => window.gt.api('/api/rounds/in-progress'));
if (leftover) await cancelRound(leftover.id);
const courseName = `Offline Links ${Date.now()}`;
await page.goto(`${BASE}/courses/new/`);
await page.fill('#name', courseName);
await page.click('button:has-text("9 holes")');
await page.click('button[type=submit]');
await page.waitForURL(/\/courses\/[a-z0-9]{15}\/$/, { timeout: 10000 });

let roundId = await startRound(courseName);
const playUrl = page.url();
// Wait for the service worker to take control; the page that installed it
// hands itself over to be cached (the "cache-page" message).
await page.waitForFunction(async () => {
  await navigator.serviceWorker.ready;
  return !!navigator.serviceWorker.controller;
}, null, { timeout: 10000 });
check(true, 'service worker controls the play page');

// --- 1. no network ---------------------------------------------------------
step('1. no network at all');
await page.click('button:has-text("Driver")');
await page.waitForFunction(() => document.body.innerText.includes('1.'), null, { timeout: 5000 });
// The page in the cache predates the Driver shot; it is refreshed after the
// write (debounced 1.5s), which is what lets the reload below show it.
await page.waitForTimeout(2500);

await context.setOffline(true);
await page.waitForSelector('text=Offline — your shots are saved locally', { timeout: 5000 });
check(true, 'offline banner shows');
await page.click('button:has-text("7i")');
await page.click('button:has-text("Putter")');
check(same(await clubsOnPage(), ['Driver', '7i', 'Putter']), 'offline shots appear in the list');
check((await pendingOnPage()) === 2, 'the two offline shots are marked pending');
await page.click('button:has-text("Next")');
check((await currentHoleOnPage()) === 2, 'Next works offline');
await page.click('button:has-text("Driver")');
await page.click('button:has-text("Undo")');
check((await clubsOnPage()).length === 0, 'Undo removes a pending shot offline');
await page.click('button:has-text("SW")');

await page.reload();
await page.waitForTimeout(500);
check((await currentHoleOnPage()) === 2, 'offline reload (from cache) keeps the hole change');
await page.click('button:has-text("Prev")');
check(same(await clubsOnPage(), ['Driver', '7i', 'Putter']), 'offline reload shows the online shot taken after page load, plus the pending ones');
await page.click('button:has-text("Next")');

await context.setOffline(false);
await waitForSync(roundId);
let server = await serverRound(roundId);
check(same(server.holes, { 1: ['Driver', '7i', 'Putter'], 2: ['SW'] }), `server has the shots in order (${JSON.stringify(server.holes)})`);
check(server.currentHole === 2, 'server has the hole change made offline');
check((await pendingOnPage()) === 0, 'nothing pending after sync');

// --- 2. weak signal --------------------------------------------------------
step('2. weak signal (browser says online, requests fail)');
await context.route('**/api/**', (route) => route.abort('internetdisconnected'));
check(await page.evaluate(() => navigator.onLine), 'navigator.onLine is still true');
await page.click('button:has-text("Putter")');
await page.waitForTimeout(500);
check((await pendingOnPage()) === 1, 'the failed shot is queued, not lost');
check(await page.locator('text=Offline — your shots are saved locally').isVisible(), 'banner shows on a failed request');
await page.click('button:has-text("Putter")');
check((await queueOf(roundId)).length === 2, 'a second shot queues behind the first');
await context.unroute('**/api/**');
// No `online` event fires in this case; the 20-second retry timer sends it.
await waitForSync(roundId, 30000);
server = await serverRound(roundId);
check(same(server.holes[2], ['SW', 'Putter', 'Putter']), `retry timer synced the weak-signal shots (${JSON.stringify(server.holes[2])})`);

// --- 2b. lost reply -------------------------------------------------------
step('2b. the server saves a shot but the reply is lost');
await context.route('**/holes/*/shots', async (route) => {
  await route.fetch(); // reaches the server, which saves the shot…
  await route.abort('connectionreset'); // …but the golfer's phone never hears back
});
await page.click('button:has-text("Driver")');
await page.waitForTimeout(500);
check((await pendingOnPage()) === 1, 'the shot with no reply is queued');
await context.unroute('**/holes/*/shots');
await page.evaluate(() => window.gt.offlineQueue.drain());
await waitForSync(roundId);
server = await serverRound(roundId);
check(same(server.holes[2], ['SW', 'Putter', 'Putter', 'Driver']), `the replay did not duplicate it (${JSON.stringify(server.holes[2])})`);

// --- 3. a refused shot -----------------------------------------------------
step('3. one refused shot does not block the rest');
await context.setOffline(true);
await page.click('button:has-text("Next")');
await page.click('button:has-text("Driver")');
// Plant a shot the server will refuse (404: the course has no hole 99) ahead
// of the Driver. Club names are free text, so a bad club would be accepted.
await page.evaluate(([id, uid]) => {
  const key = 'golftrack:offline:' + id;
  const ops = JSON.parse(localStorage.getItem(key));
  ops.splice(ops.length - 1, 0, { op: 'addShot', holeNumber: 99, club: 'Bogus', tempId: 'tmp-bogus', userId: uid });
  localStorage.setItem(key, JSON.stringify(ops));
}, [roundId, await page.evaluate(() => window.gt.userId())]);
await context.setOffline(false);
await page.evaluate(() => window.gt.offlineQueue.drain());
await page.waitForLoadState('load');
await page.waitForTimeout(800);
server = await serverRound(roundId);
check(same(server.holes[3], ['Driver']), `the shot behind the refused one synced (${JSON.stringify(server.holes[3])})`);
const err = await page.locator('p[x-text="error"]').innerText();
check(/Not saved after reconnecting: Bogus on hole 99/.test(err), `the refused shot is reported ("${err}")`);
check((await queueOf(roundId)).length === 0, 'queue is empty');

// --- 4. expired session ----------------------------------------------------
step('4. a 401 while syncing keeps the queue');
await context.setOffline(true);
await page.click('button:has-text("7i")');
await page.evaluate(() => {
  // Replace the token with one the server will reject, as an expiry would.
  const raw = JSON.parse(decodeURIComponent(document.cookie.split('; ').find((c) => c.startsWith('pb_auth=')).slice(8)));
  raw.token = 'expired.' + raw.token;
  document.cookie = 'pb_auth=' + encodeURIComponent(JSON.stringify(raw)) + '; Path=/; SameSite=Lax';
});
await context.setOffline(false);
await page.waitForURL(/\/accounts\/login\//, { timeout: 10000 });
check((await queueOf(roundId)).length === 1, 'queue survived the 401 and the redirect to sign-in');
await page.fill('#email', EMAIL);
await page.fill('#password', PASSWORD);
await page.click('button[type=submit]');
await page.waitForURL(playUrl, { timeout: 10000 });
await waitForSync(roundId);
server = await serverRound(roundId);
check(same(server.holes[3], ['Driver', '7i']), `queued shot synced after signing back in (${JSON.stringify(server.holes[3])})`);

// --- 5. another golfer -----------------------------------------------------
step('5. a queue is never sent with another user\'s session');
await context.setOffline(true);
await page.click('button:has-text("Putter")');
await page.evaluate(() => window.gt.clearToken()); // session lapsed, not a sign-out
await context.setOffline(false);
await signIn(OTHER_EMAIL);
await page.waitForTimeout(1500);
check((await queueOf(roundId)).length === 1, "the first golfer's queue is left alone");
await page.evaluate(() => window.gt.clearToken());
await signIn(EMAIL);
await page.goto(playUrl);
await waitForSync(roundId);
server = await serverRound(roundId);
check(same(server.holes[3], ['Driver', '7i', 'Putter']), `it syncs when its owner signs back in (${JSON.stringify(server.holes[3])})`);

// --- 6. sign-out -----------------------------------------------------------
step('6. sign-out clears offline data');
await context.setOffline(true);
await page.click('button:has-text("Putter")');
// Hold the sync back (before the network returns, or the page syncs and
// reloads straight away) so there is something left to purge.
await context.route('**/api/**', (route) => route.abort('internetdisconnected'));
await context.setOffline(false);
check((await queueOf(roundId)).length === 1, 'a shot is still queued before signing out');
await page.goto(`${BASE}/accounts/logout/`);
await page.click('button:has-text("Sign out")');
await page.waitForURL((u) => !u.pathname.startsWith('/accounts/logout'), { timeout: 10000 });
await context.unroute('**/api/**');
await page.waitForTimeout(500);
const leftovers = await page.evaluate(async () => ({
  keys: Object.keys(localStorage).filter((k) => k.startsWith('golftrack:offline')),
  cached: (await Promise.all((await caches.keys()).map(async (n) => (await (await caches.open(n)).keys()).map((r) => r.url)))).flat()
    .filter((u) => u.includes('/rounds/')),
}));
check(leftovers.keys.length === 0, 'no queued shots left in localStorage');
check(leftovers.cached.length === 0, `no round pages left in the service worker cache (${leftovers.cached.join(', ')})`);

// --- cleanup ---------------------------------------------------------------
await signIn(EMAIL);
await cancelRound(roundId);
await browser.close();

if (failures.length) {
  console.log(`\n${failures.length} problem(s):\n- ${failures.join('\n- ')}`);
  process.exit(1);
}
console.log('\nall offline checks passed');
