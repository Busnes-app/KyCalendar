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
  const collections = { personal: batch.calendar, tasks: batch.tasks };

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
  const personal = json({ ID: 'personal', Chain: [collections.personal.create], WrapRecord: collections.personal.wrap_record,
    WrappedSeed: collections.personal.wrapped_seed, Metadata: collections.personal.metadata, Grants: [], Contacts: {} });
  const objects = { personal: new Map(), tasks: new Map() };
  for (const [i, event] of events.entries()) {
    const uid = 'fixture-' + i;
    const out = wasm.writePersonalItem(personal, json({ UID: uid, Component: 'VEVENT' }), json(event));
    if (out.error) throw new Error(out.error);
    objects.personal.set(uid + '.ics', { name: uid + '.ics', uid, component: 'VEVENT', etag: '"1"', parts_version: 1,
      skeleton: out.skeleton, sealed: Buffer.from(out.sealed).toString('base64') });
  }
  wasm.wipeAccount();
  const session = { revoked: false, safetyNumber: identity.safetyNumber };
  const account = '/api/e2ee/v1/accounts/me';
  const responses = new Map([
    ['/api/settings', { sso_required: true, keyring_issuer: issuer }],
    ['/api/auth/me', { authenticated: true, user: { id: scope.Account, email: scope.Email, role: 'user' } }],
    ['/api/auth/session', { org_id: scope.Org, account_id: scope.Account, subject: scope.Subject, proof_binding: 'a'.repeat(64) }],
    [account + '/chains/pins', { records: [{ seq: 1, record: batch.pins, sealed: batch.pins_sealed, account_key_version: 1 }] }],
    [account + '/slots', { slots: [{ slot_id: 'keyring', kind: 'keyring', wrapped: batch.wrapped, account_wrap: batch.account_wrap,
      account_wrap_record: batch.account_wrap_record, params: Buffer.from(batch.inbox_wrap, 'base64').toString('base64url') }] }],
    ['/api/e2ee/v1/calendars', { calendars: Object.entries(collections).map(([id, c]) => ({
      id, components: [id === 'tasks' ? 'VTODO' : 'VEVENT'], role: 'owner', kind: 'personal', sealed_metadata: c.metadata,
    })) }],
    [account + '/wraps', { calendar_wraps: Object.entries(collections).map(([calendar_id, c]) => ({
      calendar_id, version: 1, wrapped_seed: c.wrapped_seed, wrap_record: c.wrap_record,
    })) }],
  ]);
  for (const [kind, record] of Object.entries({ bundle: batch.bundle, device: batch.device, slot: batch.descriptor })) {
    responses.set(account + '/chains/' + kind, { records: [{ seq: 1, record }] });
  }
  for (const [id, c] of Object.entries(collections)) {
    const base = '/api/e2ee/v1/calendars/' + id;
    responses.set(base + '/changes', { changes: [], sync_token: 'urn:kycalendar:sync:fixture:' + id + ':0', has_more: false });
    responses.set(base + '/objects', { names: [...objects[id].keys()], has_more: false });
    for (const [name, object] of objects[id]) responses.set(base + '/objects/' + name, object);
    responses.set('/api/e2ee/v1/calendars/' + id + '/chains/calendar', { records: [{ seq: 1, record: c.create }] });
    // A new personal collection has no grants: the real server answers an empty grant chain.
    responses.set('/api/e2ee/v1/calendars/' + id + '/chains/grant', { records: [] });
  }
  await context.route('**/api/**', route => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/auth/logout') return route.fulfill({ json: {} });
    if (path === '/api/auth/session' && session.revoked) return route.fulfill({ status: 401, json: { code: 'session_revoked' } });
    if (responses.has(path)) return route.fulfill({ json: responses.get(path) });
    return route.fulfill({ status: 404, json: {} });
  });
  return session;
}
