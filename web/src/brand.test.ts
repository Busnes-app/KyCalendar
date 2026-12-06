import { describe, expect, it } from 'vitest';
import { brandLine, names } from './brand';
import { THEME_CHOICES } from './theme';

// The default (public) build is Ky; only KY_BRAND=krotri at build selects Krotri.
describe('Ky profile', () => {
  it('names the Ky products and never the operator', () => {
    expect(names).toEqual({ calendar: 'KyCalendar', mail: 'KyPost', drive: 'KyDrive', chat: 'KyMessages', account: 'KyIdentity' });
    expect(brandLine(true)).toBe('Built on Ky Technologies.');
    expect(brandLine(false)).toBe('Built on Ky Technologies.');
  });

  it('never offers Heather', () => {
    expect(THEME_CHOICES.map(({ pair }) => pair.name)).toEqual(['Busnes', 'Matter', 'Keystone', 'Forest', 'Damson', 'Nord']);
  });
});
