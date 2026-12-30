import { afterEach, expect, it, vi } from 'vitest';
import type { CalendarSession } from './calendarSession';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { grantTargets: vi.fn(async () => []), loadPins: vi.fn(async () => true), personalMetadata: vi.fn(), sharedMetadata: vi.fn(), grantHead: vi.fn(async () => null),
    chainOwner: vi.fn(async () => 'usr_ann'), contactStatus: vi.fn(async () => []), newSharedOwner: vi.fn(async () => null) },
  wipeCalendarAccount: vi.fn(),
}));
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); localStorage.clear(); });

const hash = (c: string) => c.repeat(43) + '=';
const at = (sequence: number, calendar = 'cal') => `ky-calendar-grant:${calendar}:${sequence}`;
const kept = () => Object.entries(localStorage).sort().map(([k, v]) => [k, v]);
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
  expect(kept()).toEqual([[at(3), hash('C')]]);
});

it('never loses a newer record to another tab that writes an older one at the same moment', async () => {
  const a = await page(), b = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  b.sawGrant('cal', { sequence: 1, hash: hash('A') });
  // a compared while 1 was the newest, and stores 2 only after b has stored 3.
  const write = Storage.prototype.setItem;
  vi.spyOn(Storage.prototype, 'setItem').mockImplementationOnce(function (this: Storage, k, v) {
    b.sawGrant('cal', { sequence: 3, hash: hash('C') });
    write.call(this, k, v);
  });
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  expect([a.seenGrant('cal'), (await page()).seenGrant('cal')]).toEqual([hash('C'), hash('C')]);
  a.sawGrant('cal', { sequence: 10, hash: hash('D') }); // what is older goes
  expect(kept()).toEqual([[at(10), hash('D')]]);
  localStorage.setItem(at(9), hash('E')); // a tab that was late once more: by number, not by text
  expect((await page()).seenGrant('cal')).toBe(hash('D'));
});

it('keeps each calendar apart, also when one ID begins with another', async () => {
  const a = await page();
  a.sawGrant('cal:1', { sequence: 5, hash: hash('B') });
  a.sawGrant('cal2', { sequence: 5, hash: hash('C') });
  expect(a.seenGrant('cal')).toBe('');
  a.sawGrant('cal', { sequence: 9, hash: hash('A') });
  const b = await page();
  expect(['cal', 'cal:1', 'cal2'].map(b.seenGrant)).toEqual([hash('A'), hash('B'), hash('C')]);
});

it.each([[true, hash('A')], [false, null]])('a session that keeps its key here: %s', async (keeps, item) => {
  const a = await page();
  const session = new (await import('./calendarSession')).CalendarSession(vi.fn());
  session.use({} as Parameters<CalendarSession['use']>[0], keeps);
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  expect(localStorage.getItem(at(1))).toBe(item);
  session.close();
});

it('writes nothing in a browser that keeps no key, and still remembers', async () => {
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  a.keepGrantMarks(false);
  expect(a.seenGrant('cal')).toBe(hash('A'));
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  expect([a.seenGrant('cal'), kept()]).toEqual([hash('B'), [[at(1), hash('A')]]]);
});

it('works without a store, and takes nothing damaged from it', async () => {
  for (const [name, value] of [['1', ''], ['1', 'short'], ['1', hash('A') + 'A'], ['x', hash('A')], ['-1', hash('A')], ['', hash('A')], ['1'.repeat(16), hash('A')]]) {
    localStorage.clear();
    localStorage.setItem('ky-calendar-grant:cal:' + name, value);
    expect((await page()).seenGrant('cal')).toBe('');
  }
  localStorage.setItem(at(1), hash('A')); // beside a damaged one
  localStorage.setItem(at(2), 'short');
  expect((await page()).seenGrant('cal')).toBe(hash('A'));
  for (const does of ['getItem', 'setItem', 'removeItem'] as const) vi.spyOn(Storage.prototype, does).mockImplementation(() => { throw new Error('blocked'); });
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  expect(a.seenGrant('cal')).toBe(hash('A'));
});

