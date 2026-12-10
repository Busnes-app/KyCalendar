import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

afterEach(() => { cleanup(); vi.doUnmock('../brand'); vi.resetModules(); });

const everyday = { display_name: 'Walter', username: 'walter', role: 'user', sso_provider: 'oidc' };
const admin = { display_name: 'Administrator', username: 'admin', role: 'admin', sso_provider: 'oidc' };

async function load(profile: 'ky' | 'krotri') {
  vi.resetModules();
  if (profile === 'krotri') {
    vi.doMock('../brand', async (importOriginal) => ({
      ...(await importOriginal<typeof import('../brand')>()),
      profile: 'krotri' as const,
    }));
  }
  const [{ AppHeader }, { PersonalSettings }] = await Promise.all([
    import('./AppHeader'),
    import('../pages/PersonalSettings'),
  ]);
  return { AppHeader, PersonalSettings };
}

describe.each(['ky', 'krotri'] as const)('user role display (%s profile)', (profile) => {
  it('hides the Everyday account role line in AppHeader only on Krotri', async () => {
    const { AppHeader } = await load(profile);
    const { container, rerender } = render(
      <AppHeader appName="KyCalendar" activeTab="calendar" onTabChange={() => {}} user={everyday} onLogout={() => {}} />,
    );
    expect(container.querySelector('.ky-user-name')?.textContent).toBe('Walter');
    if (profile === 'krotri') {
      expect(container.querySelector('.ky-user-role')).toBeNull();
      expect(screen.queryByText(/everyday account/i)).toBeNull();
    } else {
      expect(container.querySelector('.ky-user-role')?.textContent).toBe('Everyday account');
    }

    rerender(
      <AppHeader appName="KyCalendar" activeTab="dashboard" onTabChange={() => {}} user={admin} onLogout={() => {}} />,
    );
    expect(container.querySelector('.ky-user-name')?.textContent).toBe('admin');
    expect(container.querySelector('.ky-user-role')?.textContent).toBe('Administrator');
  });

  it('hides the Everyday account role row in PersonalSettings only on Krotri', async () => {
    const { PersonalSettings } = await load(profile);
    const { container, rerender } = render(
      <PersonalSettings section="account" user={everyday} onPasswordChanged={() => {}} />,
    );
    if (profile === 'krotri') {
      expect(screen.queryByText(/everyday account/i)).toBeNull();
      expect([...container.querySelectorAll('dt')].map((el) => el.textContent)).not.toContain('Role');
    } else {
      expect(screen.getByText('Everyday account')).toBeTruthy();
      expect([...container.querySelectorAll('dt')].map((el) => el.textContent)).toContain('Role');
    }

    rerender(<PersonalSettings section="account" user={admin} onPasswordChanged={() => {}} />);
    expect(screen.getByText('Administrator')).toBeTruthy();
    expect([...container.querySelectorAll('dt')].map((el) => el.textContent)).toContain('Role');
  });
});
