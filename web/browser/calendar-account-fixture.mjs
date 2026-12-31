// Create real signed enrollment records with the same Wasm binary the browser loads.
// The route fixtures below stand in for storage and KyIdentity's session response.
import { execFileSync } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import { readFile, readdir } from 'node:fs/promises';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { handoffTranscript, sealEnvelope } from '../src/ky-ui/keyring.js';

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

const json = value => new TextEncoder().encode(JSON.stringify(value));
function checked(out) {
  if (out?.error) throw new Error(out.error);
  return out;
}

// Seeds and signed enrollment records for one account: version 2, four seeds, then the
// enrollment identity's fingerprint.
async function enroll(wasm, who, key) {
  const identitySeeds = crypto.getRandomValues(new Uint8Array(64));
  const payload = new Uint8Array(161);
  payload.set(crypto.getRandomValues(new Uint8Array(128)), 1);
  payload[0] = 2;
  payload.set(checked(wasm.enrollmentIdentity(identitySeeds)), 129);
  const wrapped = await sealEnvelope(key, { app: 'kycalendar', orgId: who.Org, userId: who.Subject, purpose: 'slot-seed', keyVersion: 1 }, payload);
  const request = checked(wasm.enrollmentRequest(json(who), payload, identitySeeds, wrapped, crypto.getRandomValues(new Uint8Array(32))));
  return { payload, batch: JSON.parse(new TextDecoder().decode(request)).batch };
}

function unlock(wasm, who, { payload, batch }) {
  return checked(wasm.unlockAccount(json({
    Org: who.Org, Account: who.Account, Bundles: [batch.bundle], Devices: [batch.device], Slots: [batch.descriptor],
    Pins: [{ record: batch.pins, sealed: batch.pins_sealed, account_key_version: 1 }],
    AccountWrap: batch.account_wrap, AccountWrapRecord: batch.account_wrap_record, InboxWrap: batch.inbox_wrap,
  }), payload));
}

function sealEvents(wasm, snapshot, events, prefix) {
  return new Map(events.map((event, i) => {
    const uid = prefix + '-' + i;
    const out = checked(wasm.writePersonalItem(snapshot, json({ UID: uid, Component: 'VEVENT' }), json(event)));
    return [uid + '.ics', { name: uid + '.ics', uid, component: 'VEVENT', etag: '"1"', parts_version: 1,
      skeleton: out.skeleton, sealed: Buffer.from(out.sealed).toString('base64') }];
  }));
}

export const ann = { Org: scope.Org, Account: 'ann', Subject: 'ann-subject', Email: 'ann@example.test',
  Code: 'fixture', PK: 'recipient', CalendarID: 'garden', TaskListID: 'ann-tasks' };

// Ann's calendar "Garden", shared with the member at `role` by the records her browser signs.
async function sharedByAnn(wasm, key, member, { role, events = [] }) {
  const own = await enroll(wasm, ann, key);
  const { safetyNumber } = unlock(wasm, ann, own);
  const c = own.batch.calendar;
  const snapshot = { ID: ann.CalendarID, Chain: [c.create], WrapRecord: c.wrap_record, WrappedSeed: c.wrapped_seed, Older: [], Metadata: c.metadata, Grants: [], Contacts: {} };
  const metadata = Buffer.from(checked(wasm.sealPersonalMetadata(json(snapshot), new TextEncoder().encode('Garden')))).toString('base64');
  const items = sealEvents(wasm, json(snapshot), events, 'garden');
  const { steps } = checked(wasm.shareCalendar(json({
    Binding: 'a'.repeat(64), Calendar: snapshot, Grants: [], Pins: [{ record: own.batch.pins, sealed: own.batch.pins_sealed, account_key_version: 1 }],
    Contacts: { [scope.Account]: { Bundles: [member.batch.bundle], Devices: [member.batch.device] } }, Target: scope.Account, Role: role, Email: scope.Email })));
  wasm.wipeAccount();
  const [grant, share] = ['/grant', '/calendar'].map(end => JSON.parse(steps.find(step => step.path.endsWith(end)).body));
  const [wrap] = share.calendar_wraps;
  return { safetyNumber, items, bundle: own.batch.bundle, device: own.batch.device, collection: { role, metadata, component: 'VEVENT',
    chain: [c.create, share.record], grants: [grant.record], wrap_record: wrap.wrap_record, wrapped_seed: wrap.wrapped_seed } };
}

