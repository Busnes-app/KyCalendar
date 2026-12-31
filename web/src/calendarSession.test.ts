import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { CalendarSession } from './calendarSession';
import { liveCalendarSession, SessionRestored } from './calendarHandoff';
import { wipeCalendarAccount } from './calendarWasm';
import { KeyringError, loadCachedKek, type CachedKek } from './ky-ui/keyring';

const store = vi.hoisted(() => ({ deleteKek: vi.fn(), purgeSeeds: vi.fn() }));
vi.mock('./calendarHandoff', async importActual => ({ ...await importActual<typeof import('./calendarHandoff')>(), liveCalendarSession: vi.fn() }));
vi.mock('./calendarWasm', () => ({ wipeCalendarAccount: vi.fn() }));
vi.mock('./ky-ui/keyring', async importActual => ({
  ...await importActual<typeof import('./ky-ui/keyring')>(), openKeyringStore: () => store, loadCachedKek: vi.fn(),
}));
const key = { scope: ['https://id.example', 'customer', 'subject', 'kycalendar'], key_version: 1, keyring_version: 'version' } as CachedKek;
const row = { accountID: 'account', orgID: 'customer', subject: 'subject', proofBinding: 'a'.repeat(64) };
const epochKey = 'ky-calendar-revocation-epoch';
let s: CalendarSession;
const locked = vi.fn<() => void>();
beforeEach(async () => {
  vi.useFakeTimers();
  localStorage.clear();
  vi.mocked(liveCalendarSession).mockResolvedValue(row);
  vi.mocked(loadCachedKek).mockResolvedValue(key);

  s = new CalendarSession(locked);
  await s.start(row.accountID);
  s.use(key);
});
afterEach(() => { s.close(); vi.useRealTimers(); vi.resetAllMocks(); });
it('wipes before the next key operation when the other tab advances the epoch', async () => {
  localStorage.setItem(epochKey, '1');
  await expect(s.guard()).rejects.toThrow();
  expect(locked).toHaveBeenCalledOnce();
  expect(wipeCalendarAccount).toHaveBeenCalledOnce();
  expect(loadCachedKek).not.toHaveBeenCalled();
});
it('clears a live tab immediately on a storage clear', () => {
  window.dispatchEvent(new StorageEvent('storage', { key: null, storageArea: localStorage }));
  expect(s.lifetime.signal.aborted).toBe(true);
  expect(wipeCalendarAccount).toHaveBeenCalledOnce();
});
it('blocks an operation after a minute offline and broadcasts a subsequent session revocation', async () => {
  vi.setSystemTime(Date.now() + 60_001);
  vi.mocked(liveCalendarSession).mockRejectedValueOnce(new TypeError('offline'));
  await expect(s.guard()).rejects.toThrow('offline');
  vi.mocked(liveCalendarSession).mockRejectedValueOnce(new KeyringError('binding_expired'));
  await expect(s.guard()).rejects.toThrow();
  expect(s.lifetime.signal.aborted).toBe(true);
  expect(localStorage.getItem(epochKey)).toBe('1');
  expect(store.deleteKek).toHaveBeenCalledOnce();
});
const keyStays = () => {
  expect(locked).toHaveBeenCalledOnce();
  expect(s.lifetime.signal.aborted).toBe(true);
  expect(wipeCalendarAccount).toHaveBeenCalledOnce();
  expect(store.deleteKek).not.toHaveBeenCalled();
  expect(localStorage.getItem(epochKey)).toBeNull(); // no other tab is told to wipe
};
it('locks this tab and keeps the key after a restore of KyIdentity', async () => {
  vi.setSystemTime(Date.now() + 60_001);
  vi.mocked(liveCalendarSession).mockRejectedValueOnce(new SessionRestored());
  await expect(s.guard()).rejects.toThrow('Calendar session unavailable.');
  keyStays();
});
it('keeps the key when any request hears of the restore first', () => {
  window.dispatchEvent(new Event('ky-calendar-session-restored'));
  keyStays();
});
it('keeps the key when the page starts after the restore, and deletes it once the server says revoked', async () => {
  s.close();
  vi.mocked(wipeCalendarAccount).mockClear();
  s = new CalendarSession(locked);
  vi.mocked(liveCalendarSession).mockRejectedValueOnce(new SessionRestored());
  await expect(s.start(row.accountID)).rejects.toThrow('Calendar session unavailable.');
  keyStays();
  s = new CalendarSession(locked);
  vi.mocked(liveCalendarSession).mockRejectedValueOnce(new KeyringError('binding_expired'));
  await expect(s.start(row.accountID)).rejects.toThrow();
  expect(store.deleteKek).toHaveBeenCalledOnce();
  expect(localStorage.getItem(epochKey)).toBe('1');
});
it('refuses a missing cached key before use', async () => {
  vi.mocked(loadCachedKek).mockResolvedValue(null);
  await expect(s.guard()).rejects.toThrow();
  expect(wipeCalendarAccount).toHaveBeenCalledOnce();
});
