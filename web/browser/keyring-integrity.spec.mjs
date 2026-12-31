import { test, expect } from '@playwright/test';
import { enrolledBrowserAccount, newTown, person, signInRestored } from './calendar-account-fixture.mjs';
import { createServer } from 'node:http';
import { readdir, readFile } from 'node:fs/promises';

// Switch a single disposable origin from the old worker to the real hosted asset
// handler. Chromium must carry the old registration across the deployment.
async function upgradeOrigin(baseURL) {
  const sw = await readFile(new URL('../public/sw.js', import.meta.url));
  // Only built assets and these fixture endpoints can be requested upstream.
  const assets = await readdir(new URL('../hosted/dist/', import.meta.url), { recursive: true });
  const paths = ['/', '/sw.js', '/api/auth/me', '/api/settings', ...assets.map(name => '/' + name)];
  const upstreamURLs = new Map(paths.map(path => [path, new URL(path, baseURL)]));

  const phase = { legacy: true, tamperWasm: false, stripIntegrity: false };
  const server = createServer(async (req, res) => {
    try {
      const path = new URL(req.url, 'http://localhost').pathname;
      // An inert, valid same-origin worker isolates CSP enforcement from the retired /sw.js.
      if (path === '/policy-worker.js') {
        res.writeHead(200, { 'Content-Type': 'application/javascript', 'Cache-Control': 'no-store' });
        return res.end('// Intentionally empty.');
      }
      if (phase.legacy && path === '/sw.js') {
        res.writeHead(200, { 'Content-Type': 'application/javascript', 'Cache-Control': 'no-store' });
        return res.end(sw);
      }
      if (phase.legacy && (path === '/' || path === '/index.html')) {
        res.writeHead(200, { 'Content-Type': 'text/html', 'Cache-Control': 'no-store' });
        return res.end('<!doctype html><title>Legacy Calendar</title>');
      }
      const target = upstreamURLs.get(path);
      if (!target || req.method !== 'GET') return res.writeHead(404).end();
      const upstream = await fetch(target, { redirect: 'manual' });
      const headers = Object.fromEntries(upstream.headers);
      delete headers['content-length'];
      delete headers['transfer-encoding'];
      delete headers['content-encoding'];
      let body = Buffer.from(await upstream.arrayBuffer());
      if (phase.tamperWasm && path.endsWith('.wasm')) {
        // Change only diagnostic text. The altered module can still instantiate.
        const offset = body.indexOf('Calendar operation failed');
        if (offset < 0) throw new Error('Missing Wasm test marker');
        body[offset] ^= 0x20;
        if (!WebAssembly.validate(body)) throw new Error('Invalid Wasm fixture');
      }
      if (phase.stripIntegrity && path === '/') {
        body = Buffer.from(body.toString().replace(/(<script\b[^>]*?)\s+integrity="[^"]+"/, '$1'));
      }
      res.writeHead(upstream.status, headers);
      res.end(body);
    } catch { res.writeHead(502).end(); }
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  return { phase, url: 'http://127.0.0.1:' + server.address().port, close: () => {
    server.closeAllConnections();
    return new Promise(resolve => server.close(resolve));
  } };
}

async function installLegacy(page, origin) {
  await page.goto(origin);
  await page.evaluate(async () => {
    await navigator.serviceWorker.register('/sw.js');
    await navigator.serviceWorker.ready;
    if (!navigator.serviceWorker.controller) {
      await new Promise(resolve => navigator.serviceWorker.addEventListener('controllerchange', resolve, { once: true }));
    }
    await (await caches.open('ky-base-pwa-busnes-v3')).put('/assets/sentinel', new Response('legacy'));
  });
  expect(await page.evaluate(async () => ({
    state: (await navigator.serviceWorker.getRegistration()).active.state,
    sentinel: Boolean(await caches.match('/assets/sentinel')),
    controlled: Boolean(navigator.serviceWorker.controller),
  }))).toEqual({ state: 'activated', sentinel: true, controlled: true });
}

test.beforeEach(() => test.skip(process.env.KY_BROWSER_BRAND !== 'krotri', 'Hosted bundle only'));

for (const fragment of ['', '#kh=synthetic-handoff']) {
  test('legacy worker cleanup before Wasm ' + (fragment ? 'with handoff' : 'without handoff'), async ({ page, baseURL }) => {
    const site = await upgradeOrigin(baseURL);
    try {
      await installLegacy(page, site.url);
      const loads = [];
      const fetches = [];
      await page.exposeFunction('recordDocument', info => loads.push(info));
      await page.exposeFunction('recordWasmFetch', info => fetches.push(info));
      await page.addInitScript(() => {
        void window.recordDocument({ controlled: Boolean(navigator.serviceWorker.controller), hash: location.hash });
        const get = window.fetch;
        window.fetch = function(input, options) {
          if (String(input).endsWith('.wasm')) void window.recordWasmFetch(Boolean(navigator.serviceWorker.controller));
          return get.call(this, input, options);
        };
      });
      site.phase.legacy = false;
      await page.goto(site.url + '/?upgrade' + fragment, { waitUntil: 'commit' });
      await expect(page.locator('.ky-legal-line')).toContainText('Krotri');
      expect(loads).toEqual([{ controlled: true, hash: fragment }, { controlled: false, hash: '' }]);
      expect(fetches).toEqual([false]);
      expect(await page.evaluate(async () => ({
        workers: (await navigator.serviceWorker.getRegistrations()).length,
        caches: await caches.keys(), controlled: Boolean(navigator.serviceWorker.controller),
      }))).toEqual({ workers: 0, caches: [], controlled: false });
      const gone = await page.request.get(site.url + '/sw.js');
      expect(gone.status()).toBe(404);
      expect(gone.headers()['cache-control']).toBe('no-store');
    } finally { await site.close(); }
  });
}

test('a worker still controlling the next document blocks startup', async ({ page, baseURL }) => {
  const site = await upgradeOrigin(baseURL);
  try {
    await installLegacy(page, site.url);
    let navigations = 0;
    let modules = 0;
    page.on('request', req => {
      if (req.isNavigationRequest()) navigations++;
      if (req.url().endsWith('.wasm')) modules++;
    });
    // Preserve the real controller across the cleanup navigation.
    await page.addInitScript(() => {
      ServiceWorkerRegistration.prototype.unregister = async () => false;
      // Also exercise a document whose registration is gone but controller is live.
      if (performance.getEntriesByType('navigation')[0]?.type === 'reload') {
        navigator.serviceWorker.getRegistrations = async () => [];
      }
    });
    site.phase.legacy = false;
    await page.goto(site.url + '/?upgrade#kh=unused', { waitUntil: 'commit' });
    await expect.poll(() => navigations).toBe(2);
    await expect(page.getByRole('alert')).toContainText('Clear site data and reload to unlock');
    expect(await page.evaluate(() => Boolean(navigator.serviceWorker.controller))).toBe(true);
    expect(page.url()).not.toContain('#kh=');
    expect(modules).toBe(0);
  } finally { await site.close(); }
});

test('modified Wasm blocks sign-in', async ({ page, baseURL }) => {
  const site = await upgradeOrigin(baseURL);
  try {
    site.phase.legacy = false;
    site.phase.tamperWasm = true;
    let instantiations = 0;
    await page.exposeFunction('recordInstantiation', () => { instantiations++; });
    await page.addInitScript(() => {
      const instantiate = WebAssembly.instantiate;
      WebAssembly.instantiate = (...args) => { void window.recordInstantiation(); return instantiate(...args); };
    });
    const moduleResponse = page.waitForResponse(r => r.url().endsWith('.wasm'));
    await page.goto(site.url);
    await expect(page.getByRole('alert')).toContainText('Calendar encryption could not be loaded');
    expect((await moduleResponse).status()).toBe(200);
    expect(instantiations).toBe(0);
    await expect(page.getByRole('button', { name: 'Sign in' })).toHaveCount(0);
  } finally { await site.close(); }
});

test('Chromium blocks the entry script when its integrity attribute is removed', async ({ page, baseURL }) => {
  const site = await upgradeOrigin(baseURL);
  try {
    site.phase.legacy = false;
    site.phase.stripIntegrity = true;
    const scriptFailure = page.waitForEvent('requestfailed', r => r.resourceType() === 'script');
    const response = await page.goto(site.url);
    expect(response.headers()['integrity-policy']).toBe('blocked-destinations=(script)');
    await scriptFailure;
    expect(await page.locator('#root').innerHTML()).toBe('');
  } finally { await site.close(); }
});

test('hosted CSP blocks service-worker registration in Chromium', async ({ page, baseURL }) => {
  const site = await upgradeOrigin(baseURL);
  try {
    site.phase.legacy = false;
    await page.goto(site.url);
    await expect(page.locator('.ky-legal-line')).toContainText('Krotri');
    const workerURL = site.url + '/policy-worker.js';
    const script = await page.request.get(workerURL);
    expect(script.status()).toBe(200);
    expect(script.headers()['content-type']).toBe('application/javascript');

    const violations = [];
    await page.exposeFunction('recordWorkerViolation', event => violations.push(event));
    const registered = await page.evaluate(async url => {
      document.addEventListener('securitypolicyviolation', event => {
        void window.recordWorkerViolation([event.effectiveDirective, event.disposition, event.blockedURI]);
      });
      try {
        await navigator.serviceWorker.register(url);
        return true;
      } catch {
        return false;
      }
    }, workerURL);
    expect(registered).toBe(false);
    await expect.poll(() => violations).toContainEqual(['worker-src', 'enforce', workerURL]);
    expect(await page.evaluate(async () => (await navigator.serviceWorker.getRegistrations()).length)).toBe(0);
  } finally { await site.close(); }
});

test('hosted sign-in posts a fresh handoff key and checks it before navigation', async ({ page }) => {
  const issuer = 'https://id.calendar.test';
  const starts = [];
  await page.route('**/api/settings', route => route.fulfill({ json: { sso_required: true, keyring_issuer: issuer } }));
  await page.route('**/api/auth/me', route => route.fulfill({ json: { authenticated: false } }));
  await page.route('**/api/sso/kysignon/login*', async route => {
    const request = route.request();
    expect(request.method()).toBe('POST');
    expect(new URL(request.url()).search).toBe('');
    const start = request.postDataJSON();
    expect(start.return_to).toBe('/');
    expect(start.keyring_pk).toMatch(/^[A-Za-z0-9_-]{1622}$/);
    starts.push(start);
    // The first response names a different recipient, the retry echoes the generated key.
    const recipient = starts.length === 1 ? 'incorrect' : start.keyring_pk;
    await route.fulfill({ json: { authorizeUrl: issuer + '/authorize?keyring_pk=' + recipient } });
  });
  await page.route(issuer + '/authorize?*', route => route.fulfill({ contentType: 'text/html', body: '<title>Sign in</title>' }));
  await page.goto('/#/tasks');
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(starts).toHaveLength(1);
  expect(starts[0].auto).toBe(true);
  const pendingSeeds = await page.evaluate(async () => {
    const db = await new Promise((resolve, reject) => {
      const req = indexedDB.open('ky-calendar-keyring');
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
    try {
      return await new Promise((resolve, reject) => {
        const req = db.transaction('seed').objectStore('seed').count();
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
    } finally { db.close(); }
  });
  expect(pendingSeeds).toBe(0);
  expect(await page.evaluate(() => sessionStorage.getItem('ky-keyring-return-hash'))).toBe('#/tasks');
  await page.getByRole('button', { name: 'Try again' }).click();
  await expect(page).toHaveTitle('Sign in');
  expect(starts).toHaveLength(2);
  expect(starts[1].auto).toBe(false);
  expect(starts[1].keyring_pk).not.toBe(starts[0].keyring_pk);
  expect(new URL(page.url()).searchParams.get('keyring_pk')).toBe(starts[1].keyring_pk);
});

test('a hosted member must unlock before a content URL can load collections', async ({ page }) => {
  const content = [];
  page.on('request', request => {
    if (/\/api\/(?:e2ee\/v1\/|calendars|tasks|admin\/)/.test(new URL(request.url()).pathname)) content.push(request.url());
  });
  await page.route('**/api/auth/me', route => route.fulfill({ json: {
    authenticated: true, user: { id: 'customer-member', role: 'user' },
  } }));
  await page.route('**/api/settings', route => route.fulfill({ json: { sso_required: true, keyring_issuer: 'https://id.calendar.test' } }));
  await page.goto('/#/tasks');
  await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Unlock with Krotri Account' })).toBeVisible();
  await expect(page.getByRole('link', { name: 'Suite keyring settings' })).toHaveAttribute('href', 'https://id.calendar.test/#/settings/keyring');
  await expect(page.getByText(/lose your Emergency Kit and access to every trusted browser/)).toBeVisible();
  await page.keyboard.press('n');
  await expect(page.getByRole('dialog')).toHaveCount(0);
  expect(content).toEqual([]);
});


for (const settings of [{ sso_required: false }, {}]) {
  test(`a hosted member is not shown the self-hosted calendar for settings ${JSON.stringify(settings)}`, async ({ page }) => {
    const content = [];
    page.on('request', request => {
      if (/\/api\/(?:events|calendars|tasks|e2ee\/v1\/)/.test(new URL(request.url()).pathname)) content.push(request.url());
    });
    await page.route('**/api/auth/me', route => route.fulfill({ json: {
      authenticated: true, user: { id: 'customer-member', role: 'user' },
    } }));
    await page.route('**/api/settings', route => route.fulfill({ json: settings }));
    await page.goto('/#/calendar');
    await expect(page.getByText(/temporarily unavailable/)).toBeVisible();
    await expect(page.locator('.kc-sidebar, .fc')).toHaveCount(0);
    expect(content).toEqual([]);
  });
}

// The safety number lives in Settings → Account.
async function expectSafetyNumber(page, number) {
  await page.goto('/#/settings/account');
  await expect(page.locator('.safety-number')).toHaveText(number);
  await expect(page.getByText(/can't prove who wrote an entry/)).toBeVisible();
  await page.goto('/#/calendar');
}

// The calendar list's show/hide boxes, present (if in a closed disclosure on phones) while unlocked.
const shown = page => page.locator('.kc-sidebar input[type=checkbox]');

for (const reason of ['sign-out', 'revoked session']) {
  test(`two unlocked tabs discard their calendar on ${reason}`, async ({ page, context }) => {
    const session = await enrolledBrowserAccount(context, page);
    const other = await context.newPage();
    for (const tab of [page, other]) {
      await tab.goto('/');
      // The default calendar lists first.
      await expect(tab.locator('.kc-sidebar .kc-cal-name')).toHaveText(['Calendar', 'Tasks']);
      await expectSafetyNumber(tab, session.safetyNumber);
    }
    await other.route('**/api/**', route => route.abort());
    if (reason === 'sign-out') {
      // The sign-in page leaves for KyIdentity by itself. Signed in again there, this tab would store a new key.
      await context.route('https://id.calendar.test/authorize?*', route => route.fulfill({ contentType: 'text/html', body: '<title>Sign in</title>' }));
      await page.getByRole('button', { name: 'Sign out' }).filter({ visible: true }).click();
    } else {
      session.revoked = true;
      await page.bringToFront();
      await page.evaluate(() => window.dispatchEvent(new Event('focus')));
      await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
    }
    await expect(other.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
    await expect(shown(other)).toHaveCount(0);
    // Even a later valid session cannot use the deleted IndexedDB key after reload.
    await other.unroute('**/api/**');
    session.revoked = false;
    const reads = [];
    other.on('request', req => {
      if (new URL(req.url()).pathname.startsWith('/api/e2ee/v1/')) reads.push(req.url());
    });
    await other.reload();
    await expect(other.getByRole('button', { name: 'Unlock with Krotri Account' })).toBeVisible();
    expect(reads).toEqual([]);
  });
}

test('a sealed event shows in the calendar views and its content never leaves the browser', async ({ page, context }) => {
  // This hour, so it is in the opening week in every zone.
  const start = new Date();
  start.setMinutes(0, 0, 0);
  const title = 'Private sealed title, with punctuation';
  await enrolledBrowserAccount(context, page, { events: [{ Title: title, Notes: 'Private notes\nSecond line',
    Start: start.toISOString(), End: new Date(start.getTime() + 30 * 60000).toISOString() }] });
  const requests = [];
  page.on('request', request => {
    if (!new URL(request.url()).pathname.startsWith('/api/')) return;
    requests.push(request);
  });
  await page.goto('/');
  // Week view on desktop, the week's list on phones.
  const event = page.locator('.fc-event, .fc-list-event', { hasText: title }).first();
  await expect(event).toBeVisible();
  // The form opens the sealed text.
  await event.click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByLabel('Title', { exact: true })).toHaveValue(title);
  await expect(dialog.getByLabel(/^Description/)).toHaveValue('Private notes\nSecond line');
  await page.keyboard.press('Escape');
  for (const view of ['timeGridWeek', 'dayGridMonth', 'timeGridDay', 'listWeek']) {
    await page.locator(`.fc-${view}-button`).click();
    await expect(page.locator('.fc-event, .fc-list-event', { hasText: title }).first()).toBeVisible();
    // KY_SHOTS=<dir> saves each view for review.
    if (process.env.KY_SHOTS) await page.screenshot({ path: `${process.env.KY_SHOTS}/hosted-${view}-${test.info().project.name}.png` });
  }
  // Only reads, and nothing the browser sent names the content.
  expect(requests.filter(r => r.method() !== 'GET').map(r => r.url())).toEqual([]);
  expect(requests.some(r => r.url().includes('/changes'))).toBe(true);
  for (const r of requests) expect(decodeURIComponent(r.url())).not.toContain('Private');
});

// Every write carries its own web-keyring device proof.
function expectSigned(writes) {
  const nonces = new Set();
  for (const write of writes) {
    const proof = JSON.parse(Buffer.from(write.headers?.['x-ky-device-proof'] ?? '', 'base64url').toString() || '{}');
    expect(proof.device_id, write.method + ' ' + write.path).toBe('web-keyring');
    expect(nonces.has(proof.nonce)).toBe(false);
    nonces.add(proof.nonce);
  }
}

// Every write is sealed: no request names the content, the body holds a KCP2 part list, and a
// change names the version it was made from.
function expectSealed(write, kind) {
  expect(decodeURIComponent(write.path)).not.toContain('Private');
  expect(write.body ?? '').not.toContain('Private');
  if (kind === 'object') {
    const sealed = Buffer.from(JSON.parse(write.body).sealed, 'base64');
    expect(sealed.subarray(0, 4).toString()).toBe('KCP2');
    expect(sealed.includes(Buffer.from('Private'))).toBe(false);
  }
}

test('a hosted member creates, edits, moves and deletes a sealed event', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page);
  const items = store.objects.get('personal');
  const only = () => [...items.values()][0];
  const title = 'Private standup, with punctuation';
  await page.goto('/');
  await page.getByRole('button', { name: 'New event' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Title', { exact: true }).fill(title);
  await dialog.getByLabel(/^Description/).fill('Private notes');
  await dialog.getByLabel('Repeat').selectOption('daily');
  await expect(dialog.getByLabel('People')).toHaveCount(0); // no invitations, rooms or meetings here
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  expect(items.size).toBe(1);
  expect(store.writes[0].method).toBe('PUT');
  expect(store.writes[0].headers['if-none-match']).toBe('*');
  expect(only().skeleton).toContain('RRULE:FREQ=DAILY');
  const event = page.locator('.fc-event, .fc-list-event', { hasText: title });
  await expect(event.first()).toBeVisible();

  // Edit the whole series.
  await event.first().click();
  await dialog.getByText('All events').click();
  await dialog.getByLabel('Title', { exact: true }).fill('Private edited');
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(page.locator('.fc-event, .fc-list-event', { hasText: 'Private edited' }).first()).toBeVisible();
  expect(store.writes[1].headers['if-match']).toBe('"1"');
  expect(JSON.parse(store.writes[1].body).expect_parts_version).toBe(1);
  expect(only().parts_version).toBe(2);

  // One occurrence goes; the series stays.
  page.on('dialog', d => d.accept());
  const edited = page.locator('.fc-event, .fc-list-event', { hasText: 'Private edited' });
  // Next week holds seven occurrences whatever today is; on the last day of a week the current
  // view holds only one, and deleting it would leave nothing for the series step below.
  await page.locator('.fc-next-button').click();
  await expect(edited).toHaveCount(7);
  const before = await edited.count();
  await edited.first().click();
  await dialog.getByRole('button', { name: 'Delete', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await expect(edited).toHaveCount(before - 1);
  expect(only().skeleton).toContain('EXDATE');

  // Then the whole series.
  await edited.first().click();
  await dialog.getByText('All events').click();
  await dialog.getByRole('button', { name: 'Delete', exact: true }).click();
  await expect(edited).toHaveCount(0);
  expect(items.size).toBe(0);
  expect(store.writes.at(-1).method).toBe('DELETE');
  expect(store.writes.at(-1).headers['if-match']).toBe('"3"');
  for (const write of store.writes) expectSealed(write, write.method === 'PUT' ? 'object' : 'other');
  expectSigned(store.writes);

  // Dragging moves a one-off event: a mouse in the week grid (phones show the list).
  if (testInfo.project.use.viewport.width <= 720) return;
  await page.locator('.fc-today-button').click(); // back to the week a new event lands in
  await page.getByRole('button', { name: 'New event' }).click();
  await dialog.getByLabel('Title', { exact: true }).fill('Private move me');
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  await page.locator('.fc-timeGridWeek-button').click();
  const moving = page.locator('.fc-timegrid-event', { hasText: 'Private move me' });
  await expect(moving).toBeVisible();
  // The event's own start, not its time zone's.
  const startOf = () => /^DTSTART[^:]*:(.*)$/m.exec(only().skeleton.slice(only().skeleton.indexOf('BEGIN:VEVENT')))[1];
  const was = startOf();
  // The grid scrolls: an evening event starts below the fold until it is brought into view.
  await moving.scrollIntoViewIfNeeded();
  const box = await moving.boundingBox();
  const slot = await page.locator('.fc-timegrid-slot').first().boundingBox();
  // Two hours up from the afternoon on, down before it, so the move stays in the day.
  const dy = Number(was.slice(9, 11)) >= 12 ? -4 * slot.height : 4 * slot.height;
  await page.mouse.move(box.x + box.width / 2, box.y + 8);
  await page.mouse.down();
  await page.mouse.move(box.x + box.width / 2, box.y + 8 + dy / 2, { steps: 5 });
  await page.mouse.move(box.x + box.width / 2, box.y + 8 + dy, { steps: 5 });
  await page.mouse.up();
  await expect.poll(() => only().parts_version).toBe(2);
  expect(startOf()).not.toBe(was);
  expectSealed(store.writes.at(-1), 'object');
});

for (const role of ['reader', 'editor']) {
  test(`a hosted member opens a calendar shared with them as ${role} once they accept its owner`, async ({ page, context }, testInfo) => {
    const title = 'Private garden day', start = new Date();
    start.setHours(12, 0, 0, 0);
    const store = await enrolledBrowserAccount(context, page, { shared: { role, events: [{ Title: title, Notes: '',
      Start: start.toISOString(), End: new Date(start.getTime() + 3_600_000).toISOString() }] } });
    const phone = testInfo.project.use.viewport.width <= 720;
    const calendars = async () => { if (phone) await page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click(); };
    const event = page.locator('.fc-event, .fc-list-event', { hasText: title });
    await page.goto('/');
    await calendars();
    await expect(page.getByText('ann@example.test shared this with you.')).toBeVisible();
    // Before the person decides: nothing of it is read or written, and none of its text shows.
    await expect(event).toHaveCount(0);
    await expect(page.getByText('Garden')).toHaveCount(0);
    expect(store.writes).toEqual([]);
    await page.getByRole('button', { name: 'Review and open' }).click();
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText(store.ownerSafetyNumber)).toBeVisible();
    // Should Ann stop sharing it while the question is open, nothing is accepted.
    const served = store.collections.get('garden'), { grants } = served;
    served.grants = [];
    await dialog.getByRole('button', { name: 'Open calendar' }).click();
    await expect(dialog.getByRole('alert')).toContainText('They no longer share this with you');
    expect(store.writes).toEqual([]);
    served.grants = grants;
    await dialog.getByRole('button', { name: 'Open calendar' }).click();
    const list = page.getByRole('list', { name: 'Shared with you' });
    await expect(list.getByText('Garden')).toBeVisible();
    await expect(list.getByText(role === 'reader' ? 'From ann@example.test · view only' : 'From ann@example.test')).toBeVisible();
    await expect(page.getByRole('button', { name: /^(Edit|Delete) Garden/ })).toHaveCount(0);
    // The settings don't say that sharing is open here, so nothing offers it, for the user's own calendars either.
    await expect(page.getByRole('button', { name: /^Share / })).toHaveCount(0);
    expect(store.writes.map(w => new URL(w.path, 'http://x').pathname)).toEqual(Array(store.writes.length).fill('/api/e2ee/v1/accounts/me/chains/pins'));
    expect(store.writes.length).toBeGreaterThan(0);

    // The choice is kept: after a reload it opens without asking.
    await page.reload();
    await expect(event.first()).toBeVisible();
    const pins = store.writes.length;
    await event.first().click();
    if (role === 'reader') {
      await expect(dialog.getByText(title)).toBeVisible();
      await expect(dialog.getByRole('button', { name: /^(Save|Delete)$/ })).toHaveCount(0);
      await page.keyboard.press('Escape');
      await page.getByRole('button', { name: 'New event' }).click();
      await expect(dialog.getByLabel('Calendar', { exact: true }).locator('option')).toHaveCount(1); // only their own
      return;
    }
    await dialog.getByLabel('Title', { exact: true }).fill('Private garden evening');
    await dialog.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(dialog).toHaveCount(0);
    await expect(page.locator('.fc-event, .fc-list-event', { hasText: 'Private garden evening' }).first()).toBeVisible();
    // A new event goes to the user's own calendar unless they pick the shared one.
    await page.getByRole('button', { name: 'New event' }).click();
    const target = dialog.getByLabel('Calendar', { exact: true });
    await expect(target).toHaveValue('personal');
    await expect(target.locator('optgroup[label="Shared by ann@example.test"] > option')).toHaveText(['Garden']);
    await target.selectOption({ label: 'Garden' });
    await dialog.getByLabel('Title', { exact: true }).fill('Private planting');
    await dialog.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(dialog).toHaveCount(0);
    expect([store.objects.get('personal').size, store.objects.get('garden').size]).toEqual([0, 2]);
    const writes = store.writes.slice(pins);
    expect(writes).toHaveLength(2);
    for (const write of writes) expectSealed(write, 'object');
    expectSigned(writes);
  });
}

test('a page that was open during an update saves nothing, keeps what was typed and says to reload', async ({ page, context }) => {
  const store = await enrolledBrowserAccount(context, page);
  const items = store.objects.get('personal');
  const says = page.getByText(/^Calendar was updated, so this wasn't saved\. .* reload this page\.$/);
  await page.goto('/');
  await page.getByRole('button', { name: 'New event' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Title', { exact: true }).fill('Typed before the update');
  await dialog.getByLabel(/^Description/).fill('Long private notes');
  store.updated = true;
  for (const tries of [1, 2]) {
    await dialog.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(dialog.locator(says)).toBeVisible();
    await expect.poll(() => store.refused.length).toBe(tries);
  }
  await expect(dialog.getByLabel('Title', { exact: true })).toHaveValue('Typed before the update');
  await expect(dialog.getByLabel(/^Description/)).toHaveValue('Long private notes');
  expect([items.size, store.writes.length]).toEqual([0, 0]);

  // The page of today, once reloaded, saves.
  store.updated = false;
  await page.reload();
  await page.getByRole('button', { name: 'New event' }).click();
  await dialog.getByLabel('Title', { exact: true }).fill('Typed before the update');
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  expect(items.size).toBe(1);
});

test('an entry whose save was answered by a proxy error is there once after the next try', async ({ page, context }) => {
  const store = await enrolledBrowserAccount(context, page);
  const items = store.objects.get('personal');
  await page.goto('/');
  await page.getByRole('button', { name: 'New event' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Title', { exact: true }).fill('Dentist');
  store.unsure = true;
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(dialog.getByText(/^Calendar could not confirm the save\./)).toBeVisible();
  const kept = [...items].map(([name, o]) => [name, o.sealed]);
  expect(kept).toHaveLength(1);
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(dialog).toHaveCount(0);
  // The second try sealed the entry again, under the same name, and what the first one stored is it.
  expect([...items].map(([name, o]) => [name, o.sealed])).toEqual(kept);
  const [first, second] = store.writes;
  expect(second.path).toBe(first.path);
  expect(JSON.parse(second.body).sealed).not.toBe(JSON.parse(first.body).sealed);
  expect(store.writes).toHaveLength(2);
});

test('a hosted member creates and renames a sealed calendar; its colour stays in the browser', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page);
  await page.goto('/');
  if (testInfo.project.use.viewport.width <= 720) await page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click();
  await page.getByRole('button', { name: 'Add a calendar' }).click();
  await expect(page.getByRole('menuitem')).toHaveText(['New calendar', 'Subscribe to a calendar', 'Import a file']);
  await page.getByRole('menuitem', { name: 'New calendar' }).click();
  await expect(page.getByLabel('Holds').locator('option')).toHaveText(['Events', 'Tasks']);
  await page.getByLabel('Name', { exact: true }).fill('Private project');
  await page.getByRole('button', { name: 'Add calendar' }).click();
  const row = page.locator('.kc-sidebar li', { hasText: 'Private project' });
  await expect(row).toBeVisible();
  const [create] = store.writes;
  expect(create.method).toBe('POST');
  const body = JSON.parse(create.body);
  expect(body.components).toEqual(['VEVENT']);
  expect(body.color ?? '').toBe('');
  const proof = JSON.parse(Buffer.from(create.headers['x-ky-device-proof'], 'base64url'));
  expect(proof.device_id).toBe('web-keyring');

  await row.getByRole('button', { name: 'Edit Private project' }).click();
  await row.getByLabel('Name').fill('Private renamed');
  await row.getByLabel('Colour').fill('#336699');
  await row.getByRole('button', { name: 'Save' }).click();
  await expect(page.locator('.kc-sidebar li', { hasText: 'Private renamed' })).toBeVisible();
  const rename = store.writes[1];
  expect(rename.path).toContain('/api/e2ee/v1/calendars/' + body.id + '/metadata');
  expect(store.writes).toHaveLength(2);
  for (const write of store.writes) {
    expectSealed(write, 'other');
    expect(write.body).not.toMatch(/336699/i);
  }
  expectSigned(store.writes);
  // After a reload the sealed name opens again and the colour comes from this browser.
  await page.reload();
  if (testInfo.project.use.viewport.width <= 720) await page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click();
  const swatch = page.locator('.kc-sidebar li', { hasText: 'Private renamed' }).locator('.kc-swatch');
  await expect(swatch).toHaveCSS('background-color', 'rgb(51, 102, 153)');
});

test('a hosted member subscribes to an outside calendar with a sealed name, refreshes it and changes its link', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page);
  await page.goto('/');
  const sidebar = async () => {
    if (testInfo.project.use.viewport.width <= 720) await page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click();
  };
  await sidebar();
  await page.getByRole('button', { name: 'Add a calendar' }).click();
  await page.getByRole('menuitem', { name: 'Subscribe to a calendar' }).click();
  const form = page.getByRole('form', { name: 'Subscribe to a calendar' });
  await expect(form).toContainText('The server fetches the link');
  await form.getByLabel('Link').fill('https://fail.example/team.ics');
  await form.getByLabel('Name').fill('Private team feed');
  await form.getByRole('button', { name: 'Subscribe' }).click();
  await expect(form.getByRole('alert')).toHaveText('The link did not answer. The calendar “Private team feed” was created and stays empty until a link loads.');
  await form.getByLabel('Link').fill('webcal://feeds.example/team.ics');
  await form.getByRole('button', { name: 'Subscribe' }).click();
  await expect(form).toHaveCount(0);
  const row = page.locator('.kc-sidebar li', { hasText: 'Private team feed' });
  await expect(row).toHaveCount(1);
  const subs = store.writes.filter((w) => w.path.includes('/api/subscriptions'));
  const create = JSON.parse(store.writes.find((w) => w.path.endsWith('/api/e2ee/v1/calendars')).body);
  expect(subs.map((w) => JSON.parse(w.body))).toEqual([
    { calendar_id: create.id, url: 'https://fail.example/team.ics' }, { calendar_id: create.id, url: 'webcal://feeds.example/team.ics' },
  ]);
  expect(store.writes.filter((w) => w.path.endsWith('/api/e2ee/v1/calendars'))).toHaveLength(1);

  await row.getByRole('button', { name: 'Edit Private team feed' }).click();
  await expect(row).toContainText('Subscribed · feeds.example');
  await row.getByRole('button', { name: 'Refresh Private team feed' }).click();
  await expect(row.getByRole('button', { name: 'Refresh Private team feed' })).toBeVisible();
  await row.getByRole('button', { name: 'Change link of Private team feed' }).click();
  await row.getByLabel('Link', { exact: true }).fill('https://other.example/team.ics');
  await row.getByRole('button', { name: 'Save link' }).click();
  await expect(row).toContainText('Subscribed · other.example');
  const patch = store.writes.find((w) => w.method === 'PATCH');
  expect(new URL(patch.path).pathname).toBe('/api/subscriptions/' + create.id);
  expect(JSON.parse(patch.body)).toEqual({ url: 'https://other.example/team.ics' });
  expect(store.writes.some((w) => w.method === 'POST' && w.path.endsWith('/api/calendars/' + create.id + '/refresh'))).toBe(true);
  for (const write of store.writes) expectSealed(write, 'other');
  // Its events are read-only: nothing adds to it.
  await page.getByRole('button', { name: 'Add a calendar' }).click();
  await page.getByRole('menuitem', { name: 'Import a file' }).click();
  expect(await page.getByLabel('Add to').locator('option').allTextContents()).not.toContain('Private team feed');
});

test('a hosted member imports a CSV and an .ics file in the browser, each event sealed', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page);
  const items = store.objects.get('personal');
  await page.goto('/');
  const openImport = async () => {
    const add = page.getByRole('button', { name: 'Add a calendar' });
    if (testInfo.project.use.viewport.width <= 720 && !await add.isVisible()) await page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click();
    await add.click();
    await page.getByRole('menuitem', { name: 'Import a file' }).click();
    return page.getByRole('dialog', { name: 'Import a file' });
  };
  const csv = 'Subject,Start Date,Start Time,End Date,End Time,All day event,Location\r\n' +
    'Private review,12/14/2026,9:00 AM,12/14/2026,10:00 AM,False,Private room\r\n' +
    'Private holiday,12/24/2026,,12/24/2026,,True,\r\n' +
    'Private old,12/14/1800,9:00 AM,12/14/1800,10:00 AM,False,\r\n';
  let dialog = await openImport();
  await dialog.getByLabel('File').setInputFiles({ name: 'Private trips.csv', mimeType: 'text/csv', buffer: Buffer.from(csv) });
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('status')).toContainText('Imported 2 events. 1 row skipped.');
  await expect(dialog.getByRole('status')).toContainText('Row 4: years must be 1900 to 9000');
  await dialog.getByRole('button', { name: 'Done' }).click();
  expect(items.size).toBe(2);
  const puts = store.writes.filter((w) => w.method === 'PUT');
  expect(puts).toHaveLength(2);
  for (const write of puts) {
    expectSealed(write, 'object');
    expect(write.headers['if-none-match']).toBe('*');
    expect(write.body).not.toContain('Private');
  }
  // The same file again adds nothing: each row keeps its UID.
  dialog = await openImport();
  await dialog.getByLabel('File').setInputFiles({ name: 'Private trips.csv', mimeType: 'text/csv', buffer: Buffer.from(csv) });
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('status')).toContainText('Imported 0 events. 2 already there. 1 row skipped.');
  await dialog.getByRole('button', { name: 'Done' }).click();
  expect(items.size).toBe(2);

  // An .ics into a new calendar: read first, then the calendar is made and filled.
  const ics = 'BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:private-1@example\r\nDTSTAMP:20261201T000000Z\r\n' +
    'DTSTART:20261215T090000Z\r\nDTEND:20261215T100000Z\r\nSUMMARY:Private planning\r\nATTENDEE:mailto:private@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n';
  dialog = await openImport();
  await dialog.getByLabel('File').setInputFiles({ name: 'notes.txt', mimeType: 'text/plain', buffer: Buffer.from('hello') });
  await dialog.getByLabel('Add to').selectOption('new');
  await dialog.getByLabel('Name').fill('Imported');
  const before = store.writes.length;
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('alert')).toContainText('This is not a calendar file');
  expect(store.writes.length).toBe(before);
  await dialog.getByLabel('File').setInputFiles({ name: 'plan.ics', mimeType: 'text/calendar', buffer: Buffer.from(ics) });
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('status')).toContainText('Imported 1 event.');
  const created = JSON.parse(store.writes.find((w) => w.method === 'POST' && w.path.endsWith('/api/e2ee/v1/calendars')).body);
  const [planned] = [...store.objects.get(created.id).values()];
  // The file's UID stays sealed: a random one names the object, and nothing sent carries it.
  expect(planned.uid).toMatch(/^ics-/);
  const put = store.writes.at(-1);
  expectSealed(put, 'object');
  expect(put.body).not.toMatch(/Private|ATTENDEE/);
  for (const write of store.writes.slice(before)) expect(decodeURIComponent(write.path) + (write.body ?? '')).not.toMatch(/private-1|example/);
  // The same file again finds the item by its sealed import key.
  await dialog.getByRole('button', { name: 'Done' }).click();
  dialog = await openImport();
  await dialog.getByLabel('File').setInputFiles({ name: 'plan.ics', mimeType: 'text/calendar', buffer: Buffer.from(ics) });
  await dialog.getByLabel('Add to').selectOption(created.id);
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('status')).toContainText('Imported 0 events. 1 already there.');
  expect(store.objects.get(created.id).size).toBe(1);
  // Another file's item under the same UID is another event.
  await dialog.getByRole('button', { name: 'Done' }).click();
  dialog = await openImport();
  await dialog.getByLabel('File').setInputFiles({ name: 'other.ics', mimeType: 'text/calendar', buffer: Buffer.from(ics.replace('Private planning', 'Private review')) });
  await dialog.getByLabel('Add to').selectOption(created.id);
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('status')).toContainText('Imported 1 event.');
  expect(store.objects.get(created.id).size).toBe(2);
  // A Windows-1252 file (é is the byte 0xE9) imports like a UTF-8 one.
  await dialog.getByRole('button', { name: 'Done' }).click();
  dialog = await openImport();
  await dialog.getByLabel('File').setInputFiles({ name: 'legacy.ics', mimeType: 'text/calendar', buffer: Buffer.from(ics.replace('private-1@', 'legacy-1@').replace('Private planning', 'Private café'), 'latin1') });
  await dialog.getByLabel('Add to').selectOption(created.id);
  await dialog.getByRole('button', { name: 'Import' }).click();
  await expect(dialog.getByRole('status')).toContainText('Imported 1 event.');
  await expect(dialog).not.toContainText('Reload the page');
  expect(store.objects.get(created.id).size).toBe(3);
});

test('a hosted member exports every calendar as a file made in the browser', async ({ page, context }) => {
  const store = await enrolledBrowserAccount(context, page, { events: [
    { Title: 'Private exported <b>review</b>', Notes: 'Private agenda', Start: '2026-12-14T08:00:00Z', End: '2026-12-14T09:00:00Z' },
    { Title: 'Private damaged', Notes: '', Start: '2026-12-15T08:00:00Z', End: '2026-12-15T09:00:00Z' },
  ] });
  // The second event's ciphertext is damaged: the export names it as missing and still finishes.
  const damaged = store.objects.get('personal').get('fixture-1.ics');
  const sealed = Buffer.from(damaged.sealed, 'base64');
  sealed[sealed.length - 1] ^= 1;
  damaged.sealed = sealed.toString('base64');
  await page.goto('/#/settings/export');
  const requests = [];
  page.on('request', request => requests.push(request));
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByRole('button', { name: 'Export', exact: true }).click()]);
  expect(download.suggestedFilename()).toMatch(/^Krotri Calendar \d{4}-\d{2}-\d{2}\.zip$/);
  await expect(page.getByRole('status')).toContainText('Your browser is now saving Krotri Calendar');
  await expect(page.getByRole('alert')).toContainText("1 item this browser couldn't open");
  // The zip stores its files uncompressed, so their text is in it as written.
  const zip = (await readFile(await download.path())).toString('utf8');
  expect(zip).toContain('Overview.html');
  expect(zip).toContain('SUMMARY:Private exported <b>review</b>');
  expect(zip).toContain('DESCRIPTION:Private agenda');
  expect(zip).toContain('Private exported &lt;b&gt;review&lt;/b&gt;');
  expect(zip).toContain('1 event, in Calendar.ics');
  expect(zip).toMatch(/Contents as of /);
  expect(zip).not.toContain('Private damaged');
  // Nothing is written, and nothing readable goes out: only the reads that also show a calendar.
  expect(store.writes).toHaveLength(0);
  expect(requests.length).toBeGreaterThan(0);
  for (const request of requests) {
    expect(request.method()).toBe('GET');
    expect(decodeURIComponent(request.url())).not.toMatch(/Private/);
  }
});

test('a sign-in for an organisation due for deletion shows the export and nothing else', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page, { exportOnly: true, leaving: true, shared: { role: 'editor' }, events: [
    { Title: 'Private leaving review', Notes: 'Private agenda', Start: '2026-12-14T08:00:00Z', End: '2026-12-14T09:00:00Z' },
  ] });
  await page.goto('/#/calendar'); // an old bookmark leads to the same page
  await expect(page.getByText('is due to be deleted')).toBeVisible();
  await expect(page.getByRole('navigation')).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'New event' })).toHaveCount(0);
  await page.screenshot({ path: testInfo.outputPath('export-only.png') });
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByRole('button', { name: 'Export', exact: true }).click()]);
  const zip = (await readFile(await download.path())).toString('utf8');
  expect(zip).toContain('SUMMARY:Private leaving review');
  expect(zip).toContain('DESCRIPTION:Private agenda');
  // What isn't in it is said, on the page and in the file.
  await expect(page.getByRole('alert')).toContainText('1 calendar shared with you (ask the owner for a copy)');
  expect(zip).toContain('What is not in this export');
  expect(store.writes).toHaveLength(0);
  expect(store.refused.filter(r => !r.startsWith('GET '))).toEqual([]);
  await page.getByRole('button', { name: 'Sign out' }).click();
  await expect(page.getByText('is due to be deleted')).toHaveCount(0);
});

