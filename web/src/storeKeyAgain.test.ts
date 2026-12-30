/// <reference types="node" />
import { createHash, webcrypto } from 'node:crypto';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { pendingHandoffKey } from './calendarLogin';
import { CalendarSession } from './calendarSession';
import { captureCalendarHandoff, unlockCalendar } from './calendarUnlock';
import { encodeBytes, openEnvelope, sealEnvelope, type CachedKek, type SeedRow } from './ky-ui/keyring';

// The browser's store, which outlives a page, and the key KyIdentity delivers. The envelopes are real.
const kept = vi.hoisted(() => ({ kek: undefined as unknown, seeds: new Map<string, unknown>(), puts: 0, stored: async () => {} }));
const identity = vi.hoisted(() => ({ key: 1, delivers: true, exportOnly: false }));
vi.mock('./ky-ui/keyring', async importActual => ({
  ...await importActual<typeof import('./ky-ui/keyring')>(),
  openKeyringStore: () => ({
    putSeed: async (row: SeedRow) => { kept.seeds.set(row.keyring_pk, row); },
    getSeed: async (pk: string) => kept.seeds.get(pk), deleteSeed: async (pk: string) => { kept.seeds.delete(pk); },
    purgeSeeds: async () => { kept.seeds.clear(); },
    putKek: async (row: CachedKek) => { kept.kek = row; kept.puts++; await kept.stored(); },
    getKek: async () => kept.kek, deleteKek: async () => { kept.kek = undefined; },
  }),
}));
const wasm = vi.hoisted(() => ({
  enrollmentIdentity: async () => new Uint8Array(32).fill(7),
  enrollmentRequest: vi.fn(async (_scope: object, _payload: Uint8Array, _identity: Uint8Array, wrapped: Uint8Array) => wrapped.slice()),
  unlockAccount: vi.fn(async () => ({ safetyNumber: '', defaultCalendarID: 'personal' })), writeProof: vi.fn(async () => 'proof'),
}));
vi.mock('./calendarWasm', () => ({
  calendarXWing: { open: async () => new Uint8Array(32).fill(identity.key) }, wipeCalendarAccount: vi.fn(), calendarCrypto: wasm,
}));

const issuer = 'https://id.example';
const user = { id: 'account', email: 'a@example.org' };
const context = { app: 'kycalendar', orgId: 'org-a', userId: 'member', purpose: 'slot-seed', keyVersion: 1 };
const packet = encodeBytes(Uint8Array.from({ length: 1169 }, (_, i) => i ? 0 : 1));
const seeds = new Uint8Array(161).fill(7);
const b64 = (bytes: Uint8Array) => Buffer.from(bytes).toString('base64');
const kek = (n: number) => webcrypto.subtle.importKey('raw', new Uint8Array(32).fill(n), 'HKDF', false, ['deriveKey', 'deriveBits']) as Promise<CryptoKey>;
const sealed = async (n: number) => sealEnvelope(await kek(n), context, seeds.slice());

let wrapped: Uint8Array | undefined; // undefined: not set up yet
let enroll: (copy: Uint8Array) => Promise<Response>;
let slots: () => Response | undefined;
let answer: (body: { replaces: string; wrapped: string }) => Response | Promise<Response>;
let sent: { init: RequestInit; body: { replaces: string; wrapped: string } }[];
let session: CalendarSession;