it('counts a record as stored also when an older one cannot be removed', async () => {
  localStorage.setItem(at(1), hash('A'));
  const a = await page();
  const said = vi.fn();
  window.addEventListener('ky-calendar-grant-unsaved', said);
  vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(() => { throw new Error('blocked'); });
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  expect([a.seenGrant('cal'), (await page()).seenGrant('cal'), said.mock.calls]).toEqual([hash('B'), hash('B'), []]);
  window.removeEventListener('ky-calendar-grant-unsaved', said);
});

it('says when a record could not be stored, and stores it once the calendar is read again', async () => {
  const a = await page();
  const said: boolean[] = [];
  const hear = (e: Event) => said.push((e as CustomEvent<boolean>).detail);
  window.addEventListener('ky-calendar-grant-unsaved', hear);
  const full = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full', 'QuotaExceededError'); });
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  a.sawGrant('other', { sequence: 1, hash: hash('A') });
  a.sawGrant('cal', { sequence: 2, hash: hash('B') });
  expect([a.seenGrant('cal'), kept(), said]).toEqual([hash('B'), [], [true]]);
  full.mockRestore();
  a.sawGrant('cal', { sequence: 1, hash: hash('X') }); // an older answer stores the newest, not itself
  expect([kept(), said]).toEqual([[[at(2), hash('B')]], [true]]);
  localStorage.setItem(at(3, 'other'), hash('C')); // another tab had more luck, with a newer one
  a.sawGrant('other', { sequence: 1, hash: hash('A') });
  expect([kept(), said]).toEqual([[[at(2), hash('B')], [at(3, 'other'), hash('C')]], [true, false]]);
  // An export stores nothing on purpose.
  a.keepGrantMarks(false);
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked'); });
  a.sawGrant('cal', { sequence: 5, hash: hash('E') });
  expect(said).toEqual([true, false]);
  window.removeEventListener('ky-calendar-grant-unsaved', hear);
});

type Meta = { name: string; owner: string; writable: boolean; due: boolean; unfinished: boolean; version: number; grant?: { sequence: number; hash: string } };
const opened = (sequence: number, h: string): Meta =>
  ({ name: 'Work', owner: 'ann@example.test', writable: true, due: false, unfinished: false, version: 1, grant: { sequence, hash: hash(h) } });
const refused = new Error('Calendar operation failed');

function server(role: string, { during = () => {}, name = 'AQ==' as string | undefined, keys = true } = {}) {
  const asked = { grants: 0 };
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (init?.method === 'POST') return new Response(null, { status: path.endsWith('/refused') ? 403 : 201 });
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: [{ id: 'cal', role, kind: 'personal', components: ['VEVENT'], sealed_metadata: name }] });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: keys ? [{ calendar_id: 'cal', version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' }] : [] });
    if (path.startsWith('/api/e2ee/v1/accounts/lookup')) return Response.json({ user_id: 'usr_ann' });
    if (path === '/api/auth/me') return Response.json({ user: { email: 'me@example.test' } });
    if (path.includes('/chains/grant')) { asked.grants++; during(); }
    return Response.json({ records: [{ seq: 1, record: 'AQ==', sealed: 'AQ==', account_key_version: 1 }] });
  }));
  return asked;
}
const load = (a: Awaited<ReturnType<typeof page>>) => a.personalCalendars(new AbortController().signal, async () => {});
const sides = [['owner', 'personalMetadata'], ['editor', 'sharedMetadata']] as const;

it.each(sides)('opens a calendar as its %s and keeps which grant record it has', async (role, open) => {
  const a = await page();
  server(role);
  vi.mocked(a.crypto[open]).mockResolvedValueOnce(opened(3, 'C')).mockResolvedValueOnce({ ...opened(0, ''), grant: undefined });
  const [row] = await load(a);
  expect([row.unreadable, row.mark, a.seenGrant('cal')]).toEqual([undefined, hash('C'), hash('C')]);
  // The row says what its own records hold, not what was seen elsewhere.
  expect((await load(a))[0].mark).toBe('');
});