for (const [how, left] of [['ends', 'revoked'], ['is taken back', 'stopped']]) {
  test(`an open export page says so when the export of a paused organisation ${how}`, async ({ page, context }, testInfo) => {
    const store = await enrolledBrowserAccount(context, page, { exportOnly: true });
    await page.goto('/');
    await expect(page.getByText('plan is paused')).toBeVisible();
    store[left] = true;
    await page.evaluate(() => window.dispatchEvent(new Event('focus'))); // as coming back to the tab: it asks the server
    await expect(page.getByRole('heading', { name: left === 'revoked' ? 'Your session ended' : 'Krotri Calendar isn’t available' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Export' })).toHaveCount(0);
    await expect(page.getByText(/encryption key|Emergency Kit/)).toHaveCount(0);
    await page.screenshot({ path: testInfo.outputPath('export-ended.png') });
    const started = page.waitForRequest(r => r.url().endsWith('/api/sso/kysignon/login') && r.method() === 'POST');
    await page.getByRole('button', { name: 'Sign in again' }).click();
    await started;
  });
}

test('somebody with no account here is told that there is nothing to export, and may use another account', async ({ page }, testInfo) => {
  const starts = [];
  await page.route('**/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/settings') return route.fulfill({ json: { sso_required: true, keyring_issuer: 'https://identity.example.test' } });
    if (path === '/api/auth/me') return route.fulfill({ json: { authenticated: false } });
    if (path === '/api/sso/kysignon/login') starts.push(route.request().postDataJSON());
    return route.fulfill({ status: 503, json: {} });
  });
  await page.goto('/login?sso_error=nothing_to_export');
  await expect(page.getByRole('heading', { name: 'Nothing to export' })).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('nothing-to-export.png') });
  expect(starts).toEqual([]);
  await page.getByRole('button', { name: 'Sign in with another account' }).click();
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(starts).toMatchObject([{ step_up: true }]);
});

