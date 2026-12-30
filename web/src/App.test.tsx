import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
// These assertions name the hosted (Krotri) products; brand.test.ts covers the public Ky profile.
vi.mock('./ky-ui/brand.json', async () => ({ default: (await import('./ky-ui/brand-krotri.json')).default }));
vi.mock('./ky-ui/brand-build.json', async () => ({ default: (await import('./ky-ui/brand-build-krotri.json')).default }));

vi.mock('@fullcalendar/react', () => ({ default: () => <div data-testid="fullcalendar" /> }));
const dashboard = vi.hoisted(() => ({ renders: 0 }));
vi.mock('./pages/Dashboard', () => ({ Dashboard: () => { dashboard.renders++; return <p>Overview</p>; } }));

import { App } from './App';

function signedInAs(role: string, extra = {}) {
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
    const path = String(input).split('?')[0];
    if (path === '/api/auth/me') return new Response(JSON.stringify({ authenticated: true, user: { id: 'u1', username: 'u', role, ...extra } }), { status: 200 });
    if (path === '/api/calendars') return new Response('[]', { status: 200 });
    if (path === '/api/admin/groups') return new Response('{"groups":[],"total":0}', { status: 200 });
    return new Response('{}', { status: 200 });
  });
}

afterEach(() => {
  dashboard.renders = 0;
  history.replaceState(null, '', '/');
  cleanup();
  vi.restoreAllMocks();
});

describe('App landing', () => {
  it('lands everyday users on the calendar', async () => {
    signedInAs('user');
    render(<App />);
    // The calendar page is a lazy chunk; its first import can pass 1s on a loaded machine.
    expect(await screen.findByTestId('fullcalendar', {}, { timeout: 5000 })).toBeTruthy();
    expect(screen.getByRole('button', { name: /Calendar/ })).toBeTruthy();
    expect(dashboard.renders).toBe(0); // no Overview flash before the calendar
  });

  it('shows admins no Calendar item and no calendar page', async () => {
    signedInAs('admin');
    render(<App />);
    await screen.findByRole('navigation', { name: 'Primary' });
    expect(screen.queryByRole('button', { name: /^Calendar$/ })).toBeNull();
    expect(screen.queryByTestId('fullcalendar')).toBeNull();
  });

  it('keeps admin pages from everyday users', async () => {
    signedInAs('user');
    render(<App />);
    const nav = await screen.findByRole('navigation', { name: 'Primary' });
    for (const label of ['Overview', 'People', 'Groups', 'Sign-in', 'Directory & SCIM', 'Backups', 'Settings']) {
      expect(within(nav).queryByRole('button', { name: label })).toBeNull();
    }
  });

  it('opens the Groups page for admins', async () => {
    signedInAs('admin');
    render(<App />);
    const nav = await screen.findByRole('navigation', { name: 'Primary' });
    fireEvent.click(within(nav).getByRole('button', { name: 'Groups' }));
    expect(await screen.findByRole('heading', { name: 'Groups' })).toBeTruthy();
  });

  it('shows the server version from /api/settings in the About window', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      if (path === '/api/auth/me') return new Response(JSON.stringify({ authenticated: true, user: { id: 'u1', username: 'u', role: 'admin' } }), { status: 200 });
      if (path === '/api/settings') return new Response('{"version":"9.8.7"}', { status: 200 });
      return new Response('{}', { status: 200 });
    });
    render(<App />);
    // The sidebar's licence line; phones show a second one at the page end (CSS decides which).
    fireEvent.click((await screen.findAllByRole('button', { name: /MIT License/ }))[0]);
    expect((await screen.findAllByText('v9.8.7')).length).toBeGreaterThan(0);
  });
});

