import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { CalendarSession } from './calendarSession';
import { liveCalendarSession } from './calendarHandoff';
import { loadCachedKek, type CachedKek } from './ky-ui/keyring';

const store = vi.hoisted(() => ({ deleteKek: vi.fn(), purgeSeeds: vi.fn() }));
vi.mock('./calendarHandoff', async importActual => ({ ...await importActual<typeof import('./calendarHandoff')>(), liveCalendarSession: vi.fn() }));
vi.mock('./calendarWasm', () => ({ wipeCalendarAccount: vi.fn() }));
vi.mock('./ky-ui/keyring', async importActual => ({
  ...await importActual<typeof import('./ky-ui/keyring')>(), openKeyringStore: () => store, loadCachedKek: vi.fn(),
}));
const key = { scope: ['https://id.example', 'customer', 'subject', 'kycalendar'], key_version: 1, keyring_version: 'v' } as CachedKek;
const old = { accountID: 'account', orgID: 'customer', subject: 'subject', proofBinding: 'a'.repeat(64) };
const epochKey = 'ky-calendar-revocation-epoch';
let stale: CalendarSession;
let locked: ReturnType<typeof vi.fn<() => void>>;
beforeEach(async () => {
  localStorage.clear();
  vi.mocked(liveCalendarSession).mockResolvedValue(old);
  vi.mocked(loadCachedKek).mockResolvedValue(key);
  locked = vi.fn<() => void>();
  stale = new CalendarSession(locked);
  await stale.start(old.accountID);
  stale.use(key);
});
afterEach(() => { stale.close(); vi.resetAllMocks(); });

it('a stale tab that finds a newer sign-in for the same person locks only itself', async () => {
  vi.mocked(liveCalendarSession).mockResolvedValue({ ...old, proofBinding: 'b'.repeat(64) });
  const before = localStorage.getItem(epochKey);
  await expect(stale.guard(true)).rejects.toThrow('Calendar session changed.');
  expect(locked).toHaveBeenCalledOnce();
  expect(stale.lifetime.signal.aborted).toBe(true);
  expect(localStorage.getItem(epochKey)).toBe(before); // the fresh tab keeps running
  expect(store.deleteKek).not.toHaveBeenCalled();       // and keeps its key
});

it.each([['account', { accountID: 'other' }], ['org', { orgID: 'other' }], ['subject', { subject: 'other' }]])(
  'a different %s still revokes every tab and the stored key', async (_name, change) => {
    vi.mocked(liveCalendarSession).mockResolvedValue({ ...old, proofBinding: 'b'.repeat(64), ...change });
    const before = localStorage.getItem(epochKey);
    await expect(stale.guard(true)).rejects.toThrow('Calendar session changed.');
    expect(localStorage.getItem(epochKey)).not.toBe(before);
    expect(store.deleteKek).toHaveBeenCalledOnce();
  });

it('signing out from a tab that already locked itself still clears the shared key', async () => {
  vi.mocked(liveCalendarSession).mockResolvedValue({ ...old, proofBinding: 'b'.repeat(64) });
  await expect(stale.guard(true)).rejects.toThrow('Calendar session changed.');
  const before = localStorage.getItem(epochKey);
  await stale.revoke();
  expect(localStorage.getItem(epochKey)).not.toBe(before);
  expect(store.deleteKek).toHaveBeenCalledOnce();
  expect(store.purgeSeeds).toHaveBeenCalledOnce();
});

it.each([['keyring_version', { keyring_version: 'newer' }], ['key_version', { key_version: 2 }]])(
  'a tab that finds another tab\'s newer key (%s) locks only itself', async (_name, change) => {
    vi.mocked(loadCachedKek).mockResolvedValue({ ...key, ...change });
    const before = localStorage.getItem(epochKey);
    await expect(stale.guard()).rejects.toThrow('Calendar key changed.');
    expect(locked).toHaveBeenCalledOnce();
    expect(localStorage.getItem(epochKey)).toBe(before);
    expect(store.deleteKek).not.toHaveBeenCalled(); // it may be the only one that opens the calendar
  });

it('a tab that puts its own new key in the old one\'s place goes on', async () => {
  const fresh = { ...key, keyring_version: 'newer' } as CachedKek;
  stale.fresh = fresh;
  vi.mocked(loadCachedKek).mockResolvedValue(fresh);
  await stale.guard();
  expect(locked).not.toHaveBeenCalled();
});

it('a tab whose key is gone still revokes', async () => {
  vi.mocked(loadCachedKek).mockResolvedValue(null);
  await expect(stale.guard()).rejects.toThrow('Calendar key changed.');
  expect(store.deleteKek).toHaveBeenCalledOnce();
});
