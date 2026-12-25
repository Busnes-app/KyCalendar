/// <reference types="node" />
import { webcrypto } from 'node:crypto';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { pendingHandoffKey } from './calendarLogin';
import { CalendarSession } from './calendarSession';
import { captureCalendarHandoff, unlockCalendar } from './calendarUnlock';
import { encodeBytes, type CachedKek, type SeedRow } from './ky-ui/keyring';

// The browser's store, which outlives a page.
const kept = vi.hoisted(() => ({ kek: undefined as unknown, seeds: new Map<string, unknown>(), puts: 0 }));
vi.mock('./ky-ui/keyring', async importActual => ({
  ...await importActual<typeof import('./ky-ui/keyring')>(),
  openKeyringStore: () => ({
    putSeed: async (row: SeedRow) => { kept.seeds.set(row.keyring_pk, row); },
    getSeed: async (pk: string) => kept.seeds.get(pk), deleteSeed: async (pk: string) => { kept.seeds.delete(pk); },
    purgeSeeds: async () => { kept.seeds.clear(); },
    putKek: async (row: CachedKek) => { kept.kek = row; kept.puts++; },
    getKek: async () => kept.kek, deleteKek: async () => { kept.kek = undefined; },
  }),
}));
vi.mock('./calendarWasm', () => ({
  calendarXWing: { open: async () => new Uint8Array(32).fill(8) }, wipeCalendarAccount: vi.fn(),
}));
vi.mock('./calendarAccount', async importActual => ({
  ...await importActual<typeof import('./calendarAccount')>(),
  isCalendarSetUp: async () => true,
  openCalendarAccount: async (_a: unknown, _k: unknown, _c: unknown, _s: unknown, check: () => Promise<void>) => {
    await check();
    return { safetyNumber: '', defaultCalendarID: 'personal' };
  },
}));

const issuer = 'https://id.example';
const user = { id: 'account', email: 'a@example.org' };
let exportOnly = true;
let session: CalendarSession;

beforeEach(async () => {
  vi.stubGlobal('crypto', webcrypto);
  const some = await webcrypto.subtle.importKey('raw', new Uint8Array(32), 'HKDF', false, ['deriveKey']);
  vi.stubGlobal('CryptoKey', some.constructor); // jsdom has none, and the cache checks for it
  localStorage.clear();
  kept.kek = undefined;
  kept.puts = 0;
  exportOnly = true;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => Response.json(String(url).endsWith('/keyring-binding')
    ? { issuer, org_id: 'org-a', user_id: 'member', client_id: 'kycalendar', code: 'code', nonce: 'nonce', keyring_pk: 'pk',
      redirect_uri: location.origin + '/api/sso/kysignon/callback', handoff_expected: true, delivered: !exportOnly, export_only: exportOnly }
    : { account_id: user.id, org_id: 'org-a', subject: 'member', proof_binding: 'a'.repeat(64) })));
});
afterEach(() => { session.close(); vi.unstubAllGlobals(); });

/** The page that the sign-in returns to. */
async function returned() {
  const packet = new Uint8Array(1169);
  packet[0] = 1;
  kept.seeds.set('pk', { seed: new Uint8Array(32).fill(3), expiresAt: Date.now() + 60_000, keyring_pk: 'pk' });
  sessionStorage.setItem(pendingHandoffKey, '1');
  location.hash = `#kh=${encodeBytes(packet)}&kh_kv=1&kh_pk=xwing%3A1&kh_rv=891e7472-6f51-4579-8fe8-d1f0280be898`;
  captureCalendarHandoff();
  session = new CalendarSession(vi.fn());
  await unlockCalendar(session, user, issuer);
}

it('an export in a browser without the key works and leaves none behind, so a reload has to sign in again', async () => {
  await returned();
  await session.guard();
  await session.guard(true);
  expect(kept).toMatchObject({ kek: undefined, puts: 0 });
  expect(kept.seeds.size).toBe(0);
  session.close(); // a closed or reloaded page says nothing to the browser
  session = new CalendarSession(vi.fn());
  await expect(unlockCalendar(session, user, issuer)).rejects.toThrow('Sign in with your encryption key');
});

it('a sign-out in another tab ends such an export too', async () => {
  await returned();
  localStorage.setItem('ky-calendar-revocation-epoch', '9');
  await expect(session.guard()).rejects.toThrow('Calendar locked.');
});

it('a browser that has the key keeps it through an export', async () => {
  exportOnly = false;
  await returned();
  expect(kept.kek).toBeDefined();
  session.close();
  exportOnly = true;
  await returned();
  await session.guard();
  expect(kept.kek).toBeDefined();
});