beforeEach(async () => {
  vi.stubGlobal('crypto', webcrypto);
  vi.stubGlobal('CryptoKey', (await kek(1)).constructor); // jsdom has none, and the cache checks for it
  localStorage.clear();
  Object.assign(kept, { kek: undefined, puts: 0, stored: async () => {} });
  Object.assign(identity, { key: 1, delivers: true, exportOnly: false });
  wrapped = await sealed(1);
  enroll = async copy => { if (wrapped) return new Response(null, { status: 409 }); wrapped = copy; return new Response(null, { status: 201 }); };
  slots = () => undefined;
  sent = [];
  answer = body => { wrapped = new Uint8Array(Buffer.from(body.wrapped, 'base64')); return new Response(null, { status: 204 }); };
  vi.stubGlobal('fetch', vi.fn(async (input: string, init: RequestInit) => {
    const path = String(input);
    if (path.endsWith('/keyring-binding')) return Response.json({
      issuer, org_id: 'org-a', user_id: 'member', client_id: 'kycalendar', code: 'code', nonce: 'nonce', keyring_pk: 'pk',
      redirect_uri: location.origin + '/api/sso/kysignon/callback', handoff_expected: true, delivered: identity.delivers && !identity.exportOnly, export_only: identity.exportOnly,
      ...(identity.exportOnly ? {} : { enrollment_cap_sealed: packet }) });
    if (path.endsWith('/api/auth/session')) return Response.json({ account_id: user.id, org_id: 'org-a', subject: 'member', proof_binding: 'a'.repeat(64) });
    if (path.endsWith('/enroll')) return await enroll(new Uint8Array(await (init.body as Blob).arrayBuffer()));
    if (path.endsWith('/slots')) return slots() ?? Response.json({ slots: !wrapped ? [] : [{ slot_id: 'keyring', kind: 'keyring', wrapped: b64(wrapped), account_wrap: 'Aw==', account_wrap_record: 'BA==', params: 'BQ' }] });
    if (path.endsWith('/accounts/me/keyring')) {
      const body = JSON.parse(String(init.body));
      sent.push({ init, body });
      return await answer(body);
    }
    if (path.includes('/chains/')) return Response.json({ records: [{ seq: 1, record: 'Ag==', sealed: 'Aw==', account_key_version: 1 }] });
    throw new Error('unexpected ' + path);
  }));
});
afterEach(() => { session?.close(); vi.unstubAllGlobals(); vi.clearAllMocks(); });

/** The page a sign-in returns to; another tab stays open. */
async function signIn(key: number, tab: CalendarSession | undefined | null = session) {
  tab?.close();
  identity.key = key;
  kept.seeds.set('pk', { seed: new Uint8Array(32).fill(3), expiresAt: Date.now() + 60_000, keyring_pk: 'pk' });
  sessionStorage.setItem(pendingHandoffKey, '1');
  if (identity.delivers) location.hash = `#kh=${packet}&kh_kv=1&kh_pk=xwing%3A1&kh_rv=891e7472-6f51-4579-8fe8-d1f0280be89${key}`;
  captureCalendarHandoff();
  session = new CalendarSession(vi.fn());
  await unlockCalendar(session, user, issuer);
}
/** A page opened later, without a sign-in. */
async function reload() {
  session.close();
  session = new CalendarSession(vi.fn());
  await unlockCalendar(session, user, issuer);
}
/** Whether the key in the browser's store is the one numbered `n`. */
async function keeps(n: number) {
  try { await openEnvelope((kept.kek as CachedKek).kek, context, await sealed(n)); return true; } catch { return false; }
}
/** This browser opened the calendar with the first key; then KyIdentity delivers the second. */
async function replaced() { await signIn(1); await signIn(2); }

it('keeps the old key beside a new one that does not open the copy, and offers to store it again', async () => {
  await replaced();
  expect(wasm.unlockAccount).toHaveBeenCalledTimes(2);
  expect(session.fresh).toBeDefined();
  expect(await keeps(1)).toBe(true);
  await session.guard();
  await reload();
  expect(session.fresh).toBeUndefined(); // only a sign-in brings one
  expect(sent).toHaveLength(0);
});

it('puts a new key that opens the copy in the old one\'s place', async () => {
  await signIn(1);
  wrapped = await sealed(2); // another browser stored it
  await signIn(2);
  expect(session.fresh).toBeUndefined();
  expect(await keeps(2)).toBe(true);
});