describe('Settings', () => {
  it('keeps personal pages out of the navigation and behind the footer gear', async () => {
    signedInAs('user', { sso_provider: 'local' });
    render(<App />);
    const nav = await screen.findByRole('navigation', { name: 'Primary' });
    expect(within(nav).getAllByRole('button').map((b) => b.textContent)).toEqual(['Calendar', 'Tasks', 'Add']);
    expect(screen.queryByText('Sign out')).toBeNull();
    const gear = screen.getAllByRole('button', { name: 'Settings' })[0];
    fireEvent.click(gear);
    fireEvent.click(within(screen.getByRole('menu', { name: 'Settings' })).getByRole('menuitem', { name: 'Account' }));
    window.dispatchEvent(new HashChangeEvent('hashchange'));
    expect(await screen.findByRole('heading', { level: 1, name: 'Settings' })).toBeTruthy();
    const tabs = screen.getByRole('navigation', { name: 'Settings sections' });
    expect(within(tabs).getAllByRole('link').map((a) => a.textContent)).toEqual(['Account', 'Booking pages', 'Status', 'Appearance']);
    expect(within(tabs).getByRole('link', { name: 'Account' }).getAttribute('aria-current')).toBe('page');
    expect(gear.getAttribute('aria-current')).toBe('page');
    expect(within(nav).getByRole('button', { name: 'Calendar' }).getAttribute('aria-current')).toBeNull();
    expect(screen.queryByRole('heading', { name: /Two-step verification/ })).toBeNull();
  });

  it('sends the old page addresses to their Settings section', async () => {
    for (const [old, section] of [['appearance', 'Appearance'], ['security', 'Account']]) {
      history.replaceState(null, '', `/#/${old}`);
      signedInAs('user');
      render(<App />);
      const tabs = await screen.findByRole('navigation', { name: 'Settings sections' });
      expect(within(tabs).getByRole('link', { name: section }).getAttribute('aria-current')).toBe('page');
      expect(location.hash).toBe(within(tabs).getByRole('link', { name: section }).getAttribute('href'));
      cleanup();
      vi.restoreAllMocks();
    }
  });

  it('gives administrators Account and Appearance, and Server settings in the navigation', async () => {
    history.replaceState(null, '', '/#/settings/booking');
    signedInAs('admin');
    render(<App />);
    const tabs = await screen.findByRole('navigation', { name: 'Settings sections' });
    expect(within(tabs).getAllByRole('link').map((a) => a.textContent)).toEqual(['Account', 'Appearance']);
    expect(within(tabs).getByRole('link', { name: 'Account' }).getAttribute('aria-current')).toBe('page');
    const nav = screen.getByRole('navigation', { name: 'Primary' });
    expect(within(nav).queryByRole('button', { name: 'Settings' })).toBeNull();
    fireEvent.click(within(nav).getByRole('button', { name: 'Server settings' }));
    expect(await screen.findByRole('heading', { level: 1, name: 'Server settings' })).toBeTruthy();
  });
});

describe('App when the organisation stopped', () => {
  it('says so instead of showing a sign-out, and signs in again on request', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => String(input) === '/api/auth/me'
      ? Response.json({ error: 'x', code: 'org_not_active' }, { status: 403 }) : Response.json({}));
    render(<App />);
    expect(await screen.findByText(/isn’t active/)).toBeTruthy();
    expect(screen.queryByLabelText(/password/i)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Sign in again' }));
    expect(await screen.findByLabelText(/password/i)).toBeTruthy();
  });

  it('replaces the open app when a request is refused for it', async () => {
    signedInAs('admin');
    render(<App />);
    await screen.findByRole('navigation', { name: 'Primary' });
    fireEvent(window, new Event('ky-calendar-org-not-active'));
    expect(await screen.findByText(/isn’t active/)).toBeTruthy();
    expect(screen.queryByRole('navigation')).toBeNull();
  });
});

