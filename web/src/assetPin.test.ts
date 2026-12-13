import { afterEach, expect, it, vi } from 'vitest';
import { checkedWasm } from './assetPin';

afterEach(() => vi.unstubAllGlobals());

it('releases exactly the pinned bytes and refuses a change or a missing pin', async () => {
  const { webcrypto } = await vi.importActual<{ webcrypto: Crypto }>('node:crypto');
  vi.stubGlobal('crypto', webcrypto);
  const bytes = new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0]);
  const pin = 'sha384-okyHV17AgVkZ4iL9gMeELR7Q1ISxRPcAHorFgvPJr/8CqM+btjXngbzNX3HOpqc/';
  expect(await checkedWasm(bytes.buffer, pin)).toBe(bytes.buffer);
  await expect(checkedWasm(bytes.buffer, '')).rejects.toThrow('integrity check');
  bytes[7] ^= 1;
  await expect(checkedWasm(bytes.buffer, pin)).rejects.toThrow('integrity check');
});
