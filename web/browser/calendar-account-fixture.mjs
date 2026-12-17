// Create real signed enrollment records with the same Wasm binary the browser loads.
// The route fixtures below stand in for storage and KyIdentity's session response.
import { execFileSync } from 'node:child_process';
import { readFile, readdir } from 'node:fs/promises';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { sealEnvelope } from '../src/ky-ui/keyring.js';

const issuer = 'https://id.calendar.test';
const scope = { Org: 'tenant', Account: 'member', Subject: 'subject', Email: 'member@example.test',
  Code: 'fixture', PK: 'recipient', CalendarID: 'personal', TaskListID: 'tasks' };

let binary;
async function enrollmentBindings() {
  if (!binary) {
    const root = execFileSync('go', ['env', 'GOROOT'], { encoding: 'utf8' }).trim();
    await import(pathToFileURL(join(root, 'lib/wasm/wasm_exec.js')).href);
    const assets = new URL('../hosted/dist/assets/', import.meta.url);
    const wasm = (await readdir(assets)).filter(name => name.endsWith('.wasm'));
    if (wasm.length !== 1) throw new Error('Expected one hosted Wasm asset.');
    const go = new globalThis.Go();
    const { instance } = await WebAssembly.instantiate(await readFile(new URL(wasm[0], assets)), go.importObject);
    void go.run(instance);
    binary = globalThis.calendarWasm;
  }
  return binary;
}

