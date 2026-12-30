import { afterEach, expect, it, vi } from 'vitest';
import { listPersonalItems, savePersonalItem } from './personalItems';
import { personalCalendars, type PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { readPersonalItem: vi.fn(), personalMetadata: vi.fn(), writePersonalItem: vi.fn(), grantTargets: vi.fn(async () => []), loadPins: vi.fn(async () => true) },
  wipeCalendarAccount: vi.fn(),
}));
afterEach(() => { vi.clearAllMocks(); vi.unstubAllGlobals(); });
const calendar: PersonalCalendar = { id: 'personal', name: 'Calendar', components: ['VEVENT'], readOnly: false,
  snapshot: { ID: 'personal', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } };
const session = { guard: vi.fn(async () => {}) } as unknown as CalendarSession;

it('one item the browser cannot open becomes a placeholder; the others still show', async () => {
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path.includes('/objects?')) return Response.json({ names: ['a.ics', 'b.ics'], has_more: false });
    const name = path.endsWith('a.ics') ? 'a.ics' : 'b.ics';
    return Response.json({ name, component: 'VEVENT', etag: 'e', parts_version: 1, uid: name, skeleton: 's', sealed: 'AQ==' });
  }));
  vi.mocked(calendarCrypto.readPersonalItem).mockImplementation(async (_s, item) => {
    if ((item as { uid: string }).uid === 'a.ics') throw new Error('Calendar operation failed');
    return { title: 'Readable', notes: '', date: '' };
  });
  const items = await listPersonalItems(calendar, session, new AbortController().signal);
  expect(items.map(i => [i.name, i.unreadable ?? false, i.title])).toEqual([['a.ics', true, ''], ['b.ics', false, 'Readable']]);
  await expect(savePersonalItem(calendar, session, new AbortController().signal, 'VEVENT', 'a', { title: 'x', notes: '', start: '', end: '' }, items[0]))
    .rejects.toThrow('read-only');
  expect(calendarCrypto.writePersonalItem).not.toHaveBeenCalled();
});

it('a cancelled listing still fails instead of showing placeholders', async () => {
  const controller = new AbortController();
  vi.stubGlobal('fetch', vi.fn(async (path: string) => path.includes('/objects?')
    ? Response.json({ names: ['a.ics'], has_more: false })
    : Response.json({ name: 'a.ics', component: 'VEVENT', etag: 'e', parts_version: 1, uid: 'a', skeleton: 's', sealed: 'AQ==' })));
  vi.mocked(calendarCrypto.readPersonalItem).mockImplementation(async () => { controller.abort(); throw new Error('aborted'); });
  await expect(listPersonalItems(calendar, session, controller.signal)).rejects.toThrow();
});

it('one collection the browser cannot open is listed as read-only; the others still open', async () => {
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: ['bad', 'good'].map(id =>
      ({ id, role: 'owner', kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==' })) });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: ['bad', 'good'].map(id =>
      ({ calendar_id: id, version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' })) });
    return Response.json({ records: [{ seq: 1, record: 'AQ==' }] });
  }));
  vi.mocked(calendarCrypto.personalMetadata).mockImplementation(async snapshot => {
    if ((snapshot as { ID: string }).ID === 'bad') throw new Error('Calendar operation failed');
    return { name: 'Work', due: false, unfinished: false, version: 1 };
  });
  const rows = await personalCalendars(new AbortController().signal, async () => {});
  expect(rows.map(r => [r.id, r.unreadable ?? false, r.readOnly])).toEqual([['bad', true, true], ['good', false, false]]);
  expect(rows[1].name).toBe('Work');
});

it.each(['an error', 'no connection', 'a broken answer', 'a session check that fails'])('tells a calendar the server gave no answer about (%s) from one that does not open', async (how) => {
  let checks = 0;
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: ['damaged', 'late'].map(id =>
      ({ id, role: 'owner', kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==' })) });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: ['damaged', 'late'].map(id =>
      ({ calendar_id: id, version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' })) });
    if (path.includes('/late/chains/grant')) {
      if (how === 'an error') return Response.json({}, { status: 503 });
      if (how === 'no connection') throw new TypeError('Failed to fetch');
      if (how === 'a broken answer') return new Response('{"records":');
    }
    return Response.json({ records: [{ seq: 1, record: 'AQ==' }] });
  }));
  vi.mocked(calendarCrypto.personalMetadata).mockImplementation(async snapshot => {
    if ((snapshot as { ID: string }).ID === 'damaged') throw new Error('Calendar operation failed');
    return { name: 'Work', due: false, unfinished: false, version: 1 };
  });
  vi.mocked(calendarCrypto.grantTargets).mockResolvedValue([]);
  const guard = async () => { if (++checks === 3 && how.startsWith('a session')) throw new Error('Calendar session unavailable.'); };
  const rows = await personalCalendars(new AbortController().signal, guard);
  expect(rows.map(r => [r.id, r.unreadable, r.unanswered])).toEqual([['damaged', true, undefined], ['late', true, true]]);
});

it('fetches a member shared on several calendars once per load', async () => {
  vi.mocked(calendarCrypto.grantTargets).mockResolvedValue(['usr_bob', 'usr_carol']);
  vi.mocked(calendarCrypto.personalMetadata).mockResolvedValue({ name: 'Shared', due: false, unfinished: false, version: 1 });
  const fetches = vi.fn(async (path: string) => {
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars: ['a', 'b', 'c'].map(id =>
      ({ id, role: 'owner', kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==' })) });
    if (path.endsWith('/wraps')) return Response.json({ calendar_wraps: ['a', 'b', 'c'].map(id =>
      ({ calendar_id: id, version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' })) });
    if (path.includes('/accounts/me/chains/pins')) return Response.json({ records: [{ seq: 1, record: 'AQ==', sealed: 'AQ==', account_key_version: 1 }] });
    return Response.json({ records: [{ seq: 1, record: 'AQ==' }] });
  });
  vi.stubGlobal('fetch', fetches);
  const rows = await personalCalendars(new AbortController().signal, async () => {});
  expect(rows.every(r => !r.unreadable && Object.keys(r.snapshot.Contacts).sort().join() === 'usr_bob,usr_carol')).toBe(true);
  // Pins load once for the whole list, before any shared collection opens.
  expect(calendarCrypto.loadPins).toHaveBeenCalledOnce();
  const member = fetches.mock.calls.map(([p]) => String(p)).filter(p => p.startsWith('/api/e2ee/v1/accounts/usr_'));
  expect(member.sort()).toEqual([
    '/api/e2ee/v1/accounts/usr_bob/chains/bundle?limit=64&after=0', '/api/e2ee/v1/accounts/usr_bob/chains/device?limit=64&after=0',
    '/api/e2ee/v1/accounts/usr_carol/chains/bundle?limit=64&after=0', '/api/e2ee/v1/accounts/usr_carol/chains/device?limit=64&after=0',
  ]);
});
