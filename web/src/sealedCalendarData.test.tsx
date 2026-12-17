import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { sealedCalendarData, sealedCalendarDataFor, savedColors, toTask, UNREADABLE_TITLE } from './sealedCalendarData';
import { createCollection, personalCalendars, type PersonalCalendar } from './calendarAccount';
import { deletePersonalObject, ItemConflict, ItemWriteFailed, putPersonalObject, syncPersonalItems, type PersonalItem } from './personalItems';
import { secureFetch } from './api';
import type { EventBody } from './calendarApi';
import { calendarCrypto } from './calendarWasm';
import type { CalendarSession } from './calendarSession';

vi.mock('./calendarAccount', () => ({ personalCalendars: vi.fn(), confirmMember: vi.fn(), shareCalendar: vi.fn(), createCollection: vi.fn() }));
vi.mock('./personalItems', () => ({
  syncPersonalItems: vi.fn(), putPersonalObject: vi.fn(), deletePersonalObject: vi.fn(), encodeBase64: () => 'TUVUQQ==',
  ItemConflict: class ItemConflict extends Error {},
  ItemWriteFailed: class ItemWriteFailed extends Error { constructor(readonly status: number, readonly code = '') { super('failed'); } },
}));
vi.mock('./api', () => ({ secureFetch: vi.fn() }));
vi.mock('./calendarWasm', () => ({ calendarCrypto: {
  expandSkeleton: vi.fn(), newPersonalEvent: vi.fn(), newPersonalTask: vi.fn(), editPersonalTask: vi.fn(), editPersonalEvent: vi.fn(), deletePersonalOccurrence: vi.fn(), sealPersonalMetadata: vi.fn(),
} }));
afterEach(() => { cleanup(); vi.resetAllMocks(); localStorage.clear(); });

const snapshot = { ID: '', Chain: [], WrapRecord: '', WrappedSeed: '', Metadata: '', Grants: [], Contacts: {} };
const work: PersonalCalendar = { id: 'work', name: 'Work', components: ['VEVENT'], readOnly: false, snapshot };
const lists: PersonalCalendar = { id: 'tasks', name: 'Tasks', components: ['VTODO'], readOnly: false, snapshot };
const closed: PersonalCalendar = { id: 'closed', name: "Calendar that can't be opened here", components: ['VEVENT'], readOnly: true, unreadable: true, snapshot,
  changedMembers: [{ account: 'usr_bob', email: 'bob@example.test', safetyNumber: '11111 22222', head: 'ab' }] };
const session = () => ({ lifetime: new AbortController(), guard: vi.fn(async () => {}),
  writeProof: vi.fn(async (method: string, path: string) => 'proof ' + method + ' ' + path) }) as unknown as CalendarSession;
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

// Writes: one item 'a' the holder wrote, in the writable collection.
async function writableData(extra: Partial<PersonalItem> = {}, calendars = [work]) {
  vi.mocked(personalCalendars).mockResolvedValue(calendars);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a.ics', item('a.ics', { editable: true, ...extra })]]) });
  vi.mocked(calendarCrypto.expandSkeleton).mockResolvedValue([
    { uid: 'uid-a.ics', recurrence_id: '20261214T100000Z', all_day: false, start_ms: Date.UTC(2026, 11, 14, 10), end_ms: Date.UTC(2026, 11, 14, 11) }]);
  const s = session();
  const data = sealedCalendarData(s);
  await data.listCalendars();
  const [ev] = await data.listEvents(new Date(0), new Date(1), 'UTC', calendars.map((c) => c.id));
  return { data, ev, s };
}
const body: EventBody = { title: 'T', location: 'L', description: 'D', start: '2026-12-14T10:00', end: '2026-12-14T11:00', all_day: false,
  zone: 'Europe/Berlin', repeat: { freq: 'weekly', weekdays: ['MO'] } };
const fields = { title: 'T', location: 'L', description: 'D', start: '2026-12-14T10:00', end: '2026-12-14T11:00', all_day: false,
  zone: 'Europe/Berlin', repeat: { freq: 'weekly', weekdays: ['MO'] } };
const sealedOut = { skeleton: 'S', sealed: new Uint8Array([1]) };

