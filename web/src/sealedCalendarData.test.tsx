import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { sealedCalendarData, sealedCalendarDataFor, savedColors, UNREADABLE_TITLE } from './sealedCalendarData';
import { personalCalendars, type PersonalCalendar } from './calendarAccount';
import { syncPersonalItems, type PersonalItem } from './personalItems';
import { calendarCrypto } from './calendarWasm';
import type { CalendarSession } from './calendarSession';

vi.mock('./calendarAccount', () => ({ personalCalendars: vi.fn(), confirmMember: vi.fn(), shareCalendar: vi.fn() }));
vi.mock('./personalItems', () => ({ syncPersonalItems: vi.fn() }));
vi.mock('./calendarWasm', () => ({ calendarCrypto: { expandSkeleton: vi.fn() } }));
afterEach(() => { cleanup(); vi.resetAllMocks(); localStorage.clear(); });

const snapshot = { ID: '', Chain: [], WrapRecord: '', WrappedSeed: '', Metadata: '', Grants: [], Contacts: {} };
const work: PersonalCalendar = { id: 'work', name: 'Work', components: ['VEVENT'], readOnly: false, snapshot };
const lists: PersonalCalendar = { id: 'tasks', name: 'Tasks', components: ['VTODO'], readOnly: false, snapshot };
const closed: PersonalCalendar = { id: 'closed', name: "Calendar that can't be opened here", components: ['VEVENT'], readOnly: true, unreadable: true, snapshot,
  changedMembers: [{ account: 'usr_bob', email: 'bob@example.test', safetyNumber: '11111 22222', head: 'ab' }] };
const session = () => ({ lifetime: new AbortController(), guard: vi.fn(async () => {}) }) as unknown as CalendarSession;
const item = (name: string, extra: Partial<PersonalItem> = {}): PersonalItem => ({
  name, etag: 'e-' + name, partsVersion: 1, title: 'Title ' + name, notes: 'Notes ' + name, date: '',
  wire: { uid: 'uid-' + name, component: 'VEVENT', skeleton: 'SKELETON ' + name, sealed: 'AQ==' }, ...extra,
});

it('lists collections with this browser\'s colours and the right role', async () => {
  localStorage.setItem('kycalendar.calendarColors', JSON.stringify({ work: '#123456', tasks: 'red' }));
  vi.mocked(personalCalendars).mockResolvedValue([work, lists, closed]);
  const s = Object.assign(session(), { identity: { safetyNumber: '', defaultCalendarID: 'tasks' } });
  const rows = await sealedCalendarData(s).listCalendars();
  // The default collection lists first.
  expect(rows.map((r) => [r.id, r.color, r.role, r.kind])).toEqual([
    ['tasks', '', 'owner', 'personal'], ['work', '#123456', 'owner', 'personal'], ['closed', '', 'reader', 'personal'],
  ]);
  expect(savedColors()).toEqual({ work: '#123456' }); // a colour that isn't one is dropped
});

it('lays out each item from its skeleton, shows placeholders at their time and never edits', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, closed]);
  // Even a placeholder that somehow kept text shows none of it.
  const unreadable = item('b', { unreadable: true, etag: '' });
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')], ['b', unreadable]]) });
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (skel) => skel === 'SKELETON a'
    ? [{ uid: 'uid-a', recurrence_id: '20261214T100000Z', all_day: false, start_ms: Date.UTC(2026, 11, 14, 10), end_ms: Date.UTC(2026, 11, 14, 11) },
       { uid: 'uid-a', recurrence_id: '20261215T100000Z', all_day: false, start_ms: Date.UTC(2026, 11, 15, 10), end_ms: Date.UTC(2026, 11, 15, 11) }]
    : [{ uid: 'uid-b', all_day: true, first_date: '2026-12-16', end_date: '2026-12-17' }]);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const from = new Date(Date.UTC(2026, 11, 14)), to = new Date(Date.UTC(2026, 11, 21));
  const events = await data.listEvents(from, to, 'Europe/Berlin', ['work', 'closed']);
  expect(calendarCrypto.expandSkeleton).toHaveBeenCalledWith('SKELETON a', from, to, 'Europe/Berlin');
  // The closed collection is never synced or laid out.
  expect(syncPersonalItems).toHaveBeenCalledOnce();
  expect(events.map((e) => [e.uid, e.title, e.start, e.end, e.all_day, e.recurring, e.editable])).toEqual([
    ['uid-a', 'Title a', '2026-12-14T10:00:00.000Z', '2026-12-14T11:00:00.000Z', false, true, false],
    ['uid-a', 'Title a', '2026-12-15T10:00:00.000Z', '2026-12-15T11:00:00.000Z', false, true, false],
    ['uid-b', UNREADABLE_TITLE, '2026-12-16', '2026-12-17', true, false, false],
  ]);
  expect(JSON.stringify(events[2])).not.toMatch(/Title b|Notes b/);
});