/** The fragment KyIdentity sends a page back with: the account's key, sealed for the page's one-time public key. */
function handoffFragment(binding, { key, version }) {
  const coordinates = { kh_kv: 1, kh_rv: version };
  const { info, aad } = handoffTranscript(binding, coordinates);
  const input = JSON.stringify({ public: Buffer.from(binding.keyring_pk, 'base64url').toString('base64'),
    info: Buffer.from(info).toString('base64'), aad: Buffer.from(aad).toString('base64'), secret: Buffer.from(key).toString('base64') });
  const kh = execFileSync('go', ['run', './e2e/sealhandoff'], { cwd: new URL('../../', import.meta.url), input, encoding: 'utf8' });
  return '#' + new URLSearchParams({ kh, kh_pk: 'xwing:1', ...coordinates });
}

/** contentkey.Record.Hash. */
const recordHash = (record) => {
  const label = Buffer.from('kycalendar/e2ee/v2/hash'), size = Buffer.alloc(4);
  size.writeUInt32BE(label.length);
  return createHash('sha256').update(size).update(label).update(Buffer.from(record, 'base64')).digest();
};
/** What a grant record says: the fields of contentkey's length-prefixed encoding this store acts on. */
function grantOf(record) {
  const parts = bytes => {
    const out = [];
    for (let at = 0; at < bytes.length; at += 4 + bytes.readUInt32BE(at)) out.push(bytes.subarray(at + 4, at + 4 + bytes.readUInt32BE(at)));
    return out;
  };
  const [, , , , action, , target, role] = parts(parts(Buffer.from(record, 'base64'))[1]).map(String);
  return { action, target, role };
}
/** What the server says of a sign-in that a restore of KyIdentity ended. */
export const signInRestored = { status: 403, json: { error: 'Authentication required', code: 'session_restored' } };

export const newTown = () => ({ people: new Map(), sent: 0, invitations: true, expire: false });
export const person = name => ({ ...scope, Account: name, Subject: name + '-subject', Email: name + '@example.test' });

// What the server answers an export-only session (internal/auth exportOnlyRoutes), and the public settings.
const exportOnlyReads = /^\/api\/(settings|auth\/(me|session)|e2ee\/v1\/(calendars|calendars\/[^/]+\/(changes|objects(\/[^/]+)?|chains\/\w+)|accounts\/me\/(slots|wraps)|accounts\/[^/]+\/chains\/\w+))$/;