test('a browser signed in before the organisation stopped is told so and offered a new sign-in', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page, { events: [
    { Title: 'Private review', Notes: '', Start: '2026-12-14T08:00:00Z', End: '2026-12-14T09:00:00Z' },
  ] });
  await page.goto('/#/tasks');
  await expect(page.getByRole('navigation', { name: 'Primary' })).toBeVisible();
  await page.waitForLoadState('networkidle'); // or a request of the page's own is refused before the click
  store.stopped = true;
  // The open page learns it from its next request, one opened later from the first.
  await page.getByRole('navigation', { name: 'Primary' }).getByRole('button', { name: 'Calendar' }).click();
  const again = page.getByRole('button', { name: 'Sign in again' });
  await expect(again).toBeVisible();
  await expect(page.getByRole('navigation')).toHaveCount(0);
  await page.reload();
  await expect(page.getByText('sign in again to export your calendars')).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath('org-stopped.png') });
  const started = page.waitForRequest(r => r.url().endsWith('/api/sso/kysignon/login') && r.method() === 'POST');
  await again.click();
  expect((await started).postDataJSON().step_up).toBe(false);
});

test('a hosted member adds, completes, edits and deletes sealed tasks', async ({ page, context }, testInfo) => {
  const store = await enrolledBrowserAccount(context, page);
  const items = store.objects.get('tasks');
  const only = () => [...items.values()][0];
  await page.goto('/#/tasks');
  if (testInfo.project.use.viewport.width <= 720) await page.locator('.kc-picker summary', { hasText: 'Lists' }).click();
  await page.getByRole('button', { name: /^All tasks/ }).click();
  await expect(page.getByRole('button', { name: 'Progress' })).toHaveCount(0);
  await page.getByLabel('Quick add a task').fill('Private buy milk tomorrow !high');
  await page.getByRole('button', { name: 'Add task' }).click();
  const row = page.locator('.tk-row', { hasText: 'Private buy milk' });
  await expect(row).toBeVisible();
  expect(items.size).toBe(1);
  expect(store.writes[0].headers['if-none-match']).toBe('*');
  expect(only().skeleton).toMatch(/^DUE/m);

  // Complete it, then reopen it from Completed.
  await row.getByRole('checkbox').click();
  await expect(row).toHaveCount(0);
  expect(store.writes[1].headers['if-match']).toBe('"1"');
  expect(only().skeleton).toContain('STATUS:COMPLETED');
  await page.getByRole('button', { name: 'Completed' }).click();
  await page.locator('.tk-row', { hasText: 'Private buy milk' }).getByRole('checkbox').click();
  await page.getByRole('button', { name: 'Open', exact: true }).click();
  // The Completed list stays on screen until the Open list loads: wait for the reopened row.
  await expect(row.getByRole('checkbox')).not.toBeChecked();

  // Edit in the form: no subtasks or habit here.
  await row.locator('.tk-open').click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByText('Subtasks')).toHaveCount(0);
  await dialog.getByLabel('Title').fill('Private buy oat milk');
  await dialog.getByRole('button', { name: 'Save' }).click();
  await expect(page.locator('.tk-row', { hasText: 'Private buy oat milk' })).toBeVisible();
  expect(only().parts_version).toBe(4);

  // Delete it.
  page.on('dialog', d => d.accept());
  await page.locator('.tk-row', { hasText: 'Private buy oat milk' }).locator('.tk-open').click();
  await dialog.getByRole('button', { name: 'Delete' }).click();
  await expect(page.locator('.tk-row', { hasText: 'Private' })).toHaveCount(0);
  expect(items.size).toBe(0);
  for (const write of store.writes) expectSealed(write, write.method === 'PUT' ? 'object' : 'other');

  // A new list is a sealed task collection.
  if (testInfo.project.use.viewport.width <= 720) await page.locator('.kc-picker summary', { hasText: 'Lists' }).click();
  await page.getByRole('button', { name: 'Add a list or area' }).click();
  await expect(page.getByRole('menuitem')).toHaveText(['New list']);
  await page.getByRole('menuitem', { name: 'New list' }).click();
  await page.getByLabel('List name').fill('Private errands');
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByRole('heading', { name: 'Private errands' })).toBeVisible();
  const created = store.writes.at(-1);
  expect(created.method).toBe('POST');
  expect(JSON.parse(created.body).components).toEqual(['VTODO']);
  expectSealed(created, 'other');
});