it.each(sides)('asks once more as its %s when a newer record was seen while the records were on their way', async (role, open) => {
  const a = await page();
  a.sawGrant('cal', { sequence: 1, hash: hash('A') });
  let n = 1;
  const asked = server(role, { during: () => { if (n === 1) localStorage.setItem(at(++n), hash('B')); } });
  vi.mocked(a.crypto[open]).mockRejectedValueOnce(refused).mockResolvedValueOnce(opened(2, 'B'));
  expect((await load(a)).map((r) => [r.unreadable, r.mark])).toEqual([[undefined, hash('B')]]);
  expect(asked.grants).toBe(2);
  // Only once: a server that keeps answering with older ones leaves it closed.
  const again = server(role, { during: () => localStorage.setItem(at(++n), hash(String.fromCharCode(65 + n))) });
  vi.mocked(a.crypto[open]).mockRejectedValue(refused);
  localStorage.setItem(at(++n), hash('C'));
  expect((await load(a)).map((r) => r.unreadable)).toEqual([true]);
  expect(again.grants).toBe(2);
  // Nor when nothing newer was seen meanwhile.
  const same = server(role);
  expect((await load(a)).map((r) => r.unreadable)).toEqual([true]);
  expect(same.grants).toBe(1);
});

it.each([
  ['the records end this account\'s access', 'editor', {}],
  ['it has no key', 'editor', { keys: false }],
  ['it has no name', 'editor', { name: undefined }],
  ['its owner has no key', 'owner', { keys: false }],
] as const)('remembers the newest record of a calendar that stays closed: %s', async (_why, role, served) => {
  const a = await page();
  server(role, served);
  vi.mocked(a.crypto.sharedMetadata).mockRejectedValue(refused);
  vi.mocked(a.crypto.personalMetadata).mockRejectedValue(refused);
  vi.mocked(a.crypto.grantHead).mockResolvedValueOnce({ sequence: 2, hash: hash('B') });
  expect((await load(a))[0].unreadable).toBe(true);
  expect(vi.mocked(a.crypto.grantHead).mock.calls[0][0]).toMatchObject({ ID: 'cal', Chain: ['AQ=='], Grants: ['AQ=='], Contacts: role === 'owner' ? {} : { usr_ann: {} } });
  expect(a.seenGrant('cal')).toBe(hash('B'));
  // Nothing verified, or no answer about it: what was seen stays.
  vi.mocked(a.crypto.grantHead).mockResolvedValueOnce(null).mockRejectedValueOnce(refused);
  for (let i = 0; i < 2; i++) expect((await load(a))[0].unreadable).toBe(true);
  expect(a.seenGrant('cal')).toBe(hash('B'));
});

it('takes the new record as seen once it is stored, and none the server refused', async () => {
  const a = await page();
  server('owner');
  const grant = (path: string, sequence: number) => ({ path, body: '{}', proof: 'p', grant: { calendar: 'cal', sequence, hash: hash(String(sequence)) } });
  const answer = async () => ({ steps: [grant('/stored', 2), grant('/refused', 3)], safetyNumber: '1' });
  const s = { identity: { email: 'me@example.test' }, lifetime: new AbortController(), guard: async () => {}, shareRequest: answer, accessRequest: answer } as unknown as CalendarSession;
  const calendar = { id: 'cal', name: 'Work', components: ['VEVENT' as const], readOnly: false,
    snapshot: { ID: 'cal', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } };
  await expect(a.shareCalendar(s, calendar, 'ann@example.test', 'reader')).rejects.toThrow('stopped');
  expect(a.seenGrant('cal')).toBe(hash('2'));
});
