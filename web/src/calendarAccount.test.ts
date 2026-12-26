import { afterEach, expect, it, vi } from 'vitest';
import { openCalendarAccount } from './calendarAccount';
import { calendarCrypto } from './calendarWasm';
import { openEnvelope, sealEnvelope, type CachedKek } from './ky-ui/keyring';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { enrollmentIdentity: vi.fn(async () => new Uint8Array(32).fill(7)), enrollmentRequest: vi.fn(), unlockAccount: vi.fn() },
  wipeCalendarAccount: vi.fn(),
}));
vi.mock('./ky-ui/keyring', () => ({ openEnvelope: vi.fn(), sealEnvelope: vi.fn() }));

afterEach(() => { vi.unstubAllGlobals(); vi.clearAllMocks(); });
const account = { accountID: 'local', orgID: 'customer', email: 'person@example.test' };
const key = { scope: ['https://id.example', 'customer', 'subject', 'kycalendar'], key_version: 1 } as CachedKek;
const allowance = { capability: new Uint8Array(32), code: 'code', pk: 'recipient' };

it.each(['dropped', 'conflict', 'created'])('opens the committed slot after a %s enrollment response', async outcome => {
  let committed = false;
  let writes = 0;
  const payload = new Uint8Array(129).fill(2);
  vi.mocked(sealEnvelope).mockResolvedValue(new Uint8Array([1]));
  vi.mocked(openEnvelope).mockResolvedValue(payload);
  vi.mocked(calendarCrypto.enrollmentRequest).mockResolvedValue(new Uint8Array([1]));
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path.endsWith('/slots')) return Response.json({ slots: committed ? [{
      kind: 'keyring', slot_id: 'keyring', wrapped: 'AQ==', account_wrap: 'Aw==', account_wrap_record: 'BA==', params: 'BQ',
    }] : [] });
    if (path.includes('/chains/pins?')) return Response.json({ records: [{ seq: 1, record: 'Ag==', sealed: 'Aw==', account_key_version: 1 }] });
    if (path.includes('/chains/')) return Response.json({ records: [{ seq: 1, record: 'Ag==' }] });
    if (!path.endsWith('/enroll')) throw new Error('unexpected route');
    writes++;
    committed = true;
    if (outcome === 'dropped') throw new TypeError('connection lost');
    return new Response(null, { status: outcome === 'conflict' ? 409 : 201 });
  }));
  await openCalendarAccount(account, key, allowance, new AbortController().signal, async () => {});
  expect(writes).toBe(1);
  const [, seeds, identity] = vi.mocked(calendarCrypto.enrollmentRequest).mock.calls[0];
  expect([seeds, identity, payload].every(row => row.every(byte => byte === 0))).toBe(true);
  expect(calendarCrypto.unlockAccount).toHaveBeenCalledOnce();
  // Reload after the browser lost the original enrollment identity and capability.
  await openCalendarAccount(account, key, undefined, new AbortController().signal, async () => {});
  expect(writes).toBe(1);
  expect(calendarCrypto.unlockAccount).toHaveBeenCalledTimes(2);
});

it('refuses setup on a failed slot read', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 503 })));
  await expect(openCalendarAccount(account, key, allowance, new AbortController().signal, async () => {})).rejects.toThrow();
  expect(calendarCrypto.enrollmentRequest).not.toHaveBeenCalled();
});

it('makes no keys for somebody without an address, however they signed in', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ slots: [] })));
  for (const leave of [allowance, undefined]) {
    await expect(openCalendarAccount({ ...account, email: '' }, key, leave, new AbortController().signal, async () => {})).rejects.toThrow('address');
  }
  expect(calendarCrypto.enrollmentIdentity).not.toHaveBeenCalled();
  expect(fetch).toHaveBeenCalledTimes(2);
});