test.describe('in a named time zone', () => {
  // A browser has no zoneinfo files: only the module's embedded zone data lays this out.
  test.use({ timezoneId: 'Australia/Adelaide' });
  test('a sealed event lays out', async ({ page, context }) => {
    const start = new Date();
    start.setMinutes(0, 0, 0);
    await enrolledBrowserAccount(context, page, { events: [{ Title: 'Zoned sealed event', Notes: '',
      Start: start.toISOString(), End: new Date(start.getTime() + 30 * 60000).toISOString() }] });
    await page.goto('/');
    expect(await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)).toBe('Australia/Adelaide');
    await expect(page.locator('.fc-event, .fc-list-event', { hasText: 'Zoned sealed event' }).first()).toBeVisible();
  });
});

// keptKeys counts the keys in the browser; renewKey first stores the one there again, as a new sign-in does.
const keptKeys = (page, renewKey = false) => page.evaluate(renew => new Promise((resolve, reject) => {
  const req = indexedDB.open('ky-calendar-keyring');
  req.onerror = () => reject(req.error);
  req.onsuccess = () => {
    const tx = req.result.transaction('kek', 'readwrite');
    const keys = tx.objectStore('kek');
    if (renew) keys.get('current').onsuccess = e => { keys.put({ ...e.target.result, cachedAt: Date.now() }, 'current'); };
    const count = keys.count();
    tx.oncomplete = () => { req.result.close(); resolve(count.result); };
    tx.onabort = () => reject(tx.error);
  };
}), renewKey);
const epochOf = page => page.evaluate(() => Number(localStorage.getItem('ky-calendar-revocation-epoch')));
const signedOut = { json: { authenticated: false } };

