import { test, expect } from '@playwright/test';
import { enrolledBrowserAccount } from './calendar-account-fixture.mjs';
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
      await expect(page.getByRole('note')).toContainText('Code not verified');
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
    await expect(page.getByRole('note')).toContainText('Code not verified');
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
  // Read-only until editing lands: nothing to drag, and the form shows text with no actions.
  await event.click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByRole('heading', { name: title })).toBeVisible();
  await expect(dialog.getByText('Second line')).toBeVisible();
  await expect(dialog.getByRole('button', { name: 'Save' })).toHaveCount(0);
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