// The first tab's setup is under way with the first key when KyIdentity replaces it and a second tab signs in.
it('keeps the key that another tab is setting the calendar up with', async () => {
  wrapped = undefined;
  let commit = () => {};
  const first = new Promise<void>(reached => {
    enroll = copy => new Promise(done => {
      commit = () => { wrapped = copy; done(new Response(null, { status: 201 })); };
      reached();
    });
  });
  const one = signIn(1);
  await first;
  const tab = session;
  enroll = async () => { expect(await keeps(1)).toBe(true); commit(); return new Response(null, { status: 409 }); };
  await signIn(2, null);
  await one;
  expect(await openEnvelope(await kek(1), context, wrapped!)).toHaveLength(161);
  expect(await keeps(1)).toBe(true);
  expect(session.identity).toBeDefined();
  expect(session.fresh).toBeDefined();
  await tab.guard();
  tab.close();
  await expect(session.storeAgain()).resolves.toBe('stored');
  expect(await keeps(2)).toBe(true);
});

it('sees the key that another tab stored while this one was signing in', async () => {
  await signIn(1);
  const others = kept.kek;
  kept.kek = undefined;
  const answers = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (...args) => {
    if (String(args[0]).endsWith('/keyring-binding')) kept.kek = others;
    return answers(...args);
  });
  await signIn(2);
  expect(await keeps(1)).toBe(true);
  expect(session.fresh).toBeDefined();
});

it('goes on when the page checks its key just as the new one takes the old one\'s place', async () => {
  await signIn(1);
  wrapped = await sealed(2);
  kept.stored = () => session.guard();
  await signIn(2);
  expect(session.lifetime.signal.aborted).toBe(false);
  expect(session.identity).toBeDefined();
});

it('sets the calendar up with the new key when the old one opens nothing yet, and keeps the old one until then', async () => {
  await signIn(1);
  wrapped = undefined;
  const commit = enroll;
  enroll = async () => new Response(null, { status: 503 });
  await expect(signIn(2)).rejects.toThrow('interrupted');
  expect(await keeps(1)).toBe(true);
  enroll = async copy => { expect(await keeps(1)).toBe(true); return commit(copy); };
  await signIn(2);
  expect(await keeps(2)).toBe(true);
  expect(session.fresh).toBeUndefined();
  await session.guard();
});

it('stores the copy again under the new key and only then keeps that one', async () => {
  await replaced();
  const before = wrapped!;
  const store = answer;
  answer = async body => { expect(await keeps(1)).toBe(true); return store(body); };
  await expect(session.storeAgain()).resolves.toBe('stored');
  expect(sent).toHaveLength(1);
  expect(sent[0].body.replaces).toBe(createHash('sha256').update(before).digest('base64'));
  expect(new Headers(sent[0].init.headers).get('X-Ky-Device-Proof')).toBe('proof');
  expect(wasm.writeProof).toHaveBeenCalledWith(expect.objectContaining({ Method: 'PUT', Path: '/api/e2ee/v1/accounts/me/keyring' }), sent[0].init.body);
  expect(await openEnvelope(await kek(2), context, wrapped!)).toEqual(seeds);
  expect(await keeps(2)).toBe(true);
  expect(session.fresh).toBeUndefined();
  await session.guard(true);
  await reload();
  // A browser that never had the old key.
  kept.kek = undefined;
  await signIn(2);
  expect(session.lifetime.signal.aborted).toBe(false);
});

it('counts a lost answer as stored only when the copy opens with the new key', async () => {
  await replaced();
  const store = answer;
  answer = async () => { throw new TypeError('connection lost'); };
  await expect(session.storeAgain()).rejects.toThrow('not stored');
  expect(await keeps(1)).toBe(true);
  expect(session.fresh).toBeDefined();
  answer = async body => { await store(body); throw new TypeError('connection lost'); };
  await expect(session.storeAgain()).resolves.toBe('stored');
  expect(await keeps(2)).toBe(true);
});

it.each([[409, 'keyring_changed'], [400, 'bad_request'], [503, 'unavailable']])('keeps the old key and the offer after a %i', async (status, code) => {
  await replaced();
  answer = () => Response.json({ code }, { status });
  await expect(session.storeAgain()).rejects.toThrow('not stored');
  expect(await keeps(1)).toBe(true);
  expect(session.fresh).toBeDefined();
  await session.guard(true);
});