it('edits only what this browser wrote, in a writable calendar', async () => {
  expect((await writableData()).ev.editable).toBe(true);
  expect((await writableData({ editable: false })).ev.editable).toBe(false); // another app added parts
  expect((await writableData({}, [{ ...work, readOnly: true }])).ev.editable).toBe(false);
});

it('seals an edit of the item as read and sends it with its version', async () => {
  const { data, ev, s } = await writableData();
  vi.mocked(calendarCrypto.editPersonalEvent).mockResolvedValue(sealedOut);
  await data.updateEvent!(ev, { ...body, scope: 'this', recurrence_id: ev.recurrence_id });
  expect(s.guard).toHaveBeenCalledWith(true);
  const [, wire, edit] = vi.mocked(calendarCrypto.editPersonalEvent).mock.calls[0];
  expect(wire).toEqual(item('a.ics').wire);
  expect(edit).toEqual({ fields, scope: 'this', recurrence_id: '20261214T100000Z' });
  const put = vi.mocked(putPersonalObject).mock.calls[0];
  expect([put[3], put[4], put[5]?.etag]).toEqual(['a.ics', sealedOut, 'e-a.ics']);
  // A view older than what was read is a conflict, sealed nothing; so is a server refusal.
  await expect(data.updateEvent!({ ...ev, etag: 'old' }, body)).rejects.toMatchObject({ status: 412 });
  expect(calendarCrypto.editPersonalEvent).toHaveBeenCalledOnce();
  vi.mocked(putPersonalObject).mockRejectedValueOnce(new ItemConflict());
  await expect(data.updateEvent!(ev, body)).rejects.toMatchObject({ status: 412 });
  // What a hosted event cannot keep is refused, not dropped silently.
  await expect(data.updateEvent!(ev, { ...body, attendees: ['a@example.test'] })).rejects.toMatchObject({ code: 'hosted_fields' });
  await expect(data.updateEvent!(ev, { ...body, resources: ['room'] })).rejects.toMatchObject({ code: 'hosted_fields' });
});

it('shows a changed occurrence with its own text, so moving it keeps that text', async () => {
  const { data, ev } = await writableData({ location: 'Series room',
    overrides: { '20261214T100000Z': { title: 'Own title', notes: 'Own notes', location: 'Own room' } } });
  expect([ev.title, ev.description, ev.location]).toEqual(['Own title', 'Own notes', 'Own room']);
  // An All-events edit starts from the series' text.
  expect(ev.series_text).toEqual({ title: 'Title a.ics', description: 'Notes a.ics', location: 'Series room' });
  // The form or a drag sends the occurrence's fields as shown.
  vi.mocked(calendarCrypto.editPersonalEvent).mockResolvedValue(sealedOut);
  await data.updateEvent!(ev, { ...body, title: ev.title, description: ev.description ?? '', location: ev.location ?? '', scope: 'this', recurrence_id: ev.recurrence_id });
  const [, , edit] = vi.mocked(calendarCrypto.editPersonalEvent).mock.calls[0];
  expect((edit as { fields: { title: string; description: string; location: string } }).fields)
    .toMatchObject({ title: 'Own title', description: 'Own notes', location: 'Own room' });
  // Another occurrence keeps the series' text.
  const other = await writableData({ location: 'Series room', overrides: { '20261215T100000Z': { title: 'x', notes: 'x', location: 'x' } } });
  expect([other.ev.title, other.ev.description, other.ev.location]).toEqual(['Title a.ics', 'Notes a.ics', 'Series room']);
  expect(other.ev.series_text).toBeUndefined();
});

it('carries the series\' own all-day status beside its dates', async () => {
  // A timed occurrence of an all-day series.
  const { ev } = await writableData({ series_start: '2026-12-01', series_end: '2026-12-02', all_day: true });
  expect([ev.all_day, ev.series_all_day, ev.series_start]).toEqual([false, true, '2026-12-01']);
  // Without the series' times, the occurrence stands in for them.
  const bare = await writableData();
  expect(bare.ev.series_all_day).toBe(false);
});