it('a skeleton that does not lay out is skipped; the others still show', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')], ['b', item('b')]]) });
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (skel) => {
    if (skel === 'SKELETON a') throw new Error('Calendar operation failed');
    return [{ uid: 'uid-b', all_day: true, first_date: '2026-12-16', end_date: '2026-12-17' }];
  });
  const data = sealedCalendarData(session());
  await data.listCalendars();
  expect((await data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).map((e) => e.uid)).toEqual(['uid-b']);
});

it('lays out a collection\'s items in overlapping batches, in item order', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const names = Array.from({ length: 40 }, (_, i) => 'i' + i);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map(names.map((n) => [n, item(n)])) });
  let open = 0, most = 0;
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (skel) => {
    most = Math.max(most, ++open);
    await new Promise((r) => setTimeout(r, 40 - Number(skel.slice('SKELETON i'.length))));
    open--;
    return [{ uid: skel, all_day: true, first_date: '2026-12-16', end_date: '2026-12-17' }];
  });
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const events = await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  expect(most).toBe(32);
  expect(events.map((e) => e.title)).toEqual(names.map((n) => 'Title ' + n));
});

it('refuses a range with more instances than the views lay out', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')], ['b', item('b')], ['c', item('c')]]) });
  const many = Array.from({ length: 2000 }, (_, i) => ({ uid: 'u', recurrence_id: String(i), all_day: false, start_ms: i, end_ms: i + 1 }));
  vi.mocked(calendarCrypto.expandSkeleton).mockResolvedValue(many);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  await expect(data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).rejects.toThrow('Too many events');
});

it('syncs each collection from its last snapshot', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const first = { token: 't1', items: new Map<string, PersonalItem>() };
  vi.mocked(syncPersonalItems).mockResolvedValueOnce(first).mockResolvedValueOnce({ token: 't2', items: new Map() });
  vi.mocked(calendarCrypto.expandSkeleton).mockResolvedValue([]);
  const s = session();
  const data = sealedCalendarData(s);
  await data.listCalendars();
  await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  expect(vi.mocked(syncPersonalItems).mock.calls.map((c) => c[3])).toEqual([undefined, first]);
  expect(vi.mocked(syncPersonalItems).mock.calls[0][2]).toBe(s.lifetime.signal);
});

it('keeps syncing from the last good snapshot after a failed sync', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const first = { token: 't1', items: new Map<string, PersonalItem>() };
  vi.mocked(syncPersonalItems)
    .mockResolvedValueOnce(first)
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce({ token: 't3', items: new Map() });
  vi.mocked(calendarCrypto.expandSkeleton).mockResolvedValue([]);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  await expect(data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).rejects.toThrow('offline');
  await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  expect(vi.mocked(syncPersonalItems).mock.calls.map((c) => c[3])).toEqual([undefined, first, first]);
});

it('offers sharing on an owned collection and the key-change review on a closed one', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, closed]);
  const data = sealedCalendarData(session());
  const [open, shut] = await data.listCalendars();
  const { RowActions, RowNote } = data;
  render(<>{RowActions && <RowActions calendar={open} onChanged={() => {}} />}{RowActions && <RowActions calendar={shut} onChanged={() => {}} />}
    {RowNote && <RowNote calendar={shut} onChanged={() => {}} />}{RowNote && <RowNote calendar={open} onChanged={() => {}} />}</>);
  expect(screen.getAllByRole('button', { name: /^Share / }).map((b) => b.getAttribute('aria-label'))).toEqual(['Share Work']);
  expect(screen.getByRole('status').textContent).toContain("confirm a member's new key");
  fireEvent.click(screen.getByRole('button', { name: 'Review key change' }));
  expect(screen.getByText('11111 22222')).toBeTruthy();
});

it('says so when no event lays out, rather than showing an empty calendar', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')], ['b', item('b')]]) });
  vi.mocked(calendarCrypto.expandSkeleton).mockRejectedValue(new Error('unknown time zone'));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  await expect(data.listEvents(new Date(0), new Date(1), 'Mars/Olympus', ['work'])).rejects.toMatchObject({ code: 'layout_failed' });
});

it('keeps one source, and its cache, for the session', () => {
  const s = session();
  expect(sealedCalendarDataFor(s)).toBe(sealedCalendarDataFor(s));
  expect(sealedCalendarDataFor(session())).not.toBe(sealedCalendarDataFor(s));
});