// opensAfterItsSignInEnded leaves an unlocked page and opens it again when /api/auth/me gives answer. It returns
// how many keys were there when the server was asked, and when the sign-in page asked for a sign-in, which it does by itself.
async function opensAfterItsSignInEnded(page, answer) {
  await page.goto('/');
  await expect(shown(page).first()).toBeAttached();
  await page.goto('about:blank');
  let asked;
  await page.route('**/api/auth/me', async route => {
    asked ??= await keptKeys(page);
    await route.fulfill(answer);
  });
  let left;
  await page.route('**/api/sso/kysignon/login*', async route => {
    left ??= await keptKeys(page);
    await route.fulfill({ status: 503, json: {} });
  });
  await page.goto('/');
  return () => ({ asked, left });
}

test('a key kept for a sign-in that ended while no page was open is gone before the sign-in page shows', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  const keys = await opensAfterItsSignInEnded(page, signedOut);
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(keys()).toEqual({ asked: 1, left: 0 });
});

test('a key kept for a sign-in that a restore of KyIdentity ended stays for the next one, until a stricter end', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  let keys = await opensAfterItsSignInEnded(page, signInRestored);
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(keys()).toEqual({ asked: 1, left: 1 });
  expect(await epochOf(page)).toBe(0);
  // The sign-in is ended for another reason as well: the server no longer speaks of a restore.
  await page.unrouteAll();
  await page.route('**/api/auth/me', route => route.fulfill(signedOut));
  await page.route('**/api/sso/kysignon/login*', route => route.fulfill({ status: 503, json: {} }));
  await page.reload();
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(await keptKeys(page)).toBe(0);
});

for (const how of ['restored', 'revoked']) {
  test(`an open calendar whose sign-in was ${how} ${how === 'restored' ? 'opens again with the key it kept, and stores the copy' : 'keeps nothing that opens it'}`, async ({ page, context }) => {
    const session = await enrolledBrowserAccount(context, page);
    const other = await context.newPage();
    for (const tab of [page, other]) {
      await tab.goto('/');
      await expect(shown(tab).first()).toBeAttached();
    }
    // KyIdentity gives another key from now on, which doesn't open the account's copy.
    session.newKey();
    session.revoked = how === 'restored' ? 'restored' : true;
    await page.bringToFront();
    await page.evaluate(() => window.dispatchEvent(new Event('focus')));
    await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
    expect(await keptKeys(page)).toBe(how === 'restored' ? 1 : 0);
    expect(await epochOf(page)).toBe(how === 'restored' ? 0 : 1);
    // The other tab asks for itself, and says the same.
    await other.evaluate(() => window.dispatchEvent(new Event('focus')));
    await expect(other.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
    await expect(shown(other)).toHaveCount(0);
    session.revoked = false;
    await page.getByRole('button', { name: 'Unlock with' }).click();
    if (how === 'revoked') {
      await expect(page.getByRole('heading', { name: 'Your calendar can’t be opened here' })).toBeVisible();
      return;
    }
    await expect(shown(page).first()).toBeAttached();
    await expectSafetyNumber(page, session.safetyNumber);
    await page.getByRole('group', { name: 'Encryption key' }).getByRole('button', { name: 'Store my key again' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Your key is stored.' })).toBeVisible();
  });
}

for (const [who, answer] of Object.entries({
  'a suspended organization': { status: 403, json: { error: 'Not active', code: 'org_not_active' } },
  'a proxy': { status: 404, body: 'Not found' },
  'an outage': { status: 503, json: { code: 'unavailable' } },
})) {
  test(`the kept key stays when ${who} answers instead`, async ({ page, context }) => {
    await enrolledBrowserAccount(context, page);
    const keys = await opensAfterItsSignInEnded(page, answer);
    await expect({
      403: page.getByRole('heading', { name: /isn’t available$/ }),
      404: page.getByRole('heading', { name: "Couldn't sign in" }),
      503: page.getByText('temporarily unavailable'),
    }[answer.status]).toBeVisible();
    expect(keys().asked).toBe(1);
    expect(await keptKeys(page)).toBe(1);
    expect(await epochOf(page)).toBe(0);
  });
}

// While refuses is set, this browser deletes no key.
const refuseDeletes = () => {
  const real = IDBObjectStore.prototype.delete;
  window.refuses = true;
  IDBObjectStore.prototype.delete = function (key) {
    if (window.refuses) throw new DOMException('Full', 'QuotaExceededError');
    return real.call(this, key);
  };
};
const keyLeft = page => page.getByRole('heading', { name: 'Your calendar key may still be here' });

test('a kept key that cannot be deleted is said before any sign-in starts, and is gone once a retry works', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  await page.addInitScript(refuseDeletes);
  const keys = await opensAfterItsSignInEnded(page, signedOut);
  await expect(keyLeft(page)).toBeVisible();
  await expect(page.getByRole('alert')).toContainText('clear this site’s data');
  await page.getByRole('button', { name: 'Try to delete it again' }).click();
  await expect(page.getByRole('button', { name: 'Try to delete it again' })).toBeEnabled();
  await expect(keyLeft(page)).toBeVisible();
  expect(keys()).toEqual({ asked: 1, left: undefined }); // no sign-in was started
  expect(await keptKeys(page)).toBe(1);
  await page.evaluate(() => { window.refuses = false; });
  await page.getByRole('button', { name: 'Try to delete it again' }).click();
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  await expect(page.getByText('clear this site’s data')).toHaveCount(0);
  expect(keys().left).toBe(0);
});

for (const [who, signedIn, stays] of [
  ['the same person signed in again in another tab', undefined, false],
  ['an administrator signed in and the key is still here', 'admin', true],
  ['an administrator signed in and the key is gone', 'admin', false],
]) {
  test(`the notice about a key that stayed ${stays ? 'stays' : 'goes'} when ${who}`, async ({ page, context }) => {
    await enrolledBrowserAccount(context, page);
    await page.addInitScript(refuseDeletes);
    await opensAfterItsSignInEnded(page, signedOut);
    await expect(keyLeft(page)).toBeVisible();
    if (signedIn) await page.route('**/api/auth/me', route => route.fulfill({ json: { authenticated: true, user: { id: 'admin', username: 'admin', role: 'admin' } } }));
    else {
      await page.unroute('**/api/auth/me');
      await keptKeys(page, true);
    }
    if (signedIn && !stays) await page.evaluate(() => new Promise(resolve => {
      const req = indexedDB.open('ky-calendar-keyring');
      req.onsuccess = () => {
        const tx = req.result.transaction('kek', 'readwrite');
        tx.objectStore('kek').clear();
        tx.oncomplete = () => { req.result.close(); resolve(); };
      };
    }));
    await page.getByRole('button', { name: 'Try to delete it again' }).click();
    if (signedIn) await expect(page.getByRole('button', { name: 'Sign out' }).filter({ visible: true })).toBeVisible();
    else await expect(shown(page).first()).toBeAttached();
    await expect(page.getByText('clear this site’s data')).toHaveCount(stays ? 1 : 0);
    expect(await keptKeys(page)).toBe(signedIn && !stays ? 0 : 1);
  });
}

test('a record of a shared calendar that could not be stored is said on the locked page too', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  await page.goto('/');
  await expect(shown(page).first()).toBeAttached();
  await page.evaluate(() => { window.dispatchEvent(new CustomEvent('ky-calendar-grant-unsaved', { detail: true })); });
  const notice = page.getByRole('alert').filter({ hasText: 'newest security record' });
  await expect(notice).toBeVisible();
  await page.evaluate(() => { new BroadcastChannel('ky-calendar-session').postMessage({ type: 'wipe' }); });
  await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
  await expect(notice).toBeVisible();
});

test('a sign-out that cannot delete the key says so afterwards, and signs in again only on request', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  await page.addInitScript(refuseDeletes);
  await page.goto('/');
  await expect(shown(page).first()).toBeAttached();
  await page.route('**/api/auth/logout', route => route.fulfill({ json: {} }));
  let started = 0;
  await page.route('**/api/sso/kysignon/login*', async route => {
    started++;
    await route.fulfill({ status: 503, json: {} });
  });
  await page.getByRole('button', { name: 'Sign out' }).filter({ visible: true }).click();
  await expect(keyLeft(page)).toBeVisible();
  await expect(page.getByRole('alert')).toContainText('clear this site’s data');
  expect([started, await keptKeys(page)]).toEqual([0, 1]);
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  await expect(page.getByRole('alert')).toContainText('clear this site’s data'); // it stays true
  expect(started).toBe(1);
});

test("a key kept after a restore of KyIdentity goes when somebody else signs in as an administrator, not before", async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  await page.goto('/');
  await expect(shown(page).first()).toBeAttached();
  await page.goto('about:blank');
  let subject = 'subject';
  await page.route('**/api/auth/me', route => route.fulfill({ json: { authenticated: true, user: { id: 'admin', username: 'admin', role: 'admin', sso_subject: subject } } }));
  const signOut = page.getByRole('button', { name: 'Sign out' }).filter({ visible: true });
  await page.goto('/');
  await expect(signOut).toBeVisible();
  expect(await keptKeys(page)).toBe(1); // the same person, whose role the restore may have changed
  subject = 'somebody-else';
  await page.reload();
  await expect(signOut).toBeVisible();
  expect(await keptKeys(page)).toBe(0);
  await expect(keyLeft(page)).toHaveCount(0);
});

test("an administrator's sign-out deletes the key kept from their time as a member", async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  await page.goto('/');
  await expect(shown(page).first()).toBeAttached();
  let ended = false;
  await page.route('**/api/auth/me', route => route.fulfill({ json: ended ? { authenticated: false }
    : { authenticated: true, user: { id: 'admin', username: 'admin', role: 'admin', sso_subject: 'subject' } } }));
  await page.route('**/api/auth/logout', route => { ended = true; return route.fulfill({ json: {} }); });
  await page.route('**/api/sso/kysignon/login*', route => route.fulfill({ status: 503, json: {} }));
  await page.reload();
  const signOut = page.getByRole('button', { name: 'Sign out' }).filter({ visible: true });
  await expect(signOut).toBeVisible();
  expect(await keptKeys(page)).toBe(1);
  await signOut.click();
  await expect(page.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
  expect(await keptKeys(page)).toBe(0);
});

for (const again of [false, true]) {
  test(`a tab that finds the sign-in ended ${again ? 'leaves the key and the page of a newer sign-in alone' : 'locks the other tab too'}`, async ({ page, context }) => {
    await enrolledBrowserAccount(context, page);
    await page.goto('/');
    await expect(shown(page).first()).toBeAttached();
    const late = await context.newPage();
    // The other tabs hear of it before the key goes: a sign-in that stores its key right after must not be locked.
    await late.addInitScript(() => {
      const real = IDBObjectStore.prototype.delete;
      IDBObjectStore.prototype.delete = function (key) {
        if (this.name === 'kek') window.epochAtDelete = localStorage.getItem('ky-calendar-revocation-epoch');
        return real.call(this, key);
      };
    });
    const [asked, answer] = [Promise.withResolvers(), Promise.withResolvers()];
    await late.route('**/api/auth/me', async route => {
      asked.resolve();
      await answer.promise;
      await route.fulfill(signedOut);
    });
    await late.route('**/api/sso/kysignon/login*', route => route.fulfill({ status: 503, json: {} }));
    await late.goto('/', { waitUntil: 'commit' });
    await asked.promise;
    expect(await keptKeys(page, again)).toBe(1);
    answer.resolve();
    await expect(late.getByRole('heading', { name: "Couldn't sign in" })).toBeVisible();
    expect(await keptKeys(late)).toBe(again ? 1 : 0);
    expect(await epochOf(late)).toBe(again ? 0 : 1);
    expect(await late.evaluate(() => window.epochAtDelete)).toBe(again ? undefined : '1');
    if (again) {
      await page.locator('.fc-next-button').click(); // its next read checks the epoch and the kept key
      await expect(shown(page).first()).toBeAttached();
      await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toHaveCount(0);
    } else {
      await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
      await expect(shown(page)).toHaveCount(0);
    }
  });
}

test('an unlocked tab that missed both wipe events checks the epoch before reading a collection', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  // This tab misses both notifications as a suspended tab might.
  await page.addInitScript(() => {
    Object.defineProperty(window, 'BroadcastChannel', { value: undefined });
    window.addEventListener('storage', e => e.stopImmediatePropagation(), true);
  });
  await page.goto('/');
  await expect(shown(page).first()).toBeAttached();
  await expect(page.locator('.fc-view')).toBeVisible();
  await page.evaluate(() => {
    const key = 'ky-calendar-revocation-epoch';
    localStorage.setItem(key, String(Number(localStorage.getItem(key)) + 1));
  });
  const requests = [];
  page.on('request', request => { if (/\/(changes|objects)\b/.test(request.url())) requests.push(request.url()); });
  // The next view asks for its events; the guard finds the new epoch first.
  await page.locator('.fc-next-button').click();
  await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
  expect(requests).toEqual([]);
});