describe('App when the server cannot answer', () => {
  it.each([
    ['a 503', () => new Response('{"error":"unavailable","code":"unavailable"}', { status: 503 })],
    ['a network failure', () => { throw new TypeError('Failed to fetch'); }],
  ])('shows the unavailable state for %s, never the sign-in form, and retries', async (_name, fail) => {
    let down = true;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      if (path === '/api/auth/me') {
        if (down) return fail();
        return new Response(JSON.stringify({ authenticated: true, user: { id: 'u1', username: 'u', role: 'admin' } }), { status: 200 });
      }
      if (path === '/api/admin/groups') return new Response('{"groups":[],"total":0}', { status: 200 });
      return new Response('{}', { status: 200 });
    });
    render(<App />);
    expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
    expect(screen.queryByLabelText(/password/i)).toBeNull();
    expect(screen.queryByRole('button', { name: /sign in/i })).toBeNull();
    // A retry that fails again keeps the view and its button.
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByRole('button', { name: 'Try again' })).toBeTruthy();
    expect(screen.getByText(/temporarily unavailable/)).toBeTruthy();
    down = false;
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByRole('navigation', { name: 'Primary' })).toBeTruthy();
    expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
  });

  it('keeps the view and focus while retrying: the button is aria-disabled, not disabled', async () => {
    let answer: (r: Response) => void = () => {};
    let calls = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      if (path !== '/api/auth/me') return new Response('{}', { status: 200 });
      calls++;
      if (calls === 1) return new Response('{}', { status: 503 });
      return new Promise<Response>((resolve) => { answer = resolve; });
    });
    render(<App />);
    const button = await screen.findByRole('button', { name: 'Try again' });
    button.focus();
    fireEvent.click(button);
    const busy = await screen.findByRole('button', { name: 'Trying…' });
    // A disabled focused button drops focus to the page in real browsers (jsdom does not show it).
    expect(busy).toBe(button);
    expect((busy as HTMLButtonElement).disabled).toBe(false);
    expect(busy.getAttribute('aria-disabled')).toBe('true');
    expect(document.activeElement).toBe(busy);
    fireEvent.click(busy);
    expect(calls).toBe(2);
    expect(screen.getByText(/temporarily unavailable/)).toBeTruthy();
    answer(new Response('{"authenticated":false}', { status: 200 }));
    expect(await screen.findByRole('button', { name: /sign in/i })).toBeTruthy();
  });

  it('treats a proxy 401 or 404 as signed out, not as an outage', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      if (path === '/api/auth/me') return new Response('nope', { status: 404 });
      return new Response('{}', { status: 200 });
    });
    render(<App />);
    expect(await screen.findByRole('button', { name: /sign in/i })).toBeTruthy();
    expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
  });

  it('keeps manual SSO when install settings disable email-first routing', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      if (String(input) === '/api/auth/me') return Response.json({ authenticated: false });
      if (String(input) === '/api/settings') return Response.json({ signin_name: 'Acme', signin_email_first: false });
      return Response.json({});
    });
    render(<App />);
    expect(await screen.findByLabelText('Password')).toBeTruthy();
    expect(screen.queryByLabelText('Email')).toBeNull();
    expect(screen.getByRole('link', { name: 'Continue with Acme' }).getAttribute('href')).toMatch(/^\/api\/sso\/kysignon\/login\?/);
  });

  it('still shows sign-in for a real signed-out answer', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      if (path === '/api/auth/me') return new Response('{"authenticated":false}', { status: 200 });
      return new Response('{}', { status: 200 });
    });
    render(<App />);
    expect(await screen.findByRole('button', { name: /sign in/i })).toBeTruthy();
    expect(screen.queryByText(/temporarily unavailable/)).toBeNull();
  });
});

// No runtime name override (branding spec Q2): app_name (KY_APP_NAME) is never the display name.
describe('App brand', () => {
  it('names the app from the brand config and passes the operator switch to About', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      if (path === '/api/auth/me') return new Response(JSON.stringify({ authenticated: true, user: { id: 'u1', username: 'u', role: 'admin' } }), { status: 200 });
      if (path === '/api/settings') return new Response(JSON.stringify({ app_name: 'KyCalendar', operated_by_busnes: true }), { status: 200 });
      return new Response('{}', { status: 200 });
    });
    render(<App />);
    await screen.findByRole('navigation', { name: 'Primary' });
    expect(screen.queryByText('KyCalendar')).toBeNull();
    expect(screen.getAllByText('Krotri Calendar').length).toBeGreaterThan(0);
    expect(document.querySelector('.ky-app > .ky-content > .ky-legal-footer:last-child .ky-legal-line')?.textContent).toBe('Krotri, built on Ky Technologies.');
  });
});

