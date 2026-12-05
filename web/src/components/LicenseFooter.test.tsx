import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
// These assertions name the hosted (Krotri) products; brand.test.ts covers the public Ky profile.
vi.mock('../ky-ui/brand.json', async () => ({ default: (await import('../ky-ui/brand-krotri.json')).default }));
import { LicenseFooter } from './LicenseFooter';
import mitLicenseText from '../mit.txt?raw';

afterEach(cleanup);

describe('LicenseFooter', () => {
  it('opens the About window with the licence and version', () => {
    render(<LicenseFooter version="1.2.3" />);
    const dialog = screen.getByRole('dialog', { hidden: true });
    expect(dialog.hasAttribute('open')).toBe(false);
    fireEvent.click(screen.getByRole('button', { name: /MIT License/ }));
    expect(dialog.hasAttribute('open')).toBe(true);
    expect(screen.getByText('v1.2.3')).toBeTruthy();
    expect((screen.getByLabelText('MIT License') as HTMLTextAreaElement).value).toBe(mitLicenseText);
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(dialog.hasAttribute('open')).toBe(false);
  });

  it('shows the brand line, naming busnes.app LLC only where it operates the install', () => {
    const { rerender } = render(<LicenseFooter />);
    expect(screen.getByRole('dialog', { hidden: true }).getAttribute('aria-label')).toBe('About Krotri Calendar');
    expect(screen.getByText('Built on Ky Technologies.')).toBeTruthy();
    expect(screen.queryByText(/busnes\.app LLC/)).toBeNull();
    rerender(<LicenseFooter operated />);
    expect(screen.getByRole('dialog', { hidden: true }).textContent).toContain('Krotri is operated by busnes.app LLC. Built on Ky Technologies.');
  });

  it('shows no version badge without a version', () => {
    render(<LicenseFooter />);
    fireEvent.click(screen.getByRole('button', { name: /MIT License/ }));
    expect(screen.queryByText(/^v\d/)).toBeNull();
  });
});
