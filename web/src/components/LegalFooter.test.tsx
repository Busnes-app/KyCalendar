import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

afterEach(() => { cleanup(); vi.doUnmock('../ky-ui/brand-build.json'); vi.resetModules(); });

it.each(['ky', 'krotri'])('renders only the %s build footer, with safe external links', async profile => {
  vi.resetModules();
  if (profile === 'krotri') vi.doMock('../ky-ui/brand-build.json', async () => ({ default: (await import('../ky-ui/brand-build-krotri.json')).default }));
  const { LegalFooter } = await import('./LegalFooter');
  const { container } = render(<LegalFooter />);
  const links = screen.queryAllByRole('link');
  const line = container.querySelector('.ky-legal-line');
  if (profile === 'ky') {
    expect(line?.textContent).toBe('Built on Ky Technologies.');
    expect(links).toHaveLength(0);
    expect(screen.queryByRole('note')).toBeNull();
  } else {
    expect(line?.textContent).toBe('Krotri, built on Ky Technologies.');
    expect(screen.getByRole('note').textContent).toBe("Code not verified: you're trusting Krotri's server for this page.");
    expect(screen.getByRole('note').className).toBe('ky-code-notice');
    expect(links.map(link => [link.textContent, link.getAttribute('href')])).toEqual([
      ['EULA', 'https://krotri.com/eula.html'], ['Privacy Policy', 'https://krotri.com/privacy.html'],
    ]);
    for (const link of links) {
      expect(link.getAttribute('target')).toBe('_blank');
      expect(link.getAttribute('rel')).toBe('noopener noreferrer');
    }
    expect(container.querySelector('footer')?.firstElementChild?.className).toBe('ky-legal-links');
  }
});