// `events` are sealed into the default calendar with the same Wasm, before the fixture wipes its keys.
export async function enrolledBrowserAccount(context, setupPage, { events = [] } = {}) {
  const rawKey = crypto.getRandomValues(new Uint8Array(32));
  const key = await crypto.subtle.importKey('raw', rawKey, 'HKDF', false, ['deriveKey']);
  const wasm = await enrollmentBindings();
  // Version 2: four seeds, then the enrollment identity's fingerprint.
  const identitySeeds = crypto.getRandomValues(new Uint8Array(64));
  const fingerprint = wasm.enrollmentIdentity(identitySeeds);
  if (fingerprint.error) throw new Error(fingerprint.error);
  const payload = new Uint8Array(161);
  payload.set(crypto.getRandomValues(new Uint8Array(128)), 1);
  payload[0] = 2;
  payload.set(fingerprint, 129);
  const wrapped = await sealEnvelope(key, { app: 'kycalendar', orgId: scope.Org, userId: scope.Subject, purpose: 'slot-seed', keyVersion: 1 }, payload);
  const request = wasm.enrollmentRequest(new TextEncoder().encode(JSON.stringify(scope)), payload,
    identitySeeds, wrapped, crypto.getRandomValues(new Uint8Array(32)));
  if (request.error) throw new Error(request.error);
  const { batch } = JSON.parse(new TextDecoder().decode(request));
  // Collections as the server keeps them: create record, newest wrap, sealed name, kind.
  const collections = new Map([
    ['personal', { create: batch.calendar.create, wrap_record: batch.calendar.wrap_record, wrapped_seed: batch.calendar.wrapped_seed, metadata: batch.calendar.metadata, component: 'VEVENT' }],
    ['tasks', { create: batch.tasks.create, wrap_record: batch.tasks.wrap_record, wrapped_seed: batch.tasks.wrapped_seed, metadata: batch.tasks.metadata, component: 'VTODO' }],
  ]);

  // Seed the fixture origin once. Opens and wipes after this point use the production app.
  await setupPage.route('**/fixture-setup', route => route.fulfill({ contentType: 'text/html', body: '<title>Setup</title>' }));
  await setupPage.goto('/fixture-setup');
  const helper = await readFile(new URL('../src/ky-ui/keyring.js', import.meta.url), 'utf8');
  await setupPage.route('**/fixture-keyring.js', route => route.fulfill({ contentType: 'text/javascript', body: helper }));
  await setupPage.evaluate(async ({ bytes, scope }) => {
    const { openKeyringStore } = await import('/fixture-keyring.js');
    const kek = await crypto.subtle.importKey('raw', Uint8Array.from(bytes), 'HKDF', false, ['deriveKey']);
    await openKeyringStore('calendar').putKek({ kek, scope, key_version: 1, keyring_version: 'fixture' });
  }, { bytes: [...rawKey], scope: [issuer, scope.Org, scope.Subject, 'kycalendar'] });

  const identity = wasm.unlockAccount(new TextEncoder().encode(JSON.stringify({
    Org: scope.Org, Account: scope.Account, Bundles: [batch.bundle], Devices: [batch.device], Slots: [batch.descriptor],
    Pins: [{ record: batch.pins, sealed: batch.pins_sealed, account_key_version: 1 }],
    AccountWrap: batch.account_wrap, AccountWrapRecord: batch.account_wrap_record, InboxWrap: batch.inbox_wrap,
  })), payload);
  if (!/^\d{5}( \d{5}){5}$/.test(identity.safetyNumber) || identity.defaultCalendarID !== 'personal') throw new Error('Invalid identity safety number.');
  const json = value => new TextEncoder().encode(JSON.stringify(value));
  const first = collections.get('personal');
  const personal = json({ ID: 'personal', Chain: [first.create], WrapRecord: first.wrap_record,
    WrappedSeed: first.wrapped_seed, Metadata: first.metadata, Grants: [], Contacts: {} });
  const objects = new Map([['personal', new Map()], ['tasks', new Map()]]);
  for (const [i, event] of events.entries()) {
    const uid = 'fixture-' + i;
    const out = wasm.writePersonalItem(personal, json({ UID: uid, Component: 'VEVENT' }), json(event));
    if (out.error) throw new Error(out.error);
    objects.get('personal').set(uid + '.ics', { name: uid + '.ics', uid, component: 'VEVENT', etag: '"1"', parts_version: 1,
      skeleton: out.skeleton, sealed: Buffer.from(out.sealed).toString('base64') });
  }
  wasm.wipeAccount();
  // `objects` and `log` are the store a test reads back; `writes` lists every write request.
  const session = { revoked: false, safetyNumber: identity.safetyNumber, objects, collections, writes: [] };
  const log = [];
  const account = '/api/e2ee/v1/accounts/me';
  const responses = new Map([
    ['/api/settings', { sso_required: true, keyring_issuer: issuer }],
    ['/api/auth/me', { authenticated: true, user: { id: scope.Account, email: scope.Email, role: 'user' } }],
    ['/api/auth/session', { org_id: scope.Org, account_id: scope.Account, subject: scope.Subject, proof_binding: 'a'.repeat(64) }],
    [account + '/chains/pins', { records: [{ seq: 1, record: batch.pins, sealed: batch.pins_sealed, account_key_version: 1 }] }],
    [account + '/slots', { slots: [{ slot_id: 'keyring', kind: 'keyring', wrapped: batch.wrapped, account_wrap: batch.account_wrap,
      account_wrap_record: batch.account_wrap_record, params: Buffer.from(batch.inbox_wrap, 'base64').toString('base64url') }] }],
  ]);
  for (const [kind, record] of Object.entries({ bundle: batch.bundle, device: batch.device, slot: batch.descriptor })) {
    responses.set(account + '/chains/' + kind, { records: [{ seq: 1, record }] });
  }
  const calendars = () => ({ calendars: [...collections].map(([id, c]) => ({
    id, components: [c.component], role: 'owner', kind: 'personal', sealed_metadata: c.metadata, subscribed: c.sub !== undefined })) });
  // Outside calendars (hosted P6): the server is given only a collection ID and a link. The
  // fixture keeps the link's host and refresh time; a host named fail.example does not load.
  const subscriptions = () => [...collections].filter(([, c]) => c.sub).map(([id, c]) => ({ id, name: '', subscription: c.sub }));
  function subscription(route, request, path) {
    const method = request.method();
    session.writes.push({ method, path: request.url(), body: request.postData() ?? '' });
    if (path === '/api/calendars' && method === 'GET') return route.fulfill({ json: subscriptions() });
    const refresh = /^\/api\/calendars\/([^/]+)\/refresh$/.exec(path);
    const patch = /^\/api\/subscriptions\/([^/]+)$/.exec(path);
    const body = method === 'GET' || refresh ? {} : request.postDataJSON();
    const keys = Object.keys(body).sort().join(',');
    if ((path === '/api/subscriptions' && keys !== 'calendar_id,url') || (patch && keys !== 'url')) {
      return route.fulfill({ status: 400, json: { error: 'A hosted subscription takes only a calendar ID and a link', code: 'plaintext_refused' } });
    }
    const id = decodeURIComponent(refresh?.[1] ?? patch?.[1] ?? body.calendar_id ?? '');
    const c = collections.get(id);
    if (!c || (path === '/api/subscriptions') === (c.sub !== undefined)) return route.fulfill({ status: 404, json: { error: 'No such calendar' } });
    const now = new Date().toISOString();
    if (body.url) {
      const host = new URL(body.url.replace(/^webcal:/, 'https:')).host;
      if (host === 'fail.example') return route.fulfill({ status: 422, json: { error: 'The link did not answer' } });
      c.sub = { host, refreshed_at: now, checked_at: now };
    } else {
      c.sub = { ...c.sub, refreshed_at: now, checked_at: now };
    }
    return route.fulfill({ status: path === '/api/subscriptions' ? 201 : 200, json: { id, name: '', subscription: c.sub } });
  }
  const wraps = () => ({ calendar_wraps: [...collections].map(([calendar_id, c]) => ({
    calendar_id, version: 1, wrapped_seed: c.wrapped_seed, wrap_record: c.wrap_record })) });

  function collection(route, request, id, rest) {
    const c = collections.get(id);
    const items = objects.get(id);
    const method = request.method();
    if (!c) return route.fulfill({ status: 404, json: {} });
    if (rest === '/chains/calendar') return route.fulfill({ json: { records: [{ seq: 1, record: c.create }] } });
    // A new personal collection has no grants: the real server answers an empty grant chain.
    if (rest === '/chains/grant') return route.fulfill({ json: { records: [] } });
    if (rest === '/changes') {
      const since = Number((new URL(request.url()).searchParams.get('sync_token') || '0').split(':').pop());
      const changes = log.filter(e => e.id === id && e.seq > since).map(({ seq, name, deleted }) => ({ seq, name, deleted }));
      return route.fulfill({ json: { changes, sync_token: 'urn:kycalendar:sync:fixture:' + id + ':' + log.length, has_more: false } });
    }
    if (rest === '/objects') return route.fulfill({ json: { names: [...items.keys()], has_more: false } });
    if (rest === '/metadata' && method === 'PUT') {
      session.writes.push({ method, path: request.url(), body: request.postData(), headers: request.headers() });
      c.metadata = request.postDataJSON().sealed_metadata;
      return route.fulfill({ json: { id, sealed_metadata: c.metadata } });
    }
    const name = rest.startsWith('/objects/') && decodeURIComponent(rest.slice('/objects/'.length));
    if (!name) return route.fulfill({ status: 404, json: {} });
    const old = items.get(name);
    if (method === 'GET') return old ? route.fulfill({ json: old }) : route.fulfill({ status: 404, json: {} });
    session.writes.push({ method, path: request.url(), body: request.postData(), headers: request.headers() });
    const match = request.headers()['if-match'];
    if (old ? match !== old.etag : match || request.headers()['if-none-match'] !== '*') return route.fulfill({ status: 412, json: {} });
    if (method === 'DELETE') {
      if (!old) return route.fulfill({ status: 404, json: {} });
      items.delete(name);
      log.push({ seq: log.length + 1, id, name, deleted: true });
      return route.fulfill({ status: 204, body: '' });
    }
    const body = request.postDataJSON();
    if (old && body.expect_parts_version !== old.parts_version) return route.fulfill({ status: 409, json: {} });
    const version = (old?.parts_version ?? 0) + 1;
    const uid = /^UID:(.*)$/m.exec(body.skeleton)?.[1]?.trim() ?? name.replace(/\.ics$/, '');
    items.set(name, { name, uid, component: c.component, etag: '"' + version + '"', parts_version: version, skeleton: body.skeleton, sealed: body.sealed });
    log.push({ seq: log.length + 1, id, name, deleted: false });
    return route.fulfill({ status: old ? 200 : 201, json: { etag: '"' + version + '"' } });
  }

  await context.route('**/api/**', route => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    if (path === '/api/auth/logout') return route.fulfill({ json: {} });
    if (path === '/api/auth/session' && session.revoked) return route.fulfill({ status: 401, json: { code: 'session_revoked' } });
    if (path === '/api/e2ee/v1/calendars' && request.method() === 'POST') {
      const body = request.postDataJSON();
      session.writes.push({ method: 'POST', path, body: request.postData(), headers: request.headers() });
      if (collections.has(body.id)) return route.fulfill({ status: 409, json: {} });
      collections.set(body.id, { create: body.chain_record, wrap_record: body.wrap_record, wrapped_seed: body.wrapped_seed,
        metadata: body.sealed_metadata, component: body.components[0] });
      objects.set(body.id, new Map());
      return route.fulfill({ status: 201, json: { id: body.id } });
    }
    if (path === '/api/e2ee/v1/calendars') return route.fulfill({ json: calendars() });
    if (path === '/api/calendars' || path.startsWith('/api/subscriptions') || /^\/api\/calendars\/[^/]+\/refresh$/.test(path)) {
      return subscription(route, request, path);
    }
    if (path === account + '/wraps') return route.fulfill({ json: wraps() });
    const m = /^\/api\/e2ee\/v1\/calendars\/([^/]+)(\/.*)$/.exec(path);
    if (m) return collection(route, request, decodeURIComponent(m[1]), m[2]);
    if (responses.has(path)) return route.fulfill({ json: responses.get(path) });
    return route.fulfill({ status: 404, json: {} });
  });
  return session;
}
