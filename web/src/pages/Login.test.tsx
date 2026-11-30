import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('../components/CaptchaWidget', () => ({ CaptchaWidget: () => null }));

import { Login } from './Login';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); document.cookie = 'ky_csrf=; Max-Age=0'; });

describe('Login', () => {
  it('keeps the original password form when no provider is configured', () => {
    render(<Login appName="Cal" onSuccess={() => {}} />);
    expect(screen.getByLabelText('Username')).toBeTruthy();
    expect(screen.getByLabelText('Password')).toBeTruthy();
    expect(screen.queryByLabelText('Email')).toBeNull();
    expect(screen.queryByRole('link', { name: /Continue with/ })).toBeNull();
  });

  it('keeps manual SSO available when an older issuer cannot do email routing', () => {
    render(<Login appName="Cal" onSuccess={() => {}} signinName="Acme" emailFirst={false} />);
    expect(screen.queryByLabelText('Email')).toBeNull();
    expect(screen.getByLabelText('Password')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Continue with Acme' }).getAttribute('href')).toMatch(/^\/api\/sso\/kysignon\/login\?/);
  });

  it('routes a suite email to the existing SSO start, then lets a local user choose a password', async () => {
    document.cookie = 'ky_csrf=pre-session-token';
    const calls: { url: string; body: unknown; csrf: string | null }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push({ url: String(input), body: init?.body, csrf: new Headers(init?.headers).get('X-CSRF-Token') });
      return Response.json({ method: 'sso' });
    }));
    render(<Login appName="Cal" onSuccess={() => {}} signinName="<b>Acme</b>" stepUp />);
    expect(screen.queryByLabelText('Password')).toBeNull();
    fireEvent.change(screen.getByLabelText('Email'), { target: { value: 'a+test@suite.example' } });
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    const link = await screen.findByRole('link', { name: 'Continue with <b>Acme</b>' });
    const url = new URL(link.getAttribute('href') ?? '', location.href);
    expect(url.pathname).toBe('/api/sso/kysignon/login');
    expect(url.searchParams.get('login_hint')).toBe('a+test@suite.example');
    expect(url.searchParams.get('step_up')).toBe('1');
    expect(calls).toEqual([{ url: '/api/auth/signin-route', body: '{"email":"a+test@suite.example"}', csrf: 'pre-session-token' }]);
    fireEvent.click(screen.getByRole('button', { name: 'Use a password instead' }));
    expect(screen.getByLabelText('Username')).toBeTruthy();
    expect(screen.getByLabelText('Password')).toBeTruthy();
  });

  it('shows the password prompt directly for a non-SSO domain', async () => {
    document.cookie = 'ky_csrf=pre-session-token';
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ method: 'password' })));
    render(<Login appName="Cal" onSuccess={() => {}} signinName="Acme" />);
    fireEvent.change(screen.getByLabelText('Email'), { target: { value: 'a@other.example' } });
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByLabelText('Password')).toBeTruthy();
  });

  it('ends with the brand line, naming busnes.app LLC only where it operates the install', () => {
    const { container, rerender } = render(<Login appName="Zentri Calendar" onSuccess={() => {}} />);
    const legal = () => container.querySelector('.ky-auth-body > :last-child');
    expect(legal()?.className).toBe('ky-auth-legal');
    expect(legal()?.textContent).toBe('Built on Ky Technologies.');
    rerender(<Login appName="Zentri Calendar" operated onSuccess={() => {}} />);
    expect(legal()?.textContent).toBe('Operated by busnes.app LLC and built on Ky Technologies.');
  });

  it('names its fields and carries KyCalendar copy, not the template', () => {
    render(<Login appName="KyCalendar" onSuccess={() => {}} notice="Password changed. Sign in with your new password." />);
    expect(screen.getByLabelText('Username')).toBeTruthy();
    expect(screen.getByLabelText('Password')).toBeTruthy();
    expect(screen.getByRole('status').textContent).toMatch(/Password changed/);
    expect(document.body.textContent).not.toMatch(/Mobile First|Base Platform/);
  });

  it('sends the pre-session CSRF token, fetching one first when the browser has none', async () => {
    const sent: [string, string | null][] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      sent.push([String(input), new Headers(init?.headers).get('X-CSRF-Token')]);
      if (String(input) === '/api/auth/me') {
        document.cookie = 'ky_csrf=pre-session-token';
        return new Response(JSON.stringify({ authenticated: false }), { status: 200 });
      }
      return new Response(JSON.stringify({ authenticated: true, user: {} }), { status: 200 });
    }));
    render(<Login appName="Cal" onSuccess={() => {}} />);
    fireEvent.change(screen.getByLabelText('Username'), { target: { value: 'alice' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'pw' } });
    fireEvent.submit(screen.getByLabelText('Username').closest('form')!);
    await waitFor(() => expect(sent).toHaveLength(2));
    expect(sent).toEqual([
      ['/api/auth/me', null],
      ['/api/auth/login', 'pre-session-token'],
    ]);
  });
});
