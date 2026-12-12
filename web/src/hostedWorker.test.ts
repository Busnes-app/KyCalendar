import { afterEach, expect, it, vi } from 'vitest';
import { assertWorkerFree } from './hostedWorker';

afterEach(() => {
  vi.unstubAllGlobals();
  history.replaceState(null, '', '/');
});

it('refuses an operation while an unregistered worker controls the document', async () => {
  history.replaceState(null, '', '/?flow=1#extra=1&kh=fixture');
  vi.stubGlobal('navigator', { serviceWorker: { controller: {}, getRegistrations: async () => [] } });
  await expect(assertWorkerFree()).rejects.toThrow('Clear site data');
  expect(location.hash).toBe('');
  expect(location.search).toBe('?flow=1');
});

it('refuses an operation while registration is pending or cannot be checked', async () => {
  const getRegistrations = vi.fn().mockResolvedValueOnce([{}]).mockRejectedValueOnce(new Error('denied')).mockResolvedValueOnce([]);
  vi.stubGlobal('navigator', { serviceWorker: { controller: null, getRegistrations } });
  await expect(assertWorkerFree()).rejects.toThrow();
  await expect(assertWorkerFree()).rejects.toThrow();
  await expect(assertWorkerFree()).resolves.toBeUndefined();
});
