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


for (const reason of ['sign-out', 'revoked session']) {
  test(`two unlocked tabs discard their calendar on ${reason}`, async ({ page, context }) => {
    const session = await enrolledBrowserAccount(context, page);
    const other = await context.newPage();
    for (const tab of [page, other]) {
      await tab.goto('/');
      await expect(tab.getByRole('listitem')).toHaveText(['Calendar (default)', 'Tasks']);
      await tab.getByText('My safety number').click();
      await expect(tab.locator('details p')).toHaveText(session.safetyNumber);
    }
    await other.route('**/api/**', route => route.abort());
    if (reason === 'sign-out') {
      await page.getByRole('button', { name: 'Sign out' }).click();
    } else {
      session.revoked = true;
      await page.bringToFront();
      await page.evaluate(() => window.dispatchEvent(new Event('focus')));
      await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
    }
    await expect(other.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
    await expect(other.getByRole('listitem')).toHaveCount(0);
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

for (const [collection, kind] of [['Calendar', 'event'], ['Tasks', 'task']]) {
  test(`personal ${kind} stays sealed across save, reload and edit`, async ({ page, context }) => {
    await enrolledBrowserAccount(context, page);
    const objects = new Map();
    const id = kind === 'task' ? 'tasks' : 'personal';
    const root = '**/api/e2ee/v1/calendars/' + id;
    const title = 'Private title, with punctuation';
    const notes = 'Private notes\nSecond line';
    await page.route(root + '/objects?*', route => route.fulfill({ json: {
      names: [...objects.keys()], has_more: false,
    } }));
    await page.route(root + '/objects/*', route => {
      const request = route.request();
      const name = new URL(request.url()).pathname.split('/').pop();
      if (request.method() === 'GET') return route.fulfill({ json: objects.get(name) });
      expect(request.method()).toBe('PUT');
      const body = request.postDataJSON();
      expect(request.postData()).not.toContain('Private');
      expect(Buffer.from(body.sealed, 'base64').subarray(0, 4).toString()).toBe('KCP2');
      expect(Buffer.from(body.sealed, 'base64').includes(Buffer.from('Private'))).toBe(false);
      const old = objects.get(name);
      if (old) {
        expect(request.headers()['if-match']).toBe(old.etag);
        expect(body.expect_parts_version).toBe(old.parts_version);
      } else {
        expect(request.headers()['if-none-match']).toBe('*');
      }
      const version = (old?.parts_version ?? 0) + 1;
      objects.set(name, { ...body, name, uid: name.slice(0, -4), component: kind === 'task' ? 'VTODO' : 'VEVENT',
        etag: '"' + version + '"', parts_version: version });
      return route.fulfill({ status: old ? 200 : 201, json: {} });
    });
    await page.goto('/');
    const select = page.getByRole('button', { name: collection, exact: true });
    await select.click();
    await page.getByRole('button', { name: 'New ' + kind, exact: true }).click();
    await page.getByLabel('Title', { exact: true }).fill(title);
    await page.getByLabel('Notes').fill(notes);
    if (kind === 'event') {
      await page.getByLabel('Starts').fill('2026-12-20T10:00');
      await page.getByLabel('Ends').fill('2026-12-20T10:30');
    } else await page.getByLabel('Due date').fill('2026-12-20');
    await page.getByRole('button', { name: 'Save' }).click();
    await expect(page.getByRole('heading', { name: title })).toBeVisible();
    await page.reload();
    await select.click();
    await expect(page.getByText(notes)).toBeVisible();
    await page.getByRole('button', { name: 'Edit ' + title }).click();
    await page.getByLabel('Title', { exact: true }).fill('Private edited title');
    await page.getByRole('button', { name: 'Save' }).click();
    await expect(page.getByRole('heading', { name: 'Private edited title' })).toBeVisible();
    expect(objects.size).toBe(1);
  });
}

test('an unlocked tab that missed both wipe events checks the epoch before opening a collection', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  // This tab misses both notifications as a suspended tab might.
  await page.addInitScript(() => {
    Object.defineProperty(window, 'BroadcastChannel', { value: undefined });
    window.addEventListener('storage', e => e.stopImmediatePropagation(), true);
  });
  await page.goto('/');
  const select = page.getByRole('button', { name: 'Calendar', exact: true });
  await expect(select).toBeVisible();
  await page.evaluate(() => {
    const key = 'ky-calendar-revocation-epoch';
    localStorage.setItem(key, String(Number(localStorage.getItem(key)) + 1));
  });
  const requests = [];
  page.on('request', request => { if (request.url().includes('/objects?')) requests.push(request.url()); });
  await select.click();
  await expect(page.getByRole('heading', { name: 'Unlock Calendar' })).toBeVisible();
  expect(requests).toEqual([]);
});

test('an unlocked member creates a named collection using a session-bound device proof', async ({ page, context }) => {
  await enrolledBrowserAccount(context, page);
  const name = 'Private project milestones';
  let created;
  await page.route('**/api/e2ee/v1/calendars', async route => {
    if (route.request().method() !== 'POST') return route.fallback();
    const request = route.request();
    created = request.postDataJSON();
    expect(created.components).toEqual(['VTODO']);
    expect(created.id).toMatch(/^[a-f0-9-]{36}$/);
    expect(request.postData()).not.toContain(name);
    expect(created.sealed_metadata).toBeTruthy();
    expect(created.wrapped_seed).toBeTruthy();
    const proof = JSON.parse(Buffer.from(request.headers()['x-ky-device-proof'], 'base64url'));
    expect(proof.device_id).toBe('web-keyring');
    expect(proof.sig).toBeTruthy();
    await route.fulfill({ status: 201, json: { id: created.id } });
  });
  await page.goto('/');
  await page.getByRole('button', { name: 'New task list' }).click();
  await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByRole('button', { name: 'Create', exact: true }).click();
  await expect(page.getByRole('button', { name: 'New task list' })).toBeVisible();
  expect(created).toBeDefined();
});

for (const revoked of [false, true]) {
  test(`restoring an unlocked page checks its ${revoked ? 'revoked' : 'live'} session`, async ({ page, context }) => {
    const session = await enrolledBrowserAccount(context, page);
    const calendar = page.getByRole('button', { name: 'Calendar', exact: true });
    await page.goto('/');
    await expect(calendar).toBeVisible();
    // Chromium's automation flags disable BFCache. Deliver its persisted lifecycle
    // events to the real page and change the session while the tab is away.
    await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true })));
    await expect(calendar).toHaveCount(0);
    session.revoked = revoked;
    const checked = page.waitForResponse(response => new URL(response.url()).pathname === '/api/auth/session');
    await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true })));
    expect((await checked).status()).toBe(revoked ? 401 : 200);
    if (revoked) {
      await expect(page.getByRole('button', { name: 'Unlock with Krotri Account' })).toBeVisible();
      await expect(calendar).toHaveCount(0);
    } else {
      await expect(calendar).toBeVisible();
      await page.getByText('My safety number').click();
      await expect(page.locator('details p')).toHaveText(session.safetyNumber);
    }
  });
}