for (const revoked of [false, true]) {
  test(`restoring an unlocked page checks its ${revoked ? 'revoked' : 'live'} session`, async ({ page, context }) => {
    const session = await enrolledBrowserAccount(context, page);
    await page.goto('/');
    await expect(shown(page).first()).toBeAttached();
    // Chromium's automation flags disable BFCache. Deliver its persisted lifecycle
    // events to the real page and change the session while the tab is away.
    await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true })));
    await expect(shown(page)).toHaveCount(0);
    session.revoked = revoked;
    const checked = page.waitForResponse(response => new URL(response.url()).pathname === '/api/auth/session');
    await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true })));
    expect((await checked).status()).toBe(revoked ? 401 : 200);
    if (revoked) {
      await expect(page.getByRole('button', { name: 'Unlock with Krotri Account' })).toBeVisible();
      await expect(shown(page)).toHaveCount(0);
    } else {
      await expect(shown(page).first()).toBeAttached();
      await expectSafetyNumber(page, session.safetyNumber);
    }
  });
}

test('a key replaced at KyIdentity: a browser with the old one stores it again, and a fresh browser opens the calendar', async ({ browser }) => {
  test.setTimeout(120_000);
  const open = async () => {
    const context = await browser.newContext(test.info().project.use);
    context.setDefaultTimeout(15_000);
    return { context, page: await context.newPage() };
  };
  const [old, other, fresh] = [await open(), await open(), await open()];
  const account = await enrolledBrowserAccount(old.context, old.page);
  old.server = account.browser;
  other.server = await account.join(other.context, other.page, { withKey: true });
  fresh.server = await account.join(fresh.context, fresh.page);
  const stores = () => account.writes.filter(w => w.path.endsWith('/accounts/me/keyring'));
  const offer = ({ page }) => page.getByRole('group', { name: 'Encryption key' });
  const store = who => offer(who).getByRole('button', { name: 'Store my key again' }).click();
  const isOpen = ({ page }) => expect(shown(page).first()).toBeAttached();
  const newKey = async ({ page }) => {
    await page.goto('/#/settings/account');
    await page.getByRole('button', { name: 'Get my new key' }).click();
  };
  account.newKey();

  // Nothing here opens the calendar, and nothing is offered that couldn't work.
  await fresh.page.goto('/');
  await fresh.page.getByRole('button', { name: 'Unlock with' }).click();
  await expect(fresh.page.getByRole('heading', { name: 'Your calendar can’t be opened here' })).toBeVisible();
  await expect(offer(fresh)).toHaveCount(0);

  // Two browsers still have the old key. The new one opens nothing yet, so both keep the old one through the sign-in.
  for (const who of [old, other]) {
    await who.page.goto('/');
    await isOpen(who);
    await expect(offer(who)).toHaveCount(0);
    await newKey(who);
    await expect(offer(who)).toBeVisible();
    await isOpen(who);
  }

  // A failed answer loses nothing: the offer stays, and the calendar still opens here after a reload.
  old.server.outage = true;
  await store(old);
  await expect(offer(old).getByRole('alert')).toContainText('This browser still has it.');
  expect(stores()).toHaveLength(1);
  await old.page.reload();
  await isOpen(old);
  await expect(offer(old)).toHaveCount(0);
  await newKey(old);
  await expect(offer(old)).toBeVisible();

  // The sign-in is too long ago: it is confirmed again, and the page that comes back stores the key by itself.
  old.server.confirmed = false;
  await store(old);
  await expect(old.page.getByRole('status').filter({ hasText: 'Your key is stored.' })).toBeVisible();
  expect(stores()).toHaveLength(3);
  for (const { headers } of stores()) expect(headers['x-ky-device-proof']).toBeTruthy();

  // The other browser finds the key already stored, and sends nothing.
  await store(other);
  await expect(other.page.getByRole('status').filter({ hasText: 'Your key is stored.' })).toBeVisible();
  expect(stores()).toHaveLength(3);

  // All three open with the new key alone, the fresh browser too.
  await fresh.page.getByRole('button', { name: 'Sign in again' }).click();
  for (const who of [fresh, old, other]) {
    await isOpen(who);
    await expectSafetyNumber(who.page, account.safetyNumber);
    await who.page.goto('about:blank');
    await who.page.goto('/');
    await isOpen(who);
    await expect(offer(who)).toHaveCount(0);
    await who.context.close();
  }
});

/** Anna, Ben and Cleo, each in a browser of their own. */
async function three(browser, more = {}) {
  const town = Object.assign(newTown(), more);
  const open = async name => {
    const context = await browser.newContext(test.info().project.use);
    context.setDefaultTimeout(15_000); // a step that can't go on says where, not only that the test took too long
    const page = await context.newPage();
    const store = await enrolledBrowserAccount(context, page, { as: person(name), town });
    const again = async () => { await page.goto('/'); await expect(page.locator('.fc-view-harness')).toBeVisible(); };
    return { page, store, again, dialog: page.getByRole('dialog'), close: () => context.close() };
  };
  return { town, anna: await open('anna'), ben: await open('ben'), cleo: await open('cleo') };
}

test('after a change of address nothing new is shared or accepted, both sides are told why, and access can still end', async ({ browser }) => {
  test.setTimeout(90_000);
  const { anna, ben } = await three(browser, { sharing: true });
  const phone = test.info().project.use.viewport.width <= 720;
  const again = async (who) => { await who.again(); if (phone) await who.page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click(); };
  const share = async (name) => {
    await anna.dialog.getByLabel("Member's email").fill(name + '@example.test');
    await anna.dialog.getByRole('button', { name: 'Share', exact: true }).click();
  };
  await again(anna);
  await anna.page.getByRole('button', { name: 'Add a calendar' }).click();
  await anna.page.getByRole('menuitem', { name: 'New calendar' }).click();
  await anna.page.getByLabel('Name', { exact: true }).fill('Private choir');
  await anna.page.getByRole('button', { name: 'Add calendar' }).click();
  await anna.page.getByRole('button', { name: 'Share Private choir' }).click();
  await share('ben');
  await expect(anna.dialog.locator('.safety-number')).toHaveText(ben.store.safetyNumber);

  // Ben hasn't accepted yet when the server knows Anna by another address: Ben is told why it stays closed.
  anna.store.move('anna.new@example.test');
  await again(ben);
  await expect(ben.page.getByText("its owner set up Calendar with an address that isn't theirs now")).toBeVisible();
  await expect(ben.page.getByRole('button', { name: 'Review and open' })).toHaveCount(0);
  // Anna is told instead of "Shared", and nothing leaves her browser.
  anna.store.writes.length = 0;
  await share('cleo');
  await expect(anna.dialog.getByRole('alert')).toContainText('Your address changed after your calendar was set up');
  await expect(anna.dialog.getByLabel('Access for cleo@example.test')).toHaveCount(0);
  expect(anna.store.writes).toEqual([]);

  // With Ben's address changed instead, Ben can't accept, and the dialog says why.
  anna.store.move('anna@example.test');
  ben.store.move('ben.new@example.test');
  await again(ben);
  await ben.page.getByRole('button', { name: 'Review and open' }).click();
  await ben.dialog.getByRole('button', { name: 'Open calendar' }).click();
  await expect(ben.dialog.getByRole('alert')).toContainText('Your address changed after your calendar was set up');
  expect(ben.store.writes).toEqual([]);

  // Whatever changed, Anna can stop sharing.
  anna.store.move('anna.new@example.test');
  anna.page.on('dialog', d => d.accept());
  await anna.dialog.getByRole('button', { name: 'Stop sharing with ben@example.test' }).click();
  const choir = [...anna.store.collections.values()].at(-1);
  await expect.poll(() => [choir.members.size, choir.rotate]).toEqual([0, false]);
});

test('a calendar is shared, edited by the other person and taken back; who stays keeps it', async ({ browser }) => {
  test.setTimeout(120_000);
  const { town, anna, ben, cleo } = await three(browser, { sharing: true });
  const phone = test.info().project.use.viewport.width <= 720;
  const event = ({ page }, title) => page.locator('.fc-event, .fc-list-event', { hasText: title });
  const row = ({ page }, name) => page.locator('.kc-sidebar li', { hasText: name });
  // On phones the list lies over the page: open for its rows, closed for the page under it.
  const sidebar = async ({ page }, open = true) => {
    if (phone && await page.locator('.ky-sidebar .kc-picker').evaluate(d => d.open) !== open) await page.locator('.ky-sidebar summary', { hasText: 'Calendars' }).click();
  };
  const openEvent = async (who, title) => { await sidebar(who, false); await event(who, title).first().click(); };
  const again = async (who) => { await who.again(); await sidebar(who); };
  const shot = async ({ page }, name) => { if (process.env.KY_SHOTS) await page.screenshot({ path: `${process.env.KY_SHOTS}/shared-${name}-${test.info().project.name}.png` }); };
  const sent = ({ store }) => store.writes.splice(0).map(w => { expectSealed(w, w.path.includes('/objects/') ? 'object' : 'other'); expectSigned([w]); return new URL(w.path, 'http://x').pathname.split('/').at(-1); });
  const add = async (who, calendar, title) => {
    const { page, dialog } = who;
    await sidebar(who, false);
    await page.getByRole('button', { name: 'New event' }).click();
    await dialog.getByLabel('Calendar', { exact: true }).selectOption({ label: calendar });
    await dialog.getByLabel('Title', { exact: true }).fill(title);
    await dialog.getByRole('button', { name: 'Save', exact: true }).click();
    await expect(dialog).toHaveCount(0);
    await sidebar(who);
  };

  await again(anna);
  await anna.page.getByRole('button', { name: 'Add a calendar' }).click();
  await anna.page.getByRole('menuitem', { name: 'New calendar' }).click();
  await anna.page.getByLabel('Name', { exact: true }).fill('Private choir');
  await anna.page.getByRole('button', { name: 'Add calendar' }).click();
  await expect(row(anna, 'Private choir')).toBeVisible();
  await add(anna, 'Private choir', 'Private rehearsal');
  const id = [...anna.store.collections.keys()].at(-1), choir = anna.store.collections.get(id);
  const given = () => (choir.wraps ?? []).map(w => w.user_id + ' ' + w.version);
  sent(anna);

  // Anna shares it: Ben may edit, Cleo may view.
  await anna.page.getByRole('button', { name: 'Share Private choir' }).click();
  const access = (name) => anna.dialog.getByLabel(`Access for ${name}@example.test`);
  for (const [name, role, number] of [['ben', 'editor', ben.store.safetyNumber], ['cleo', 'reader', cleo.store.safetyNumber]]) {
    await anna.dialog.getByLabel("Member's email").fill(name + '@example.test');
    await anna.dialog.locator('form select').selectOption(role);
    await anna.dialog.getByRole('button', { name: 'Share', exact: true }).click();
    await expect(anna.dialog.locator('.safety-number')).toHaveText(number);
    await expect(access(name)).toHaveValue(role);
  }
  await shot(anna, 'with');
  expect(given()).toEqual(['ben 1', 'cleo 1']);
  expect(sent(anna)).toEqual(['pins', 'grant', 'calendar', 'pins', 'grant', 'calendar']);

  // Both see it once they accept Anna. Ben edits; Cleo can't.
  for (const who of [ben, cleo]) {
    await again(who);
    await expect(who.page.getByText('anna@example.test shared this with you.')).toBeVisible();
    await expect(event(who, 'Private rehearsal')).toHaveCount(0);
    await who.page.getByRole('button', { name: 'Review and open' }).click();
    await expect(who.dialog.getByText(anna.store.safetyNumber)).toBeVisible();
    await who.dialog.getByRole('button', { name: 'Open calendar' }).click();
    await expect(row(who, 'Private choir')).toBeVisible();
    await expect(event(who, 'Private rehearsal').first()).toBeVisible();
  }
  await openEvent(ben, 'Private rehearsal');
  await ben.dialog.getByLabel('Title', { exact: true }).fill('Private rehearsal at eight');
  await ben.dialog.getByRole('button', { name: 'Save', exact: true }).click();
  await expect(ben.dialog).toHaveCount(0);
  await again(cleo);
  await openEvent(cleo, 'Private rehearsal at eight');
  await expect(cleo.dialog.getByText('Private rehearsal at eight')).toBeVisible();
  await expect(cleo.dialog.getByRole('button', { name: /^(Save|Delete)$/ })).toHaveCount(0);
  await again(anna);
  await expect(event(anna, 'Private rehearsal at eight').first()).toBeVisible();

  // Less access is one signed record, and no new key.
  await anna.page.getByRole('button', { name: 'Share Private choir' }).click();
  await access('ben').selectOption('reader');
  await expect.poll(() => choir.members.get('ben')).toBe('reader');
  await expect(access('ben')).toHaveValue('reader');
  await expect(access('ben')).toBeEnabled();
  expect(sent(anna)).toEqual(['grant']);
  expect(given()).toHaveLength(2);
  // A server that answers with the records from before is refused, after a reload too.
  const lowered = choir.grants.pop();
  await again(anna);
  await expect(anna.page.getByRole('button', { name: 'Share Private choir' })).toHaveCount(0);
  await expect(event(anna, 'Private rehearsal')).toHaveCount(0);
  choir.grants.push(lowered);

  // Anna stops sharing with Ben. The new key's record isn't stored at first: Ben is out already, and the
  // calendar gets its key by itself.
  await again(anna);
  await anna.page.getByRole('button', { name: 'Share Private choir' }).click();
  anna.store.breaks = 'calendar';
  anna.page.on('dialog', d => d.accept());
  await anna.dialog.getByRole('button', { name: 'Stop sharing with ben@example.test' }).click();
  await expect.poll(() => choir.rotate).toBe(false);
  expect(given().sort()).toEqual(['anna 2', 'ben 1', 'cleo 1', 'cleo 2']);
  expect(sent(anna)).toEqual(['grant', 'calendar', 'calendar']);

  // The owner still opens it, adds to it and renames it. The confirmed name went with the record that
  // wasn't stored, and a name under the old key could be Ben's, so none is shown until then. The page
  // that still knows it offers it; one loaded anew asks her for it, and nobody else.
  await expect(row(anna, 'Private choir').getByRole('button', { name: 'Keep this name' })).toBeVisible();
  await again(cleo);
  await expect(row(cleo, 'Shared calendar')).toBeVisible();
  await expect(cleo.page.getByRole('button', { name: /^(Keep this name|Save name|Edit Shared calendar)$/ })).toHaveCount(0);
  await again(anna);
  await expect(event(anna, 'Private rehearsal at eight').first()).toBeVisible();
  const named = choir.metadata;
  await shot(anna, 'stopped');
  await row(anna, 'Unnamed calendar').getByRole('textbox', { name: 'Name', exact: true }).fill('Private band');
  await row(anna, 'Unnamed calendar').getByRole('button', { name: 'Save name' }).click();
  await expect(row(anna, 'Private band')).toBeVisible();
  expect(choir.metadata).not.toBe(named);
  await add(anna, 'Private band', 'Private concert');
  await expect(event(anna, 'Private concert').first()).toBeVisible();
  sent(anna);

  // Cleo stays and follows. Ben has nothing of it, even from a server that goes on serving it all.
  await again(cleo);
  await expect(row(cleo, 'Private band')).toBeVisible();
  await expect(event(cleo, 'Private concert').first()).toBeVisible();
  await again(ben);
  await expect(row(ben, 'Private')).toHaveCount(0);
  await expect(event(ben, 'Private')).toHaveCount(0);
  town.leaks = true;
  const served = ben.page.waitForResponse(r => r.url().includes(`/calendars/${id}/chains/grant`));
  await again(ben);
  await served;
  await shot(ben, 'out');
  await expect(ben.page.getByText(/Private (band|concert)/)).toHaveCount(0);
  await expect(event(ben, 'Private')).toHaveCount(0);

  // A stop that isn't interrupted keeps the calendar's name, and nobody but Anna gets the third key.
  await again(anna);
  await anna.page.getByRole('button', { name: 'Share Private band' }).click();
  await anna.dialog.getByRole('button', { name: 'Stop sharing with cleo@example.test' }).click();
  await expect.poll(() => given().at(-1)).toBe('anna 3');
  expect(given()).toHaveLength(5);
  expect(sent(anna)).toEqual(['grant', 'calendar']);
  await again(anna);
  await expect(row(anna, 'Private band')).toBeVisible();
  await expect(event(anna, 'Private concert').first()).toBeVisible();
  for (const who of [anna, ben, cleo]) await who.close();
});