describe('Sign-out', () => {
  // The server's logout answers in turn; /api/auth/me says signed in until a logout succeeds.
  function signedInWithLogout(...answers: Array<(end: () => void) => Response>) {
    let ended = false;
    const calls: string[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const path = String(input).split('?')[0];
      calls.push(path);
      if (path === '/api/auth/logout') {
        const res = answers.shift()!(() => { ended = true; });
        if (res.ok) ended = true;
        return res;
      }
      if (path === '/api/auth/me') return new Response(JSON.stringify(ended ? { authenticated: false } : { authenticated: true, user: { id: 'u1', username: 'u', role: 'user' } }), { status: 200 });
      if (path === '/api/calendars') return new Response('[]', { status: 200 });
      return new Response('{}', { status: 200 });
    });
    return calls;
  }
  const json = (status: number, body: object) => () => new Response(JSON.stringify(body), { status });

  it('says the sign-out is not done while the server cannot end the session, and finishes it on Try again', async () => {
    signedInWithLogout(json(503, { code: 'unavailable' }), json(200, { logged_out: true }));
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
    expect((await screen.findByRole('alert')).textContent).toContain('Not signed out yet');
    expect(screen.queryByLabelText('Password')).toBeNull(); // no signed-out screen while the session works
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByLabelText('Password')).toBeTruthy();
    expect(screen.queryByText(/Not signed out yet/)).toBeNull();
  });

  it('says that the calendar key stayed in this browser after the sign-out too, until the person goes on', async () => {
    signedInWithLogout(json(503, { code: 'unavailable' }), json(200, { logged_out: true }));
    render(<App />);
    const out = (await screen.findAllByRole('button', { name: 'Sign out' }))[0];
    fireEvent(window, new CustomEvent('ky-calendar-key-left', { detail: true }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/couldn’t delete your calendar key.*clear this site’s data/);
    fireEvent.click(out);
    expect((await screen.findByText(/Not signed out yet/)).textContent).toMatch(/key couldn’t be deleted.*clear this site’s data/);
    expect(screen.getAllByRole('alert')).toHaveLength(1); // they would lie on top of each other
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByRole('heading', { name: 'Your calendar key may still be here' })).toBeTruthy();
    expect(screen.getByRole('alert').textContent).toMatch(/You’re signed out.*clear this site’s data/);
    expect(screen.queryByLabelText('Password')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await screen.findByLabelText('Password')).toBeTruthy();
  });

  it('recovers a lost CSRF cookie with one /api/auth/me read and one retry', async () => {
    const calls = signedInWithLogout(json(403, { code: 'csrf_failed' }), json(200, { logged_out: true }));
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
    expect(await screen.findByLabelText('Password')).toBeTruthy();
    const after = calls.slice(calls.indexOf('/api/auth/logout'));
    expect(after.filter((p) => p === '/api/auth/logout' || p === '/api/auth/me')).toEqual(['/api/auth/logout', '/api/auth/me', '/api/auth/logout']);
  });

  it('counts a 401 as signed out only when /api/auth/me says so', async () => {
    const calls = signedInWithLogout((end) => { end(); return new Response('{}', { status: 401 }); });
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
    expect(await screen.findByLabelText('Password')).toBeTruthy();
    const after = calls.slice(calls.indexOf('/api/auth/logout'));
    expect(after.filter((p) => p === '/api/auth/logout' || p === '/api/auth/me')).toEqual(['/api/auth/logout', '/api/auth/me']);
  });

  it('stays unfinished on a 401 while /api/auth/me still says signed in', async () => {
    signedInWithLogout(json(401, { error: 'unauthorized' }));
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
    expect((await screen.findByRole('alert')).textContent).toContain('Not signed out yet');
    expect(screen.queryByLabelText('Password')).toBeNull();
  });

  it('stops after one retry when the token is still refused', async () => {
    signedInWithLogout(json(403, { code: 'csrf_failed' }), json(403, { code: 'csrf_failed' }));
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
    expect((await screen.findByRole('alert')).textContent).toContain('Not signed out yet');
  });
});
