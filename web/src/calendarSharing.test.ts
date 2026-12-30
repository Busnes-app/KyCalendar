import { afterEach, expect, it, vi } from 'vitest';
import { calendarMembers, changeAccess, finishAccess, personalCalendars, shareCalendar, type PersonalCalendar } from './calendarAccount';
import { ReloadRequired } from './api';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({ calendarCrypto: { grantTargets: vi.fn(async () => []), calendarMembers: vi.fn(), personalMetadata: vi.fn(), loadPins: vi.fn(async () => true) }, wipeCalendarAccount: vi.fn() }));
afterEach(() => { vi.unstubAllGlobals(); vi.resetAllMocks(); });

const calendar: PersonalCalendar = { id: 'cal-1', name: 'Work', components: ['VEVENT'], readOnly: false,
  snapshot: { ID: 'cal-1', Chain: [], WrapRecord: 'AQ==', WrappedSeed: 'AQ==', Older: [], Metadata: 'AQ==', Grants: [], Contacts: {} } };
const steps = ['/api/e2ee/v1/accounts/me/chains/pins', '/api/e2ee/v1/calendars/cal-1/chains/grant', '/api/e2ee/v1/calendars/cal-1/chains/calendar']
  .map(path => ({ path, body: '{}', proof: 'proof-' + path }));

function session(result: object) {
  return { identity: { safetyNumber: '', defaultCalendarID: '', email: 'ann@example.test' }, lifetime: new AbortController(), guard: vi.fn(async () => {}), shareRequest: vi.fn(async () => result), accessRequest: vi.fn(async () => result) } as unknown as CalendarSession;
}

function server(fail?: string, refusal = () => new Response(null, { status: 403 }), me = () => Response.json({ authenticated: true, user: { email: 'Ann@example.test' } })) {
  const posts: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path.startsWith('/api/e2ee/v1/accounts/lookup?email=')) return Response.json({ user_id: 'usr_bob' });
    if (path === '/api/auth/me') return me();
    if (path.includes('/chains/pins?')) return Response.json({ records: [{ seq: 1, record: 'Ag==', sealed: 'Aw==', account_key_version: 1 }] });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: [1, 3, 2].map(version => ({ calendar_id: 'cal-1', version, wrap_record: 'Rg' + version, wrapped_seed: 'Uw' + version })) });
    if (path.includes('/chains/') && init?.method !== 'POST') return Response.json({ records: [] });
    if (init?.method === 'POST') {
      posts.push(path + ' ' + new Headers(init.headers).get('X-Ky-Device-Proof'));
      return path === fail ? refusal() : new Response(null, { status: 201 });
    }
    throw new Error('unexpected ' + path);
  }));
  return posts;
}

it('sends each signed step in order with its own proof, then shows the safety number', async () => {
  const posts = server();
  const s = session({ steps, safetyNumber: '1 2 3 4 5 6' });
  await expect(shareCalendar(s, calendar, ' bob@example.test ', 'editor')).resolves.toEqual({ shared: true, safetyNumber: '1 2 3 4 5 6' });
  expect(posts).toEqual(steps.map(step => step.path + ' ' + step.proof));
  expect(vi.mocked(s.shareRequest).mock.calls[0][0]).toMatchObject({ Target: 'usr_bob', Role: 'editor', Email: 'bob@example.test' });
  expect(vi.mocked(fetch).mock.calls.some(([path]) => String(path) === '/api/e2ee/v1/accounts/usr_bob/chains/bundle?limit=64&after=0')).toBe(true);
});