test.describe('events with guests', () => {
  test.setTimeout(120_000);
  const shown = (page, title) => page.locator('.fc-event, .fc-list-event', { hasText: title }).first();
  const row = (page, address) => page.getByRole('dialog').getByRole('listitem').filter({ hasText: address });
  const shot = async (page, name) => {
    if (process.env.KY_SHOTS) await page.screenshot({ path: `${process.env.KY_SHOTS}/guests-${name}-${test.info().project.name}.png` });
  };

  /** An event in this hour, so it is in the opening week in every zone. */
  async function draft({ page, dialog }, title, ...guests) {
    await page.getByRole('button', { name: 'New event' }).click();
    await dialog.getByLabel('Title', { exact: true }).fill(title);
    await dialog.getByLabel(/^Description/).fill('Private notes');
    for (const g of guests) {
      await dialog.getByLabel(/^People/).fill(g);
      await dialog.getByLabel(/^People/).press('Enter');
      await expect(row(page, g)).toBeVisible();
    }
  }
  /** The dialog is gone and the calendar has loaded what was saved. Opened sooner, an event is still the one from before. */
  const closed = async ({ page, dialog }) => {
    await expect(dialog).toHaveCount(0);
    await expect(page.getByText('Loading events…')).toHaveCount(0);
  };
  /** Opens the event once the calendar shows what its inbox pass filed. */
  const openOnce = ({ page, dialog }, title, address, text) => expect(async () => {
    if (await dialog.count()) await page.keyboard.press('Escape');
    await shown(page, title).click();
    await expect(row(page, address).getByText(text, { exact: true })).toBeVisible({ timeout: 500 });
  }).toPass({ timeout: 15_000 });
  const sealed = town => { for (const p of town.people.values()) for (const m of p.inbox) expect(JSON.stringify(m)).not.toContain('Private'); };

  test('are invited, answer, hear of changes and are told when it is off', async ({ browser }) => {
    const { town, anna, ben, cleo } = await three(browser);
    await anna.again();
    await draft(anna, 'Private lunch', 'ben@example.test', 'cleo@example.test');
    await anna.dialog.getByLabel(/^People/).fill('nobody@example.test');
    await anna.dialog.getByRole('button', { name: 'Add' }).click();
    await expect(anna.dialog.getByRole('alert')).toContainText("isn't available yet");
    await shot(anna.page, 'people');
    // An address left in the field was meant for somebody: nothing is saved past it.
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await expect(anna.dialog.getByRole('alert').filter({ hasText: 'under People first' })).toBeVisible();
    await anna.dialog.getByLabel(/^People/).fill('');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await expect(anna.dialog.getByRole('heading', { name: 'Tell 2 people?' })).toBeFocused();
    await shot(anna.page, 'tell');
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await expect(shown(anna.page, 'Private lunch')).toBeVisible();
    sealed(town);

    // Ben sees who it is from, compares, and says yes. Cleo says maybe.
    await ben.again();
    await ben.page.getByRole('button', { name: /^Invitations/ }).click();
    await expect(ben.dialog.getByRole('heading', { name: 'Private lunch' })).toBeVisible();
    await expect(ben.dialog).toContainText('From anna@example.test');
    await shot(ben.page, 'invitation');
    await ben.dialog.getByText('Not confirmed yet.').click();
    await expect(ben.dialog.locator('.safety-number')).toHaveText(anna.store.safetyNumber);
    await ben.dialog.getByRole('button', { name: 'The numbers match' }).click();
    await expect(ben.dialog.getByText('Confirmed', { exact: true })).toBeVisible();
    await ben.dialog.getByRole('button', { name: 'Yes', exact: true }).click();
    await expect(ben.dialog.getByText('Nothing is waiting for you.')).toBeVisible();
    await ben.page.keyboard.press('Escape');
    await expect(shown(ben.page, 'Private lunch')).toBeVisible();
    await cleo.again();
    await cleo.page.getByRole('button', { name: /^Invitations/ }).click();
    await cleo.dialog.getByRole('button', { name: 'Maybe', exact: true }).click();
    await expect(cleo.dialog.getByText('Nothing is waiting for you.')).toBeVisible();
    await cleo.page.keyboard.press('Escape');
    sealed(town);

    // Anna's browser was closed meanwhile. It files the answers by itself, moves the event, and leaves Cleo out.
    await anna.again();
    await expect.poll(() => anna.store.inbox.length).toBe(0);
    await openOnce(anna, 'Private lunch', 'ben@example.test', 'Yes');
    await expect(row(anna.page, 'cleo@example.test')).toContainText('Maybe');
    await expect(row(anna.page, 'cleo@example.test')).toContainText('Delivered to Calendar');
    await shot(anna.page, 'answers');
    await anna.dialog.getByLabel('Location').fill('Private room');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await anna.dialog.getByRole('checkbox', { name: 'cleo@example.test' }).uncheck();
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await closed(anna);
    await shown(anna.page, 'Private lunch').click();
    await expect(anna.dialog.getByRole('note')).toContainText('Not sent to these guests yet: cleo@example.test');
    await expect(row(anna.page, 'ben@example.test')).toContainText('Said Yes, before the time or place changed');
    await anna.dialog.getByRole('button', { name: 'Send again' }).click();
    await expect(anna.dialog).toHaveCount(0);

    // The new place arrives by itself at Ben's, who is asked again; then he can't come after all.
    await ben.again();
    await ben.page.getByRole('button', { name: /^Invitations/ }).click();
    await expect(ben.dialog).toContainText('Private room');
    await ben.dialog.getByRole('button', { name: 'Open' }).click();
    await expect(ben.dialog).toContainText('Organized by anna@example.test');
    await shot(ben.page, 'details');
    await ben.dialog.getByRole('button', { name: 'No', exact: true }).click();
    await expect(ben.dialog).toHaveCount(0);
    await expect(shown(ben.page, 'Declined: Private lunch')).toBeVisible();

    // Anna takes Ben off the list, then calls it off for everybody.
    await anna.again();
    await expect.poll(() => anna.store.inbox.length).toBe(0);
    await openOnce(anna, 'Private lunch', 'ben@example.test', 'No. Said Yes before');
    await anna.dialog.getByRole('button', { name: 'Remove ben@example.test' }).click();
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await expect(row(anna.page, 'ben@example.test')).toContainText('no longer invited');
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await closed(anna);
    await shown(anna.page, 'Private lunch').click();
    await anna.dialog.getByRole('button', { name: 'Cancel event…' }).click();
    await expect(anna.dialog.getByRole('heading', { name: 'Cancel this event and tell 1 person?' })).toBeVisible();
    await anna.dialog.getByRole('button', { name: 'Cancel event' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await expect(shown(anna.page, 'Cancelled: Private lunch')).toBeVisible();
    await cleo.again();
    await expect(shown(cleo.page, 'Cancelled: Private lunch')).toBeVisible();
    await ben.again();
    await expect(shown(ben.page, 'Cancelled: Private lunch')).toBeVisible();
    await shown(ben.page, 'Cancelled: Private lunch').click();
    await ben.dialog.getByRole('button', { name: 'Remove from calendar' }).click();
    await ben.dialog.getByRole('button', { name: 'Remove', exact: true }).click();
    await expect(ben.dialog).toHaveCount(0);
    await expect(ben.page.locator('.fc-event, .fc-list-event', { hasText: 'Private lunch' })).toHaveCount(0);

    // The cancelled one starts a new one with the same guests, and then leaves the calendar.
    await shown(anna.page, 'Cancelled: Private lunch').click();
    await anna.dialog.getByRole('button', { name: 'Copy as new event' }).click();
    await expect(anna.dialog.getByLabel('Title', { exact: true })).toHaveValue('Private lunch');
    await expect(row(anna.page, 'cleo@example.test')).toBeVisible();
    await anna.page.keyboard.press('Escape');
    await shown(anna.page, 'Cancelled: Private lunch').click();
    await anna.dialog.getByRole('button', { name: 'Remove from calendar' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await expect(anna.page.locator('.fc-event, .fc-list-event', { hasText: 'Private lunch' })).toHaveCount(0);
    sealed(town);
    for (const p of [anna, ben, cleo]) {
      expectSigned(p.store.writes);
      for (const w of p.store.writes) expect(w.body ?? '').not.toContain('Private');
      await p.close();
    }
  });

  test('are invited to a repeating event, and answer for all its dates or for one', async ({ browser }) => {
    const { town, anna, ben, cleo } = await three(browser);
    await cleo.close();
    const all = (page, title) => page.locator('.fc-event, .fc-list-event', { hasText: title });
    const later = page => page.locator('.fc-next-button').click();
    await anna.again();
    await draft(anna, 'Private standup');
    await anna.dialog.getByLabel('Repeat', { exact: true }).selectOption('daily');
    await anna.dialog.getByLabel(/^People/).fill('ben@example.test');
    await anna.dialog.getByLabel(/^People/).press('Enter');
    await expect(row(anna.page, 'ben@example.test')).toBeVisible();
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await expect(anna.dialog).toContainText('Everybody answers for all dates and can answer differently for single ones.');
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await expect(anna.dialog).toHaveCount(0);

    await ben.again();
    await ben.page.getByRole('button', { name: /^Invitations/ }).click();
    await expect(ben.dialog).toContainText('Repeats every day, without an end');
    await shot(ben.page, 'series-invitation');
    await ben.dialog.getByRole('button', { name: 'Yes', exact: true }).click();
    await expect(ben.dialog.getByText('Nothing is waiting for you.')).toBeVisible();
    await ben.page.keyboard.press('Escape');
    await expect(shown(ben.page, 'Private standup')).toBeVisible();
    await later(ben.page); // it goes on after the days first shown
    await expect.poll(() => all(ben.page, 'Private standup').count()).toBeGreaterThan(0);

    // Anna moves one later date to another place: Ben is asked about that date alone, and can't come to it.
    await anna.again();
    await expect.poll(() => anna.store.inbox.length).toBe(0);
    await later(anna.page);
    await openOnce(anna, 'Private standup', 'ben@example.test', 'Yes');
    const dates = await all(anna.page, 'Private standup').count();
    await anna.dialog.getByRole('radio', { name: 'This event' }).check();
    await anna.dialog.getByLabel(/^Location/).fill('Private garden');
    await shot(anna.page, 'one-date');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await expect(anna.dialog).toContainText('Only this date changes.');
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await ben.again();
    await later(ben.page);
    await ben.page.getByRole('button', { name: /^Invitations/ }).click();
    await expect(ben.dialog).toContainText('Private garden');
    await expect(ben.dialog).toContainText('This date of a repeating event was changed after you answered.');
    await shot(ben.page, 'one-date-invitation');
    await ben.dialog.getByRole('button', { name: 'No', exact: true }).click();
    await expect(ben.dialog.getByText('Nothing is waiting for you.')).toBeVisible();
    await ben.page.keyboard.press('Escape');
    await expect(all(ben.page, 'Declined: Private standup')).toHaveCount(1);
    await expect(all(ben.page, 'Private standup')).toHaveCount(dates);

    // She hears it, calls that date off, and the others stay with everybody's answers.
    await anna.again();
    await expect.poll(() => anna.store.inbox.length).toBe(0);
    await later(anna.page);
    await openOnce(anna, 'Private standup', 'ben@example.test', 'No');
    await shot(anna.page, 'one-date-answers');
    await anna.dialog.getByRole('button', { name: 'Cancel this date…' }).click();
    await expect(anna.dialog.getByRole('heading', { name: 'Cancel this date and tell 1 person?' })).toBeVisible();
    await anna.dialog.getByRole('button', { name: 'Cancel this date' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await expect(all(anna.page, 'Private standup')).toHaveCount(dates - 1);
    await ben.again();
    await later(ben.page);
    await expect(all(ben.page, 'Private standup')).toHaveCount(dates - 1);
    await expect(all(ben.page, 'Declined:')).toHaveCount(0);

    // What she changes for all events holds for every date, and Ben is asked again.
    await openOnce(anna, 'Private standup', 'ben@example.test', 'Yes');
    await anna.dialog.getByRole('radio', { name: 'All events' }).check();
    await expect(anna.dialog.getByRole('note').first()).toContainText('This changes all dates of the event');
    await shot(anna.page, 'series');
    await anna.dialog.getByLabel('Repeat', { exact: true }).selectOption('monthly');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await ben.again();
    await ben.page.getByRole('button', { name: /^Invitations/ }).click();
    await expect(ben.dialog).toContainText('Repeats every month, without an end');
    await ben.dialog.getByRole('button', { name: 'Open' }).click();
    await shot(ben.page, 'series-details');
    await ben.dialog.getByRole('group', { name: 'Your answer for all dates' }).getByRole('button', { name: 'No', exact: true }).click();
    await expect(ben.dialog).toHaveCount(0);
    await expect(shown(ben.page, 'Declined: Private standup')).toBeVisible();

    await anna.again();
    await expect.poll(() => anna.store.inbox.length).toBe(0);
    await openOnce(anna, 'Private standup', 'ben@example.test', 'No. Said Yes before');
    await anna.dialog.getByRole('radio', { name: 'All events' }).check();
    await anna.dialog.getByRole('button', { name: 'Cancel event…' }).click();
    await expect(anna.dialog).toContainText('All dates of this repeating event are cancelled.');
    await anna.dialog.getByRole('button', { name: 'Cancel event' }).click();
    await expect(shown(anna.page, 'Cancelled: Private standup')).toBeVisible();
    await ben.again();
    await expect(shown(ben.page, 'Cancelled: Private standup')).toBeVisible();
    sealed(town);
    for (const p of [anna, ben]) {
      expectSigned(p.store.writes);
      await p.close();
    }
  });

  test('hear again of what could not be delivered, and changes wait for an open switch', async ({ browser }) => {
    const { town, anna, ben, cleo } = await three(browser);
    town.expire = true;
    await anna.again();
    await draft(anna, 'Private talk', 'ben@example.test');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await closed(anna);
    town.expire = false;
    await shown(anna.page, 'Private talk').click();
    await expect(row(anna.page, 'ben@example.test')).toContainText("couldn't be delivered within a day");
    await anna.dialog.getByRole('button', { name: 'Send again' }).click();
    await expect(anna.dialog).toHaveCount(0);
    expect(ben.store.inbox).toHaveLength(1);

    // With the switch off nobody new is offered, and what exists can still be called off.
    town.invitations = false;
    await anna.page.route('**/api/settings', route => route.fulfill({ json: { sso_required: true, keyring_issuer: 'https://id.calendar.test' } }));
    await anna.again();
    await anna.page.getByRole('button', { name: 'New event' }).click();
    await expect(anna.dialog.getByLabel('Title', { exact: true })).toBeVisible();
    await expect(anna.dialog.getByLabel(/^People/)).toHaveCount(0);
    await anna.page.keyboard.press('Escape');
    await shown(anna.page, 'Private talk').click();
    await anna.dialog.getByRole('button', { name: 'Cancel event…' }).click();
    await anna.dialog.getByRole('button', { name: 'Cancel event' }).click();
    await expect(shown(anna.page, 'Cancelled: Private talk')).toBeVisible();
    for (const p of [anna, ben, cleo]) await p.close();
  });

  test('are invited from two pages at once, and whoever has left holds up nobody', async ({ browser }) => {
    const { town, anna, ben, cleo } = await three(browser);
    const save = async page => {
      await page.getByRole('dialog').getByRole('button', { name: 'Save…' }).click();
      await page.getByRole('dialog').getByRole('button', { name: 'Save and send' }).click();
    };
    // Both pages meet somebody new. The first one's record waits on its way until the second one's is saved.
    const second = await anna.page.context().newPage();
    const other = { page: second, dialog: second.getByRole('dialog') };
    await anna.again();
    await second.goto('/');
    await expect(second.locator('.fc-view-harness')).toBeVisible();
    let arrived, go, posts = 0;
    const waiting = new Promise(done => { arrived = done; }), saved = new Promise(done => { go = done; });
    await anna.page.route('**/accounts/me/chains/pins', async route => {
      if (route.request().method() === 'POST' && ++posts === 1) { arrived(); await saved; }
      await route.fallback();
    });
    town.expire = true;
    await draft(anna, 'Private one', 'ben@example.test', 'cleo@example.test');
    await save(anna.page);
    await waiting;
    await draft(other, 'Private two', 'cleo@example.test');
    await other.dialog.getByRole('checkbox', { name: 'All day' }).check(); // out of the way of the first one
    await save(second);
    await expect(other.dialog).toHaveCount(0);
    go();
    await closed(anna);
    expect(posts).toBe(2);
    await second.close();
    town.expire = false;

    // Cleo has left. Ben gets the event all the same, and hears that it is off.
    town.people.delete('cleo@example.test');
    await shown(anna.page, 'Private one').click();
    await anna.dialog.getByRole('button', { name: 'Send again to cleo@example.test' }).click();
    await expect(anna.dialog.getByRole('alert')).toContainText('Nobody in your organization uses cleo@example.test any more.');
    await shot(anna.page, 'left');
    await anna.dialog.getByRole('button', { name: 'Send again to ben@example.test' }).click();
    await closed(anna);
    expect(ben.store.inbox).toHaveLength(1);
    await shown(anna.page, 'Private one').click();
    await anna.dialog.getByRole('button', { name: 'Cancel event…' }).click();
    for (const name of ['ben', 'cleo']) await anna.dialog.getByRole('checkbox', { name: name + '@example.test' }).uncheck();
    await anna.dialog.getByRole('button', { name: 'Cancel event' }).click();
    await closed(anna);
    await shown(anna.page, 'Cancelled: Private one').click();
    await anna.dialog.getByRole('button', { name: 'Send again to ben@example.test' }).click();
    await expect(anna.dialog).toHaveCount(0);
    expect(ben.store.inbox).toHaveLength(2);
    for (const p of [anna, ben, cleo]) await p.close();
  });

  test('by mail are shown their mail first, and nothing goes without a key of Krotri Mail', async ({ browser }) => {
    const { anna, ben, cleo } = await three(browser, { outside: new Map([['pat@other-plan.example', 'krotri']]) });
    await anna.again();
    await draft(anna, 'Private lunch', 'ben@example.test', 'dora@partner.example');
    await expect(row(anna.page, 'dora@partner.example')).toContainText('Outside, ordinary mail');
    await expect(row(anna.page, 'ben@example.test')).not.toContainText('Outside');
    await anna.dialog.getByLabel(/^People/).fill('pat@other-plan.example');
    await anna.dialog.getByRole('button', { name: 'Add' }).click();
    await expect(anna.dialog.getByRole('alert')).toContainText('pat@other-plan.example');
    await shot(anna.page, 'outside-people');
    await anna.dialog.getByLabel(/^People/).fill('');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await shot(anna.page, 'outside-tell');
    await anna.dialog.getByRole('button', { name: 'Look at the mail' }).click();
    const mail = anna.dialog.getByRole('region', { name: 'Mail to dora@partner.example' });
    await expect(mail).toContainText('Private lunch');
    await expect(mail).not.toContainText('ben@example.test'); // she isn't told who else comes
    await expect(anna.dialog.getByRole('heading', { name: 'This mail will be sent' })).toBeFocused();
    await shot(anna.page, 'outside-mail');
    // This build holds no key of Krotri Mail: it says so, sends nothing to anybody, and keeps what was typed.
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await expect(anna.dialog.getByRole('alert')).toContainText('mail');
    await shot(anna.page, 'outside-off');
    expect(ben.store.inbox).toHaveLength(0);
    expect(anna.store.writes.filter(w => w.path.endsWith('/guests'))).toHaveLength(0);
    for (const p of [anna, ben, cleo]) await p.close();
  });

  test('can remove the event of an organizer who has left', async ({ browser }) => {
    const { town, anna, ben, cleo } = await three(browser);
    await anna.again();
    await draft(anna, 'Private walk', 'ben@example.test');
    await anna.dialog.getByRole('button', { name: 'Save…' }).click();
    await anna.dialog.getByRole('button', { name: 'Save and send' }).click();
    await expect(anna.dialog).toHaveCount(0);
    await ben.again();
    await ben.page.getByRole('button', { name: /^Invitations/ }).click();
    await ben.dialog.getByRole('button', { name: 'Maybe', exact: true }).click();
    await expect(ben.dialog.getByText('Nothing is waiting for you.')).toBeVisible();
    town.people.delete('anna@example.test');
    await ben.again();
    await shown(ben.page, 'Private walk').click();
    await ben.dialog.getByRole('button', { name: 'Remove from calendar' }).click();
    await expect(ben.dialog.getByRole('button', { name: 'Keep it' })).toBeFocused();
    await ben.dialog.getByRole('button', { name: 'Remove', exact: true }).click();
    await expect(ben.dialog.getByRole('alert')).toContainText('Nobody in your organization uses anna@example.test any more.');
    await shot(ben.page, 'organizer-left');
    await ben.dialog.getByRole('button', { name: 'Remove without telling them' }).click();
    await expect(ben.dialog).toHaveCount(0);
    await expect(ben.page.locator('.fc-event, .fc-list-event', { hasText: 'Private walk' })).toHaveCount(0);
    for (const p of [anna, ben, cleo]) await p.close();
  });
});