// `events` are sealed into the default calendar with the same Wasm, before the fixture wipes its keys.
// `shared` ({ role, events }) adds a calendar another person, `ann`, shares with the member.
// `town` (newTown) joins several accounts, each `as` somebody in a context of their own: they can look each
// other up, and one's messages arrive in another's inbox. With `town.outside` guests by mail are on. With
// `town.sharing` sharing is open, and what one shares the others are served; `town.leaks` is a server that goes on
// serving a calendar to somebody it is no longer shared with.
// Every browser can sign in again and gets the key KyIdentity has: `session.newKey()` replaces that one.
// `session.join` opens the same account in another browser, with the first key in it or none.
// `exportOnly` is the sign-in of an organisation not paid for, or with `leaving` due for deletion: only its reads are answered.
export async function enrolledBrowserAccount(context, setupPage, { events = [], shared, as: who = scope, town, exportOnly = false, leaving = false } = {}) {
  const rawKey = crypto.getRandomValues(new Uint8Array(32));
  const key = await crypto.subtle.importKey('raw', rawKey, 'HKDF', false, ['deriveKey']);
  const wasm = await enrollmentBindings();
  const enrolled = await enroll(wasm, who, key);
  const { batch } = enrolled;
  const theirs = shared && await sharedByAnn(wasm, key, enrolled, shared);
  // Collections as the server keeps them: create record, newest wrap, sealed name, kind.
  const collections = new Map([
    ['personal', { create: batch.calendar.create, wrap_record: batch.calendar.wrap_record, wrapped_seed: batch.calendar.wrapped_seed, metadata: batch.calendar.metadata, component: 'VEVENT' }],
    ['tasks', { create: batch.tasks.create, wrap_record: batch.tasks.wrap_record, wrapped_seed: batch.tasks.wrapped_seed, metadata: batch.tasks.metadata, component: 'VTODO' }],
  ]);

  // Seed the fixture origin once in each browser. Opens and wipes after this point use the production app.
  const seedKey = async setupPage => {
    await setupPage.route('**/fixture-setup', route => route.fulfill({ contentType: 'text/html', body: '<title>Setup</title>' }));
    await setupPage.goto('/fixture-setup');
    const helper = await readFile(new URL('../src/ky-ui/keyring.js', import.meta.url), 'utf8');
    await setupPage.route('**/fixture-keyring.js', route => route.fulfill({ contentType: 'text/javascript', body: helper }));
    await setupPage.evaluate(async ({ bytes, scope }) => {
      const { openKeyringStore } = await import('/fixture-keyring.js');
      const kek = await crypto.subtle.importKey('raw', Uint8Array.from(bytes), 'HKDF', false, ['deriveKey']);
      await openKeyringStore('calendar').putKek({ kek, scope, key_version: 1, keyring_version: 'fixture' });
    }, { bytes: [...rawKey], scope: [issuer, who.Org, who.Subject, 'kycalendar'] });
  };
  await seedKey(setupPage);

  const identity = unlock(wasm, who, enrolled);
  if (!/^\d{5}( \d{5}){5}$/.test(identity.safetyNumber) || identity.defaultCalendarID !== 'personal') throw new Error('Invalid identity safety number.');
  const first = collections.get('personal');
  const personal = json({ ID: 'personal', Chain: [first.create], WrapRecord: first.wrap_record,
    WrappedSeed: first.wrapped_seed, Older: [], Metadata: first.metadata, Grants: [], Contacts: {} });
  const objects = new Map([['personal', sealEvents(wasm, personal, events, 'fixture')], ['tasks', new Map()]]);
  if (theirs) {
    collections.set(ann.CalendarID, theirs.collection);
    objects.set(ann.CalendarID, theirs.items);
  }
  wasm.wipeAccount();
  // `objects` and `log` are the store a test reads back; `writes` lists every write request. A test sets `stopped`.
  const session = { revoked: false, safetyNumber: identity.safetyNumber, ownerSafetyNumber: theirs?.safetyNumber, objects, collections, writes: [], refused: [] };
  // A test sets `session.breaks` to a chain ('grant', 'calendar') that then fails to store one record.
  const log = [];
  const inbox = [], states = new Map();
  town?.people.set(who.Email, { id: who.Account, bundle: batch.bundle, device: batch.device, inbox, collections, objects, log });
  // The server knows this person by another address from now on; what they signed keeps the old one.
  const move = to => {
    const [was] = [...town.people].find(([, p]) => p.id === who.Account);
    town.people.set(to, town.people.get(was));
    town.people.delete(was);
    responses.get('/api/auth/me').user.email = to;
  };
  Object.assign(session, { inbox, states, move });
  const account = '/api/e2ee/v1/accounts/me';
  const responses = new Map([
    ['/api/settings', { sso_required: true, keyring_issuer: issuer, ...(town?.invitations ? { invitations: true, ...(town.outside ? { invitations_outside: true } : {}) } : {}), ...(town?.sharing ? { sharing: true } : {}) }],
    ['/api/auth/me', { authenticated: true, user: { id: who.Account, email: who.Email, role: 'user' }, ...(exportOnly ? { exportOnly, orgLeaving: leaving } : {}) }],
    ['/api/auth/session', { org_id: who.Org, account_id: who.Account, subject: who.Subject, proof_binding: 'a'.repeat(64) }],
    [account + '/chains/pins', { records: [{ seq: 1, record: batch.pins, sealed: batch.pins_sealed, account_key_version: 1 }] }],
    [account + '/slots', { slots: [{ slot_id: 'keyring', kind: 'keyring', wrapped: batch.wrapped, account_wrap: batch.account_wrap,
      account_wrap_record: batch.account_wrap_record, params: Buffer.from(batch.inbox_wrap, 'base64').toString('base64url') }] }],
  ]);
  for (const [kind, record] of Object.entries({ bundle: batch.bundle, device: batch.device, slot: batch.descriptor })) {
    responses.set(account + '/chains/' + kind, { records: [{ seq: 1, record }] });
  }
  if (theirs) {
    responses.set('/api/e2ee/v1/accounts/ann/chains/bundle', { records: [{ seq: 1, record: theirs.bundle }] });
    responses.set('/api/e2ee/v1/accounts/ann/chains/device', { records: [{ seq: 1, record: theirs.device }] });
  }
  // What others share with this account: their collections, where a grant names it.
  const received = () => [...(town?.people.values() ?? [])].filter(p => p.id !== who.Account).flatMap(p => [...p.collections]
    .map(([id, c]) => ({ id, c, items: p.objects.get(id), log: p.log, role: c.members?.get(who.Account) ?? (town.leaks && c.former?.has(who.Account) ? 'reader' : undefined) }))
    .filter(x => x.role));
  const view = (id, c, role) => ({ id, components: [c.component], role, kind: 'personal', sealed_metadata: c.metadata, subscribed: c.sub !== undefined, rotate_required: c.rotate === true });
  const calendars = () => ({ calendars: [...[...collections].map(([id, c]) => view(id, c, c.role ?? 'owner')), ...received().map(x => view(x.id, x.c, x.role))] });
  // Outside calendars (hosted P6): the server is given only a collection ID and a link. The
  // fixture keeps the link's host and refresh time; a host named fail.example does not load.
  const subscriptions = () => [...collections].filter(([, c]) => c.sub).map(([id, c]) => ({ id, name: '', subscription: c.sub }));
  function subscription(route, request, path) {
    const method = request.method();
    session.writes.push({ method, path: request.url(), body: request.postData() ?? '' });
    if (path === '/api/calendars' && method === 'GET') return route.fulfill({ json: subscriptions() });
    if (!request.headers()['x-ky-device-proof']) return route.fulfill({ status: 403, json: { error: 'Calendar was updated. Reload the page', code: 'verified_device_required' } });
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
  const given = c => (c.wraps ?? []).filter(w => w.user_id === who.Account);
  const wraps = () => ({ calendar_wraps: [...[...collections].flatMap(([calendar_id, c]) => [
    { calendar_id, version: 1, wrapped_seed: c.wrapped_seed, wrap_record: c.wrap_record }, ...given(c)]), ...received().flatMap(x => given(x.c))] });

  // The owner's signed records. An access that ended closes the calendar to writes until its key changed.
  function append(route, request, c, kind) {
    const body = request.postDataJSON();
    session.writes.push({ method: 'POST', path: request.url(), body: request.postData(), headers: request.headers() });
    if (session.breaks === kind) { session.breaks = undefined; return route.fulfill({ status: 503, json: {} }); }
    const records = kind === 'grant' ? c.grants ??= [] : c.chain ??= [c.create];
    if (records.length && !Buffer.from(body.record, 'base64').includes(recordHash(records.at(-1)))) return route.fulfill({ status: 409, json: {} });
    records.push(body.record);
    if (kind === 'grant') {
      const { action, target, role } = grantOf(body.record);
      c.members ??= new Map();
      c.former ??= new Set();
      if (action === 'grant') c.members.set(target, role);
      else { c.members.delete(target); c.former.add(target); c.rotate = true; }
    } else {
      if (body.calendar_key) c.rotate = false;
      if (body.sealed_metadata) c.metadata = body.sealed_metadata;
      (c.wraps ??= []).push(...body.calendar_wraps);
    }
    return route.fulfill({ status: 201, json: {} });
  }

  function collection(route, request, id, rest) {
    const own = collections.get(id);
    const { c, items, log: changed, role } = own ? { c: own, items: objects.get(id), log, role: own.role ?? 'owner' } : received().find(x => x.id === id) ?? {};
    const method = request.method();
    if (!c) return route.fulfill({ status: 404, json: {} });
    if (method === 'POST' && ['/chains/grant', '/chains/calendar'].includes(rest)) {
      return role === 'owner' ? append(route, request, c, rest.slice('/chains/'.length)) : route.fulfill({ status: 403, json: {} });
    }
    if (rest === '/chains/calendar') return route.fulfill({ json: { records: (c.chain ?? [c.create]).map((record, i) => ({ seq: i + 1, record })) } });
    // A new personal collection has no grants: the real server answers an empty grant chain.
    if (rest === '/chains/grant') return route.fulfill({ json: { records: (c.grants ?? []).map((record, i) => ({ seq: i + 1, record })) } });
    if (rest === '/changes') {
      const since = Number((new URL(request.url()).searchParams.get('sync_token') || '0').split(':').pop());
      const changes = changed.filter(e => e.id === id && e.seq > since).map(({ seq, name, deleted }) => ({ seq, name, deleted }));
      return route.fulfill({ json: { changes, sync_token: 'urn:kycalendar:sync:fixture:' + id + ':' + changed.length, has_more: false } });
    }
    if (rest === '/objects') return route.fulfill({ json: { names: [...items.keys()], has_more: false } });
    if (rest === '/metadata' && method === 'PUT') {
      session.writes.push({ method, path: request.url(), body: request.postData(), headers: request.headers() });
      if (role !== 'owner') return route.fulfill({ status: 403, json: {} });
      if (c.rotate) return route.fulfill({ status: 409, json: { code: 'rotate_required' } });
      c.metadata = request.postDataJSON().sealed_metadata;
      return route.fulfill({ json: { id, sealed_metadata: c.metadata } });
    }
    const guests = rest.endsWith('/guests');
    const name = rest.startsWith('/objects/') && decodeURIComponent(rest.slice('/objects/'.length, guests ? -'/guests'.length : undefined));
    if (!name) return route.fulfill({ status: 404, json: {} });
    const old = items.get(name);
    if (method === 'GET') return old ? route.fulfill({ json: old }) : route.fulfill({ status: 404, json: {} });
    session.writes.push({ method, path: request.url(), body: request.postData(), headers: request.headers() });
    if (role === 'reader') return route.fulfill({ status: 403, json: {} });
    if (c.rotate) return route.fulfill({ status: 409, json: { code: 'rotate_required' } });
    const match = request.headers()['if-match'];
    if (old ? match !== old.etag : match || request.headers()['if-none-match'] !== '*') return route.fulfill({ status: 412, json: {} });
    if (method === 'DELETE') {
      if (!old) return route.fulfill({ status: 404, json: {} });
      items.delete(name);
      changed.push({ seq: changed.length + 1, id, name, deleted: true });
      return route.fulfill({ status: 204, body: '' });
    }
    const body = request.postDataJSON();
    if (old && body.expect_parts_version !== old.parts_version) return route.fulfill({ status: 409, json: {} });
    // Somebody who has left: the server saves nothing and names them.
    const gone = guests ? (body.messages ?? []).map(m => m.recipient.replace(/^mailto:/, '')).filter(a => !town.people.has(a)) : [];
    if (gone.length) return route.fulfill({ status: 422, json: { code: 'unknown_recipient', guests: gone } });
    if (guests) send(body);
    const version = (old?.parts_version ?? 0) + 1;
    const uid = /^UID:(.*)$/m.exec(body.skeleton)?.[1]?.trim() ?? name.replace(/\.ics$/, '');
    items.set(name, { name, uid, component: c.component, etag: '"' + version + '"', parts_version: version, skeleton: body.skeleton, sealed: body.sealed });
    changed.push({ seq: changed.length + 1, id, name, deleted: false });
    // Stored, and then the answer is a proxy's.
    if (session.unsure) { session.unsure = false; return route.fulfill({ status: 502, contentType: 'text/html', body: 'Bad Gateway' }); }
    return route.fulfill({ status: old ? 200 : 201, json: { etag: '"' + version + '"' } });
  }

  // What the server does with the messages of one change: into the inbox of whoever has the address.
  function send({ messages = [], not_told = [], fold_inbox_id }) {
    if (fold_inbox_id) inbox.splice(0, inbox.length, ...inbox.filter(m => m.id !== fold_inbox_id));
    for (const m of not_told) states.set(m.message_id, { state: 'not_told' });
    for (const m of messages) {
      const to = town.people.get(m.recipient.replace(/^mailto:/, ''));
      if (town.expire) { states.set(m.message_id, { state: 'expired', reason: 'expired' }); continue; }
      states.set(m.message_id, { state: 'delivered' });
      to.inbox.push({ id: 'in_' + ++town.sent, sender_id: who.Account, method: m.method, uid: m.uid, message_id: m.message_id,
        skeleton: m.skeleton, envelope_record: m.envelope_record, sealed: m.sealed, provenance: 'internal' });
    }
  }

  let keyring = { key: rawKey, version: randomUUID() };
  session.newKey = () => { keyring = { key: crypto.getRandomValues(new Uint8Array(32)), version: randomUUID() }; };
  // One browser. `confirmed`: its sign-in is fresh enough for a step-up. A test sets `outage` for one failed PUT.
  async function serve(context) {
    const browser = { confirmed: false, outage: false };
    let binding;
    await context.route(issuer + '/authorize?*', route => route.fulfill({ status: 302,
      headers: { location: new URL('/', binding.redirect_uri) + handoffFragment(binding, keyring) } }));
    function signIn(route, request, path) {
      if (path === '/api/sso/kysignon/login') {
        const { keyring_pk } = request.postDataJSON();
        binding = { issuer, org_id: who.Org, user_id: who.Subject, client_id: 'kycalendar', code: randomUUID(), nonce: randomUUID(), keyring_pk,
          redirect_uri: new URL(request.url()).origin + '/api/sso/kysignon/callback', handoff_expected: true, delivered: true };
        return route.fulfill({ json: { authorizeUrl: issuer + '/authorize?keyring_pk=' + keyring_pk } });
      }
      const claimed = binding;
      binding = undefined;
      browser.confirmed = !!claimed;
      return route.fulfill(claimed ? { json: claimed } : { status: 404, json: {} });
    }
    // The sealed copy of the account's seeds, replaced only by whoever has seen the one stored now.
    function storeCopy(route, request) {
      session.writes.push({ method: 'PUT', path: request.url(), body: request.postData(), headers: request.headers() });
      if (browser.outage) { browser.outage = false; return route.fulfill({ status: 503, json: {} }); }
      if (!browser.confirmed) return route.fulfill({ status: 403, json: { code: 'reauth_required' } });
      const { replaces, wrapped } = request.postDataJSON();
      const [slot] = responses.get(account + '/slots').slots;
      if (replaces !== createHash('sha256').update(Buffer.from(slot.wrapped, 'base64')).digest('base64')) return route.fulfill({ status: 409, json: { code: 'keyring_changed' } });
      slot.wrapped = wrapped;
      return route.fulfill({ status: 204, body: '' });
    }
    await context.route('**/api/**', route => {
      const request = route.request();
      const path = new URL(request.url()).pathname;
      // The organisation stopped after this browser signed in: the server keeps the session and refuses it.
      if (session.stopped && path !== '/api/settings') return route.fulfill({ status: 403, json: { error: 'Your organisation is not active on this service', code: 'org_not_active' } });
      if (path === '/api/auth/logout') return route.fulfill({ json: {} });
      // The server was updated while this page was open: it takes nothing the page signs.
      if (session.updated && request.headers()['x-ky-device-proof']) {
        session.refused.push(request.method() + ' ' + path);
        return route.fulfill({ status: 401, json: { error: 'Calendar was updated. Reload the page', code: 'reload_required' } });
      }
      if (exportOnly && (request.method() !== 'GET' || !exportOnlyReads.test(path))) {
        session.refused.push(request.method() + ' ' + path);
        return route.fulfill({ status: 403, json: { error: 'This sign-in can only export your calendars', code: 'export_only' } });
      }
      if (path === '/api/sso/kysignon/login' || path === '/api/auth/sso/keyring-binding') return signIn(route, request, path);
      if (path === account + '/keyring') return storeCopy(route, request);
      if (path === '/api/auth/session' && session.revoked) return route.fulfill(session.revoked === 'restored' ? signInRestored : { status: 401, json: { code: 'session_revoked' } });
      if (path === '/api/e2ee/v1/calendars' && request.method() === 'POST') {
        const body = request.postDataJSON();
        session.writes.push({ method: 'POST', path, body: request.postData(), headers: request.headers() });
        if (collections.has(body.id)) return route.fulfill({ status: 409, json: {} });
        collections.set(body.id, { create: body.chain_record, wrap_record: body.wrap_record, wrapped_seed: body.wrapped_seed,
          metadata: body.sealed_metadata, component: body.components[0] });
        objects.set(body.id, new Map());
        return route.fulfill({ status: 201, json: { id: body.id } });
      }
      if (path === account + '/inbox') return route.fulfill({ json: { items: inbox } });
      if (path.startsWith(account + '/inbox/')) {
        if (!request.headers()['x-ky-device-proof']) return route.fulfill({ status: 403, json: { code: 'verified_device_required' } });
        const i = inbox.findIndex(m => m.id === decodeURIComponent(path.slice(account.length + '/inbox/'.length)));
        if (i >= 0) inbox.splice(i, 1);
        return route.fulfill(i < 0 ? { status: 404, json: {} } : { status: 204, body: '' });
      }
      // What Krotri Mail says of an address nobody in this organisation has: `town.outside` maps it to a class.
      if (town?.outside && path === '/api/e2ee/v1/mail/recipients') {
        return route.fulfill({ json: { recipients: request.postDataJSON().recipients.map(address => ({ address, class: town.outside.get(address) ?? 'outside' })), left: 20 } });
      }
      if (path === '/api/e2ee/v1/outbox/states') {
        return route.fulfill({ json: { states: request.postDataJSON().message_ids.filter(id => states.has(id)).map(id => ({ message_id: id, ...states.get(id) })) } });
      }
      const chain = town && /^\/api\/e2ee\/v1\/accounts\/([^/]+)\/chains\/(bundle|device)$/.exec(path);
      const other = chain && [...town.people.values()].find(p => p.id === decodeURIComponent(chain[1]));
      if (other) return route.fulfill({ json: { records: [{ seq: 1, record: other[chain[2]] }] } });
      if (town && path === '/api/e2ee/v1/accounts/lookup') {
        const found = town.people.get(new URL(request.url()).searchParams.get('email'));
        return route.fulfill(found ? { json: { user_id: found.id } } : { status: 404, json: {} });
      }
      if (path === '/api/e2ee/v1/accounts/lookup') {
        return theirs && new URL(request.url()).searchParams.get('email') === ann.Email ? route.fulfill({ json: { user_id: ann.Account } }) : route.fulfill({ status: 404, json: {} });
      }
      if (path === '/api/e2ee/v1/calendars') return route.fulfill({ json: calendars() });
      if (path === '/api/calendars' || path.startsWith('/api/subscriptions') || /^\/api\/calendars\/[^/]+\/refresh$/.test(path)) {
        return subscription(route, request, path);
      }
      if (path === account + '/chains/pins' && request.method() === 'POST') {
        const { records } = responses.get(path);
        // As the server does: a record names the one before it, or another page of this account was first.
        if (!Buffer.from(request.postDataJSON().record, 'base64').includes(recordHash(records.at(-1).record))) return route.fulfill({ status: 409, json: {} });
        session.writes.push({ method: 'POST', path, body: request.postData(), headers: request.headers() });
        records.push({ seq: records.length + 1, ...request.postDataJSON() });
        return route.fulfill({ status: 201, json: {} });
      }
      if (path === account + '/wraps') return route.fulfill({ json: wraps() });
      const m = /^\/api\/e2ee\/v1\/calendars\/([^/]+)(\/.*)$/.exec(path);
      if (m) return collection(route, request, decodeURIComponent(m[1]), m[2]);
      if (responses.has(path)) return route.fulfill({ json: responses.get(path) });
      return route.fulfill({ status: 404, json: {} });
    });
    return browser;
  }
  session.browser = await serve(context);
  session.join = async (context, page, { withKey = false } = {}) => {
    if (withKey) await seedKey(page);
    return serve(context);
  };
  return session;
}
