import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

// theme.ts applies the saved choice on import, so each case imports it afresh.
async function page(saved: string | null) {
  vi.resetModules();
  localStorage.clear();
  if (saved !== null) localStorage.setItem('ky_theme', saved);
  const { Appearance } = await import('./Appearance');
  render(<Appearance />);
}
const root = document.documentElement;
const radio = (pair: string, mode: RegExp) =>
  within(screen.getByRole('group', { name: pair })).getByRole('radio', { name: mode }) as HTMLInputElement;

describe('Appearance', () => {
  beforeEach(() => { delete root.dataset.theme; root.removeAttribute('style'); });

  it('offers six pairs with Match system, Light and Dark, Busnes Match system checked by default', async () => {
    await page(null);
    expect(screen.getByRole('group', { name: 'Theme' })).toBeTruthy();
    for (const pair of ['Busnes', 'Matter', 'Keystone', 'Forest', 'Damson', 'Nord']) {
      expect(within(screen.getByRole('group', { name: pair })).getAllByRole('radio').map(r => r.closest('label')?.textContent)).toEqual(['Match system', 'Light', 'Dark']);
    }
    expect(screen.getAllByRole('radio')).toHaveLength(18);
    expect(screen.getAllByRole('radio').filter(r => (r as HTMLInputElement).checked)).toEqual([radio('Busnes', /^Match system/)]);
    expect(document.querySelector('.ky-appearance [style]')).toBeNull();
    expect(screen.queryByRole('group', { name: 'Heather' })).toBeNull();
  });

  it('keeps an earlier saved half ID as a fixed mode and applies its palette', async () => {
    await page('nord');
    expect(radio('Nord', /^Dark/).checked).toBe(true);
    expect(root.dataset.theme).toBe('nord');
    expect(root.style.getPropertyValue('--line-strong')).toBe('#5e81ac');
    expect(localStorage.getItem('ky_theme')).toBe('nord');
  });

  it('saves a fixed half, then a pair following the OS, then clears colours for Busnes', async () => {
    await page(null);
    fireEvent.click(radio('Keystone', /^Dark/));
    expect(localStorage.getItem('ky_theme')).toBe('keystone-dark');
    expect(root.dataset.theme).toBe('keystone-dark');
    expect(root.style.getPropertyValue('--bg')).toBe('#13141f');
    fireEvent.click(radio('Keystone', /^Match system/));
    expect(localStorage.getItem('ky_theme')).toBe('keystone-pair');
    expect(root.dataset.theme).toBe('keystone-light');
    expect(radio('Keystone', /^Match system/).checked).toBe(true);
    fireEvent.click(radio('Busnes', /^Light/));
    expect(localStorage.getItem('ky_theme')).toBe('busnes-light');
    expect(root.dataset.theme).toBe('busnes-light');
    expect(root.style.getPropertyValue('--bg')).toBe('');
    expect(root.style.colorScheme).toBe('light');
  });

  it('resolves aliases to their half: patina (retired Patina Ky) is Damson Dark, Paper Clean is Nord Light', async () => {
    await page('patina');
    expect(radio('Damson', /^Dark/).checked).toBe(true);
    expect(root.style.getPropertyValue('--ink-strong')).toBe('#f2f0f7');
    cleanup();
    await page('Paper Clean');
    expect(radio('Nord', /^Light/).checked).toBe(true);
    expect(root.style.getPropertyValue('--bg')).toBe('#eceff4');
  });

  it('resets a removed saved ID to Busnes following the OS', async () => {
    await page('sky');
    expect(radio('Busnes', /^Match system/).checked).toBe(true);
    expect(root.dataset.theme).toBe('busnes-light');
    expect(root.style.getPropertyValue('--bg')).toBe('');
  });

  it('moves a saved Ocean or Ky choice to its replacement and saves it', async () => {
    for (const [saved, id, pair, mode] of [
      ['white-cliffs', 'keystone-light', 'Keystone', /^Light/], ['ocean', 'keystone-dark', 'Keystone', /^Dark/],
      ['Ocean', 'keystone-dark', 'Keystone', /^Dark/], ['ocean-pair', 'keystone-pair', 'Keystone', /^Match system/],
      ['polished-ky', 'damson-light', 'Damson', /^Light/], ['patina-ky', 'damson-dark', 'Damson', /^Dark/],
      ['ky-pair', 'damson-pair', 'Damson', /^Match system/],
    ] as const) {
      await page(saved);
      expect(localStorage.getItem('ky_theme')).toBe(id);
      expect(radio(pair, mode).checked).toBe(true);
      cleanup();
    }
  });

  it('treats a saved Heather choice as no choice in a Ky build', async () => {
    await page('heather-pair');
    expect(radio('Busnes', /^Match system/).checked).toBe(true);
    expect(root.dataset.theme).toBe('busnes-light');
    expect(root.style.getPropertyValue('--bg')).toBe('');
  });

  it('in a Krotri build offers Heather instead of Busnes and starts on it without saving', async () => {
    vi.doMock('../brand', async (original: () => Promise<object>) => ({ ...(await original()), profile: 'krotri' }));
    vi.doMock('../ky-ui/brand-build.json', async () => ({ default: (await import('../ky-ui/brand-build-krotri.json')).default }));
    try {
      await page(null);
      expect([...document.querySelectorAll('.appearance-pair-name')].map(h => h.textContent))
        .toEqual(['Heather', 'Matter', 'Keystone', 'Forest', 'Damson', 'Nord']);
      expect(screen.getAllByRole('radio').filter(r => (r as HTMLInputElement).checked)).toEqual([radio('Heather', /^Match system/)]);
      expect(root.dataset.theme).toBe('heather-light');
      expect(localStorage.getItem('ky_theme')).toBeNull();
      // Busnes is not offered in Krotri, so a saved Busnes or Match system choice starts on Heather too.
      for (const saved of ['system', 'busnes-light']) {
        cleanup();
        await page(saved);
        expect(screen.getAllByRole('radio').filter(r => (r as HTMLInputElement).checked)).toEqual([radio('Heather', /^Match system/)]);
        expect(root.dataset.theme).toBe('heather-light');
        expect(localStorage.getItem('ky_theme')).toBe(saved);
      }
    } finally {
      vi.doUnmock('../brand');
      vi.doUnmock('../ky-ui/brand-build.json');
    }
  });

  it('re-resolves a saved pair when the OS scheme changes', async () => {
    const media = Object.assign(new EventTarget(), { matches: false });
    vi.stubGlobal('matchMedia', () => media);
    await page('forest-pair');
    expect(radio('Forest', /^Match system/).checked).toBe(true);
    expect(root.dataset.theme).toBe('forest-light');
    media.matches = true;
    media.dispatchEvent(new Event('change'));
    expect(root.dataset.theme).toBe('forest');
    expect(root.style.getPropertyValue('--bg')).toBe('#142018');
    expect(localStorage.getItem('ky_theme')).toBe('forest-pair');
  });
});