it('keeps the old key when nobody says what is stored after the write', async () => {
  await replaced();
  const store = answer;
  answer = async body => { slots = () => new Response(null, { status: 503 }); return store(body); };
  await expect(session.storeAgain()).rejects.toThrow('unavailable');
  expect(await keeps(1)).toBe(true);
  slots = () => undefined;
  await expect(session.storeAgain()).resolves.toBe('stored'); // it was: nothing is sent twice
  expect(sent).toHaveLength(1);
  expect(await keeps(2)).toBe(true);
});

it('sends nothing when another browser stored it meanwhile, before or during the write', async () => {
  await replaced();
  answer = async () => { wrapped = await sealed(2); return Response.json({ code: 'keyring_changed' }, { status: 409 }); };
  await expect(session.storeAgain()).resolves.toBe('stored');
  wrapped = await sealed(1);
  kept.kek = undefined;
  await replaced();
  wrapped = await sealed(2);
  sent = [];
  await expect(session.storeAgain()).resolves.toBe('stored');
  expect(sent).toHaveLength(0);
  expect(await keeps(2)).toBe(true);
});

it('sends no copy that the new key does not open', async () => {
  await replaced();
  const encrypt = webcrypto.subtle.encrypt.bind(webcrypto.subtle);
  const damaged = vi.spyOn(webcrypto.subtle, 'encrypt').mockImplementation(async (...args) => {
    const out = await encrypt(...args);
    new Uint8Array(out)[0] ^= 1;
    return out;
  });
  try {
    await expect(session.storeAgain()).rejects.toMatchObject({ name: 'CalendarKeyMismatch' });
    expect(damaged).toHaveBeenCalledOnce();
  } finally { damaged.mockRestore(); }
  expect(sent).toHaveLength(0);
  expect(await keeps(1)).toBe(true);
  expect(session.fresh).toBeDefined();
});

it('asks for the sign-in to be confirmed and changes nothing until then', async () => {
  await replaced();
  answer = () => Response.json({ code: 'reauth_required' }, { status: 403 });
  await expect(session.storeAgain()).resolves.toBe('sign-in');
  expect(await keeps(1)).toBe(true);
  expect(session.fresh).toBeDefined();
});

it('leaves no key behind when somebody signs out during the write', async () => {
  await replaced();
  const store = answer;
  answer = async body => { await session.revoke(); return store(body); };
  await expect(session.storeAgain()).rejects.toThrow();
  expect(kept.kek).toBeUndefined();
});

it('changes nothing when the new key can not be tried', async () => {
  await signIn(1);
  slots = () => new Response(null, { status: 503 });
  await expect(signIn(2)).rejects.toThrow();
  expect(await keeps(1)).toBe(true);
});

it('keeps the browser\'s key and says so when neither key opens the copy', async () => {
  await signIn(1);
  wrapped = await sealed(3);
  await expect(signIn(2)).rejects.toMatchObject({ name: 'CalendarKeyMismatch' });
  expect(session.fresh).toBeUndefined();
  expect(await keeps(1)).toBe(true);
  // Without a sign-in the page asks for one: it brings the newer key.
  await expect(reload()).rejects.toThrow('Sign in with your encryption key');
});

it('says so in a browser that has no other key', async () => {
  await expect(signIn(2)).rejects.toMatchObject({ name: 'CalendarKeyMismatch' });
  expect(sent).toHaveLength(0);
});

it('exports with the old key and offers nothing', async () => {
  await signIn(1);
  identity.exportOnly = true;
  await signIn(2);
  expect(session.identity).toBeDefined();
  expect(session.fresh).toBeUndefined();
  expect(await keeps(1)).toBe(true);
});

it('a sign-in that brings no key opens with the one this browser has, and deletes nothing', async () => {
  await signIn(1);
  identity.delivers = false;
  await signIn(1);
  expect(session.identity).toBeDefined();
  expect(await keeps(1)).toBe(true);
  expect(kept.seeds.size).toBe(0);
  kept.kek = undefined;
  await expect(signIn(1)).rejects.toThrow('not delivered');
});
