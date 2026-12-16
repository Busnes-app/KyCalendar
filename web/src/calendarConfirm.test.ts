import { afterEach, expect, it, vi } from 'vitest';
import { confirmMember, personalCalendars } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { grantTargets: vi.fn(async () => ['usr_bob']), loadPins: vi.fn(async () => true), personalMetadata: vi.fn(), contactStatus: vi.fn() },
  wipeCalendarAccount: vi.fn(),
}));
afterEach(() => { vi.clearAllMocks(); vi.unstubAllGlobals(); });

const steps = ['pin', 'choice'].map(n => ({ path: '/api/e2ee/v1/accounts/me/chains/pins', body: '{"n":"' + n + '"}', proof: 'proof-' + n }));
const records = { records: [{ seq: 1, record: 'AQ==', sealed: 'AQ==', account_key_version: 1 }] };

function server(fail = -1) {
  const posts: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (_path: string, init?: RequestInit) => {
    if (init?.method === 'POST') {
      posts.push(String(init.body) + ' ' + new Headers(init.headers).get('X-Ky-Device-Proof'));
      return new Response(null, { status: posts.length - 1 === fail ? 409 : 201 });
    }
    return Response.json(records);
  }));
  return posts;
}

const session = () => ({ lifetime: new AbortController(), guard: vi.fn(async () => {}),
  confirmRequest: vi.fn(async () => ({ steps, safetyNumber: '1 2' })) }) as unknown as CalendarSession;

it('posts the signed pin and choice in order, each with its own proof', async () => {
  const posts = server();
  const s = session();
  await confirmMember(s, 'usr_bob', 'ab12');
  expect(posts).toEqual(steps.map(st => st.body + ' ' + st.proof));
  expect(vi.mocked(s.confirmRequest).mock.calls[0][0]).toMatchObject({ Account: 'usr_bob', Head: 'ab12', Pins: [{ record: 'AQ==', sealed: 'AQ==', account_key_version: 1 }] });
});

it('stops at a refused write', async () => {
  const posts = server(0);
  await expect(confirmMember(session(), 'usr_bob', 'ab12')).rejects.toThrow(/stopped/);
  expect(posts).toHaveLength(1);
});

it('says which member keeps a shared calendar closed', async () => {
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: [{ id: 'cal', role: 'owner', kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==' }] });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: [{ calendar_id: 'cal', version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' }] });
    return Response.json(records);
  }));
  vi.mocked(calendarCrypto.personalMetadata).mockRejectedValue(new Error('Calendar operation failed'));
  const changed = [{ account: 'usr_bob', email: 'bob@example.test', safetyNumber: '9 9', head: 'ab12' }];
  vi.mocked(calendarCrypto.contactStatus).mockResolvedValue(changed);
  const [row] = await personalCalendars(new AbortController().signal, async () => {});
  expect(row.unreadable).toBe(true);
  expect(row.changedMembers).toEqual(changed);
  expect(Object.keys(vi.mocked(calendarCrypto.contactStatus).mock.calls[0][0] as object)).toEqual(['usr_bob']);
});

it('refuses, writing nothing, when Wasm sees another key than the one shown', async () => {
  const posts = server();
  const s = session();
  vi.mocked(s.confirmRequest).mockRejectedValue(new Error('Calendar operation failed'));
  await expect(confirmMember(s, 'usr_bob', 'ab12')).rejects.toThrow(/changed again/);
  expect(posts).toHaveLength(0);
});