it('deletes one occurrence by sealing the series again, and the object when nothing is left', async () => {
  const { data, ev } = await writableData();
  vi.mocked(calendarCrypto.deletePersonalOccurrence).mockResolvedValueOnce(sealedOut).mockResolvedValueOnce({ delete: true });
  await data.deleteEvent!(ev, 'this');
  expect(vi.mocked(calendarCrypto.deletePersonalOccurrence).mock.calls[0][2]).toBe('20261214T100000Z');
  expect(putPersonalObject).toHaveBeenCalledOnce();
  await data.deleteEvent!(ev, 'this');
  await data.deleteEvent!(ev, 'all');
  expect(calendarCrypto.deletePersonalOccurrence).toHaveBeenCalledTimes(2);
  expect(vi.mocked(deletePersonalObject).mock.calls.map((c) => c[3].etag)).toEqual(['e-a.ics', 'e-a.ics']);
});

it('creates under a fresh UID, and a retry of a lost answer under the same one', async () => {
  const { data } = await writableData();
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue(sealedOut);
  const uidOf = (call: number) => (vi.mocked(calendarCrypto.newPersonalEvent).mock.calls[call][1] as { uid: string }).uid;
  const there = (uid: string, extra: Partial<PersonalItem> = {}) => vi.mocked(syncPersonalItems).mockResolvedValueOnce({ token: 't', items: new Map([
    [uid + '.ics', item(uid + '.ics', { title: 'T', wire: { uid, component: 'VEVENT', skeleton: 'S', sealed: 'AQ==' }, ...extra })]]) });
  const lost = () => vi.mocked(putPersonalObject).mockRejectedValueOnce(new TypeError('network'));
  const exists = () => vi.mocked(putPersonalObject).mockRejectedValueOnce(new ItemConflict());

  // The first try landed: the retry finds the object there, and it opens as this event.
  lost();
  await expect(data.createEvent!('work', body)).rejects.toThrow('network');
  const uid = uidOf(0);
  there(uid);
  exists();
  expect((await data.createEvent!('work', body)).uid).toBe(uid);
  expect(uidOf(1)).toBe(uid);
  expect(vi.mocked(calendarCrypto.newPersonalEvent).mock.calls[1][2]).toEqual(fields);
  expect(vi.mocked(putPersonalObject).mock.calls.map((c) => [c[3], c[5]])).toEqual([[uid + '.ics', undefined], [uid + '.ics', undefined]]);
  // The next event is a new one.
  vi.mocked(putPersonalObject).mockResolvedValue(undefined);
  expect((await data.createEvent!('work', body)).uid).not.toBe(uid);
  // "Exists" is not success when the object there does not open, or is another event; that
  // refusal also ends the retry, so the next try is a new event.
  for (const extra of [{ unreadable: true as const }, { title: 'other' }]) {
    lost();
    await expect(data.createEvent!('work', body)).rejects.toThrow('network');
    const pending = uidOf(vi.mocked(calendarCrypto.newPersonalEvent).mock.calls.length - 1);
    there(pending, extra);
    exists();
    await expect(data.createEvent!('work', body)).rejects.toMatchObject({ status: 412 });
    vi.mocked(putPersonalObject).mockResolvedValueOnce(undefined);
    expect((await data.createEvent!('work', body)).uid).not.toBe(pending);
  }
  // A check that fails keeps the UID: the next try checks the same object again.
  lost();
  await expect(data.createEvent!('work', body)).rejects.toThrow('network');
  const checking = uidOf(vi.mocked(calendarCrypto.newPersonalEvent).mock.calls.length - 1);
  exists();
  vi.mocked(syncPersonalItems).mockRejectedValueOnce(new TypeError('sync lost'));
  await expect(data.createEvent!('work', body)).rejects.toThrow('sync lost');
  there(checking);
  exists();
  expect((await data.createEvent!('work', body)).uid).toBe(checking);
  // A different event after a lost answer is new too, and a first try's "exists" is a failure.
  exists();
  await expect(data.createEvent!('work', { ...body, title: 'other' })).rejects.toMatchObject({ status: 412 });
  // A retry the server refuses for another reason (409) is a failure, not a landed create.
  vi.mocked(putPersonalObject).mockRejectedValueOnce(new TypeError('connection lost')).mockRejectedValueOnce(new ItemWriteFailed(409, 'rotate_required'));
  await expect(data.createEvent!('work', { ...body, title: 'third' })).rejects.toThrow('connection lost');
  await expect(data.createEvent!('work', { ...body, title: 'third' })).rejects.toBeInstanceOf(ItemWriteFailed);
  await expect(data.createEvent!('closed', body)).rejects.toMatchObject({ status: 403 });
});

