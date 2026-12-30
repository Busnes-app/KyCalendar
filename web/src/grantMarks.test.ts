import { afterEach, expect, it, vi } from 'vitest';
import type { CalendarSession } from './calendarSession';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { grantTargets: vi.fn(async () => []), loadPins: vi.fn(async () => true), personalMetadata: vi.fn(), sharedMetadata: vi.fn(), calendarMembers: vi.fn(async () => []),
    chainOwner: vi.fn(async () => 'usr_ann'), contactStatus: vi.fn(async () => []), newSharedOwner: vi.fn(async () => null) },
  wipeCalendarAccount: vi.fn(),
}));
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); localStorage.clear(); });

const hash = (c: string) => c.repeat(43) + '=';
const key = 'ky-calendar-grant:cal';
// Every page starts with an empty memory.
async function page() {
  vi.resetModules();
  return { ...await import('./grantMarks'), ...await import('./calendarAccount'), crypto: (await import('./calendarWasm')).calendarCrypto };
}

it('keeps the newest grant record of a calendar, across pages', async () => {
  const a = await page();
  expect(a.seenGrant('cal')).toBe('');
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  a.sawGrant('cal', { sequence: 1, hash: hash('A') }); // older: an answer that came late
  a.sawGrant('cal', { sequence: 2, hash: hash('X') });
  expect([a.seenGrant('cal'), a.seenGrant('other')]).toEqual([hash('B'), '']);
  const b = await page();
  expect(b.seenGrant('cal')).toBe(hash('B'));
  b.sawGrant('cal', { sequence: 3, hash: hash('C') });
  expect(a.seenGrant('cal')).toBe(hash('C')); // another tab saw more
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  expect(localStorage.getItem(key)).toBe('3:' + hash('C'));
});

it.each([[true, '1:' + hash('A')], [false, null]])('a session that keeps its key here: %s', async (kept, item) => {
  const a = await page();
  const session = new (await import('./calendarSession')).CalendarSession(vi.fn());
  session.use({} as Parameters<CalendarSession['use']>[0], kept);
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  expect(localStorage.getItem(key)).toBe(item);
  session.close();
});

it('writes nothing in a browser that keeps no key, and still remembers', async () => {
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  a.keepGrantMarks(false);
  expect(a.seenGrant('cal')).toBe(hash('A'));
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  expect([a.seenGrant('cal'), localStorage.getItem(key)]).toEqual([hash('B'), '1:' + hash('A')]);
});

it('works without a store, and takes nothing damaged from it', async () => {
  for (const damaged of ['', '1', '1:', 'x:' + hash('A'), '-1:' + hash('A'), '1:' + hash('A') + 'A', '1:short']) {
    localStorage.setItem(key, damaged);
    expect((await page()).seenGrant('cal')).toBe('');
  }
  for (const does of ['getItem', 'setItem'] as const) vi.spyOn(Storage.prototype, does).mockImplementation(() => { throw new Error('blocked'); });
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  expect(a.seenGrant('cal')).toBe(hash('A'));
});

function server(role: string, during = () => {}) {
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (init?.method === 'POST') return new Response(null, { status: path.endsWith('/refused') ? 403 : 201 });
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: [{ id: 'cal', role, kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==' }] });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: [{ calendar_id: 'cal', version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' }] });
    if (path.startsWith('/api/e2ee/v1/accounts/lookup')) return Response.json({ user_id: 'usr_ann' });
    if (path.includes('/chains/grant')) during();
    return Response.json({ records: [{ seq: 1, record: 'AQ==', sealed: 'AQ==', account_key_version: 1 }] });
  }));
}

it.each([['owner', 'personalMetadata'], ['editor', 'sharedMetadata']] as const)('opens a calendar as its %s with what was seen before its records came', async (role, open) => {
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  // Another tab sees a newer record while this one's request is on its way.
  server(role, () => localStorage.setItem(key, '2:' + hash('B')));
  const meta = { name: 'Work', owner: 'ann@example.test', writable: true, due: false, unfinished: false, version: 1, grant: { sequence: 3, hash: hash('C') } };
  vi.mocked(a.crypto[open]).mockResolvedValueOnce(meta).mockRejectedValueOnce(new Error('Calendar operation failed'));
  const load = () => a.personalCalendars(new AbortController().signal, async () => {});
  const [row] = await load();
  expect(vi.mocked(a.crypto[open]).mock.calls[0][0]).toMatchObject({ SeenGrant: hash('A') });
  // What a page keeps of a calendar says nothing of the mark: it would look changed with every new one.
  expect([row.unreadable, 'SeenGrant' in row.snapshot, a.seenGrant('cal')]).toEqual([undefined, false, hash('C')]);
  // Records without it are refused: the calendar is closed, and the mark stays.
  const [closed] = await load();
  expect(vi.mocked(a.crypto[open]).mock.calls[1][0]).toMatchObject({ SeenGrant: hash('C') });
  expect([closed.unreadable, a.seenGrant('cal')]).toEqual([true, hash('C')]);
  if (role === 'editor') expect(vi.mocked(a.crypto.newSharedOwner).mock.calls.at(-1)![0]).toMatchObject({ SeenGrant: hash('C') });
});

it('sends the mark with every request about a calendar, and takes the new one once it is stored', async () => {
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  server('owner');
  const grant = (path: string, sequence: number) => ({ path, body: '{}', proof: 'p', grant: { calendar: 'cal', sequence, hash: hash(String(sequence)) } });
  const requests: Record<string, unknown>[] = [];
  let steps = [grant('/stored', 2), grant('/refused', 3)];
  const answer = async (r: object) => { requests.push(r as Record<string, unknown>); return { steps, safetyNumber: '1' }; };
  const s = { lifetime: new AbortController(), guard: async () => {}, shareRequest: answer, accessRequest: answer, confirmRequest: answer } as unknown as CalendarSession;
  const calendar = { id: 'cal', name: 'Work', components: ['VEVENT' as const], readOnly: false,
    snapshot: { ID: 'cal', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } };
  await expect(a.shareCalendar(s, calendar, 'ann@example.test', 'reader')).rejects.toThrow('stopped');
  expect(a.seenGrant('cal')).toBe(hash('2')); // the refused one is not in any chain
  steps = [];
  await a.changeAccess(s, calendar, 'usr_bob', '');
  await a.finishAccess(s, calendar);
  expect(requests.map((r) => (r.Calendar as { SeenGrant: string }).SeenGrant)).toEqual([hash('A'), hash('2'), hash('2')]);
  await a.confirmMember(s, 'usr_ann', 'ab', { shared: 'cal' });
  expect(requests[3].Shared).toMatchObject({ SeenGrant: hash('2') });
  await a.calendarMembers(s, calendar);
  expect(vi.mocked(a.crypto.calendarMembers).mock.calls[0][0]).toMatchObject({ Calendar: { SeenGrant: hash('2') } });
});