it('stops at the first refused write', async () => {
  const posts = server(steps[1].path);
  await expect(shareCalendar(session({ steps, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/stopped/);
  expect(posts).toHaveLength(2);
});

it('says which limit is reached instead of asking to try again', async () => {
  server(steps[1].path, () => Response.json({ error: 'The limit on key changes is reached.', code: 'quota' }, { status: 507 }));
  await expect(shareCalendar(session({ steps, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow('The limit on key changes is reached.');
  server(steps[1].path, () => new Response('full', { status: 507 }));
  await expect(shareCalendar(session({ steps, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/stopped/);
});

it('asks for a reload when the page is from before an update, and sends nothing after that', async () => {
  const posts = server(steps[1].path, () => { throw new ReloadRequired(); });
  await expect(shareCalendar(session({ steps, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toBeInstanceOf(ReloadRequired);
  expect(posts).toHaveLength(2);
});

it('writes nothing for a member under a key-change block', async () => {
  const posts = server();
  await expect(shareCalendar(session({ blocked: true, safetyNumber: '9 9', head: 'ab12' }), calendar, 'bob@example.test', 'reader'))
    .resolves.toEqual({ shared: false, blocked: true, safetyNumber: '9 9', member: 'usr_bob', head: 'ab12' });
  expect(posts).toHaveLength(0);
});

it('refuses an unknown address without signing', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 404 })));
  const s = session({ steps, safetyNumber: 'x' });
  await expect(shareCalendar(s, calendar, 'nobody@example.test', 'reader')).rejects.toThrow(/No Calendar member/);
  expect(s.shareRequest).not.toHaveBeenCalled();
});

it('reports a lookup outage as retryable, not as a missing member', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 503 })));
  const s = session({ steps, safetyNumber: 'x' });
  await expect(shareCalendar(s, calendar, 'bob@example.test', 'reader')).rejects.toThrow(/Try again/);
  expect(s.shareRequest).not.toHaveBeenCalled();
});

it('sends grants and contacts once, outside the calendar snapshot', async () => {
  server();
  const s = session({ steps: [], safetyNumber: 'x' });
  await shareCalendar(s, calendar, 'bob@example.test', 'reader');
  const request = vi.mocked(s.shareRequest).mock.calls[0][0] as { Calendar: { Grants: unknown[]; Contacts: object; Older: unknown[] }; Contacts: object };
  // The keys as served now, not those read when the calendar was opened: a new member gets the older ones too.
  expect(request.Calendar.Older).toEqual([{ WrapRecord: 'Rg2', WrappedSeed: 'Uw2' }, { WrapRecord: 'Rg1', WrappedSeed: 'Uw1' }]);
  expect(request.Calendar.Grants).toEqual([]);
  expect(request.Calendar.Contacts).toEqual({});
  expect(Object.keys(request.Contacts)).toEqual(['usr_bob']);
});

it('a retry after a partial share posts only the writes Wasm still returns', async () => {
  const posts = server(steps[1].path);
  await expect(shareCalendar(session({ steps, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/stopped/);
  posts.length = 0;
  server();
  const retry = server();
  await shareCalendar(session({ steps: steps.slice(1), safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader');
  expect(retry).toEqual(steps.slice(1).map(step => step.path + ' ' + step.proof));
});

it.each([
  ['a rejected fetch', () => Promise.reject(new TypeError('Failed to fetch'))],
  ['malformed JSON', async () => new Response('not json', { status: 200 })],
])('reports %s during lookup as retryable', async (_name, reply) => {
  vi.stubGlobal('fetch', vi.fn(reply));
  await expect(shareCalendar(session({ steps, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/Try again/);
});

it('writes nothing when the browser cannot verify another member', async () => {
  const posts = server();
  await expect(shareCalendar(session({ full: true, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/up to 50 people/);
  expect(posts).toHaveLength(0);
});

it('shares nothing once the address its own keys name has changed, and takes access away all the same', async () => {
  const moved = () => Response.json({ authenticated: true, user: { email: 'anna@example.test' } });
  let posts = server(undefined, undefined, moved);
  const s = session({ steps, safetyNumber: 'x' });
  await expect(shareCalendar(s, calendar, 'bob@example.test', 'reader')).rejects.toThrow(/^Your address changed .* Nothing was shared\.$/);
  expect(s.shareRequest).not.toHaveBeenCalled();
  expect(posts).toEqual([]);
  // No answer is no change of address.
  for (const me of [() => new Response(null, { status: 503 }), () => Response.json({ authenticated: false })]) {
    posts = server(undefined, undefined, me);
    await expect(shareCalendar(s, calendar, 'bob@example.test', 'reader')).rejects.toThrow('Calendar could not check your address. Try again.');
    expect(posts).toEqual([]);
  }
  posts = server(undefined, undefined, moved);
  await changeAccess(session({ steps: steps.slice(1) }), calendar, 'usr_bob', 'reader');
  await changeAccess(session({ steps: steps.slice(1) }), calendar, 'usr_bob', '');
  expect(posts).toHaveLength(4);
});

it('refuses to lower access without writing', async () => {
  const posts = server();
  await expect(shareCalendar(session({ downgrade: true, safetyNumber: 'x' }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/change it in the list/);
  expect(posts).toHaveLength(0);
});

it("writes nothing when the address does not match the member's signed identity", async () => {
  const posts = server();
  await expect(shareCalendar(session({ mismatch: true }), calendar, 'bob@example.test', 'reader')).rejects.toThrow(/does not match/);
  expect(posts).toHaveLength(0);
});

it('stops a share with the grant first, from the records and keys as served now', async () => {
  const posts = server();
  const s = session({ steps: steps.slice(1) });
  await changeAccess(s, calendar, 'usr_bob', '', 'Work');
  expect(posts).toEqual(steps.slice(1).map(step => step.path + ' ' + step.proof));
  expect(vi.mocked(s.accessRequest).mock.calls[0][0]).toMatchObject({ Target: 'usr_bob', Role: '', Name: 'Work',
    Calendar: { ID: 'cal-1', WrapRecord: 'Rg3', Older: [{ WrapRecord: 'Rg2', WrappedSeed: 'Uw2' }, { WrapRecord: 'Rg1', WrappedSeed: 'Uw1' }] } });
});

it('says what a stop that broke off left', async () => {
  server(steps[1].path);
  await expect(changeAccess(session({ steps: steps.slice(1) }), calendar, 'usr_bob', '')).rejects.toThrow(/could not confirm/);
  server(steps[2].path);
  await expect(changeAccess(session({ steps: steps.slice(1) }), calendar, 'usr_bob', '')).rejects.toThrow(/access was changed, but .* new key/);
});

it('finishes with nobody to stop, and asks for a new key only when the server waits for one', async () => {
  const posts = server();
  const s = session({ steps: steps.slice(2) });
  await finishAccess(s, calendar);
  await finishAccess(s, { ...calendar, keyDue: true });
  expect(posts).toHaveLength(2);
  const [first, second] = vi.mocked(s.accessRequest).mock.calls.map(([r]) => r as { Target?: string; Rotate: boolean; Name?: string });
  expect([first.Name, second.Name]).toEqual([undefined, undefined]);
  expect([first.Target, first.Rotate, second.Target, second.Rotate]).toEqual([undefined, false, undefined, true]);
});

it('a member whose account is gone still lists, and never stops the calendar from opening', async () => {
  const gone = async (path: string) => {
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: [{ id: 'cal-1', role: 'owner', kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==' }] });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: [{ calendar_id: 'cal-1', version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' }] });
    if (path.includes('/accounts/usr_gone/')) return new Response(null, { status: 404 });
    return Response.json({ records: [] });
  };
  vi.stubGlobal('fetch', vi.fn(gone));
  vi.mocked(calendarCrypto.grantTargets).mockResolvedValue(['usr_gone']);
  vi.mocked(calendarCrypto.calendarMembers).mockResolvedValue([]);
  await calendarMembers(session({}), calendar);
  expect(vi.mocked(calendarCrypto.calendarMembers).mock.calls[0][0]).toMatchObject({ Contacts: {} });
  vi.mocked(calendarCrypto.personalMetadata).mockResolvedValue({ name: 'Work', due: true, unfinished: true, version: 1 });
  const load = () => personalCalendars(new AbortController().signal, async () => {});
  // Their key still opens it, so nothing is saved until that key is replaced.
  expect(await load()).toMatchObject([{ name: 'Work', readOnly: true, unfinished: true }]);
  // Any other failure isn't somebody's absence: the calendar stays closed rather than change its key.
  vi.stubGlobal('fetch', vi.fn(async (path: string) => path.includes('/accounts/usr_gone/') ? new Response(null, { status: 503 }) : gone(path)));
  expect(await load()).toMatchObject([{ unreadable: true }]);
});

it('a member whose account is gone cannot be shared with, and nothing is signed', async () => {
  server();
  const answer = vi.mocked(fetch).getMockImplementation()!;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => path.includes('/accounts/usr_bob/') ? new Response(null, { status: 404 }) : answer(path, init)));
  const s = session({ steps, safetyNumber: 'x' });
  await expect(shareCalendar(s, calendar, 'bob@example.test', 'reader')).rejects.toThrow(/No Calendar member/);
  expect(s.shareRequest).not.toHaveBeenCalled();
});

it('a stop whose answer was lost says how far it got', async () => {
  server(steps[2].path, () => { throw new TypeError('Failed to fetch'); });
  await expect(changeAccess(session({ steps: steps.slice(1) }), calendar, 'usr_bob', '')).rejects.toThrow(/access was changed, but .* new key/);
});