it('creates a calendar sealed for one kind and keeps its colour in this browser', async () => {
  const { data } = await writableData();
  const created = await data.createCalendar!({ name: 'Errands', color: '#abcdef', components: ['VTODO'] });
  expect(vi.mocked(createCollection).mock.calls[0].slice(1)).toEqual([created.id, 'Errands', 'VTODO']);
  expect(savedColors()).toEqual({ [created.id]: '#abcdef' });
  await expect(data.createCalendar!({ name: 'Both', components: ['VEVENT', 'VTODO'] })).rejects.toMatchObject({ code: 'one_component' });
  expect(createCollection).toHaveBeenCalledOnce();
});

it('renames with a sealed name and never sends the colour', async () => {
  const { data, s } = await writableData();
  vi.mocked(calendarCrypto.sealPersonalMetadata).mockResolvedValue(new Uint8Array([1]));
  vi.mocked(secureFetch).mockResolvedValue(new Response('{}', { status: 200 }));
  const row = await data.patchCalendar!('work', { name: 'Job', color: '#00ff00' });
  expect(row).toMatchObject({ name: 'Job', color: '#00ff00' });
  expect(s.guard).toHaveBeenCalledWith(true);
  expect(vi.mocked(calendarCrypto.sealPersonalMetadata).mock.calls[0][1]).toBe('Job');
  const [url, init] = vi.mocked(secureFetch).mock.calls[0];
  expect([url, init?.method, init?.body]).toEqual(['/api/e2ee/v1/calendars/work/metadata', 'PUT', JSON.stringify({ sealed_metadata: 'TUVUQQ==' })]);
  expect((init?.headers as Record<string, string>)['X-Ky-Device-Proof']).toBe('proof PUT /api/e2ee/v1/calendars/work/metadata');
  // A colour alone touches only this browser.
  await data.patchCalendar!('work', { name: 'Work', color: '#111111' });
  expect(secureFetch).toHaveBeenCalledOnce();
  expect(savedColors().work).toBe('#111111');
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

// Tasks: one list with an open task the holder wrote and a placeholder.
const taskWire = { status: 'NEEDS-ACTION', completed_at: '', percent: 0, priority: 1, due: '2026-12-20', start: '', duration_min: 0,
  estimate_min: 30, tags: ['home'], parent: '', rrule: '', repeat_from_completion: false, habit: false, reminders: [], created: '', modified: '' };
async function taskData() {
  vi.mocked(personalCalendars).mockResolvedValue([work, lists]);
  const open = item('t.ics', { editable: true, task: taskWire, wire: { uid: 'uid-t', component: 'VTODO', skeleton: 'S', sealed: 'AQ==' } });
  const closed = item('u.ics', { unreadable: true, etag: '', wire: { uid: 'uid-u', component: 'VTODO', sealed: '',
    skeleton: 'BEGIN:VTODO\r\nUID:uid-u\r\nSTATUS:COMPLETED\r\nDUE;VALUE=DATE:20261224\r\nEND:VTODO' } });
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['t.ics', open], ['u.ics', closed]]) });
  const s = session();
  const data = sealedCalendarData(s);
  await data.tasks.listLists();
  return { data, s };
}

it('lists sealed tasks by the Tasks API rules, with placeholders that keep no content', async () => {
  const { data } = await taskData();
  const open = await data.tasks.listTasks({});
  expect(open.map((t) => [t.uid, t.title, t.due, t.priority, t.estimate_min, t.tags, t.editable])).toEqual([['uid-t', 'Title t.ics', '2026-12-20', 1, 30, ['home'], true]]);
  // The placeholder shows what its skeleton says, completed on its date, and nothing else.
  const [done] = await data.tasks.listTasks({ status: ['completed'] });
  expect([done.uid, done.title, done.status, done.due, done.editable]).toEqual(['uid-u', UNREADABLE_TITLE, 'COMPLETED', '2026-12-24', false]);
  expect(JSON.stringify(done)).not.toMatch(/Title u|Notes u/);
  // Only the task list is read, and the calendar view's "Task:" items come from the same rules.
  expect(vi.mocked(syncPersonalItems).mock.calls.every((c) => c[0].id === 'tasks')).toBe(true);
  expect((await data.listTasks(['tasks'])).map((t) => t.uid)).toEqual(['uid-t']);
  expect(data.tasksPage).toBe(true);
  expect(toTask('tasks', item('x', { editable: true, task: taskWire }), false).editable).toBe(false); // a read-only list
});

it('lists tasks on a page opened straight onto Tasks, before anything listed the lists', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, lists]);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['t.ics',
    item('t.ics', { editable: true, task: taskWire, wire: { uid: 'uid-t', component: 'VTODO', skeleton: 'S', sealed: 'AQ==' } })]]) });
  const data = sealedCalendarData(session());
  // Both effects start together on mount: the tasks load must not run on an empty list.
  const [, open] = await Promise.all([data.tasks.listLists(), data.tasks.listTasks({})]);
  expect(open.map((t) => t.uid)).toEqual(['uid-t']);
  expect((await sealedCalendarData(session()).tasks.listTasks({})).map((t) => t.uid)).toEqual(['uid-t']);
});

it('creates, changes and deletes sealed tasks with their preconditions', async () => {
  const { data, s } = await taskData();
  const [t] = await data.tasks.listTasks({});
  vi.mocked(calendarCrypto.newPersonalTask).mockResolvedValue(sealedOut);
  vi.mocked(calendarCrypto.editPersonalTask).mockResolvedValue(sealedOut);
  const uid = await data.tasks.createTask('tasks', { title: 'New', due: '2026-12-21', files: [] });
  expect(vi.mocked(calendarCrypto.newPersonalTask).mock.calls[0].slice(1)).toEqual([{ uid, component: 'VTODO' }, { title: 'New', due: '2026-12-21' }]);
  expect(vi.mocked(putPersonalObject).mock.calls[0][3]).toBe(uid + '.ics');
  await data.tasks.patchTask(t, { status: 'COMPLETED' });
  const [, wire, edit] = vi.mocked(calendarCrypto.editPersonalTask).mock.calls[0];
  expect(wire).toMatchObject({ uid: 'uid-t', component: 'VTODO' });
  expect(edit).toEqual({ body: { status: 'COMPLETED' }, zone: expect.any(String) });
  expect(vi.mocked(putPersonalObject).mock.calls[1][5]?.etag).toBe('e-t.ics');
  expect(s.guard).toHaveBeenCalledWith(true);
  await data.tasks.deleteTask(t);
  expect(vi.mocked(deletePersonalObject).mock.calls[0][3].name).toBe('t.ics');
  // A stale view, a subtask, a file or an image are refused before anything is sealed.
  await expect(data.tasks.patchTask({ ...t, etag: 'old' }, { title: 'x' })).rejects.toMatchObject({ status: 412 });
  await expect(data.tasks.createTask('tasks', { title: 'Sub', parent: 'uid-t' })).rejects.toMatchObject({ code: 'hosted_fields' });
  await expect(data.tasks.patchTask(t, { files: [{ name: 'f', url: 'https://x' }] })).rejects.toMatchObject({ code: 'hosted_fields' });
  await expect(data.tasks.createTask('tasks', { title: 'Img', image: { name: 'i', data: '' } })).rejects.toMatchObject({ code: 'hosted_fields' });
  await expect(data.tasks.createTask('work', { title: 'Not a list' })).rejects.toMatchObject({ status: 403 });
  expect(calendarCrypto.newPersonalTask).toHaveBeenCalledOnce();
  expect(calendarCrypto.editPersonalTask).toHaveBeenCalledOnce();
  expect([data.tasks.flagged, data.tasks.review, data.tasks.extras, !!data.tasks.areas, !!data.tasks.views, !!data.tasks.deleteList]).toEqual([false, false, false, false, false, false]);
});
