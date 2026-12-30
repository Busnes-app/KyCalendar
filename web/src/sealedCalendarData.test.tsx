import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { eventView, sealedCalendarData, sealedCalendarDataFor, savedColors, toTask, UNREADABLE_TITLE } from './sealedCalendarData';
import { calendarMembers, changeAccess, confirmMember, createCollection, finishAccess, listedCalendars, otherCalendars, personalCalendars, type PersonalCalendar } from './calendarAccount';
import { deletePersonalObject, ItemConflict, ItemWriteFailed, putPersonalObject, syncPersonalItems, type PersonalItem } from './personalItems';
import { ReloadRequired, secureFetch } from './api';
import type { EventBody } from './calendarApi';
import { calendarCrypto } from './calendarWasm';
import type { CalendarSession } from './calendarSession';
import { sawGrant } from './grantMarks';
import { CalendarDataContext } from './calendarData';
import { CalendarSidebar } from './components/CalendarSidebar';

vi.mock('./calendarAccount', () => ({ personalCalendars: vi.fn(), listedCalendars: vi.fn(), otherCalendars: vi.fn(), confirmMember: vi.fn(), shareCalendar: vi.fn(), createCollection: vi.fn(), finishAccess: vi.fn(async () => {}), changeAccess: vi.fn(), calendarMembers: vi.fn(async () => []),
  closedName: (shared: boolean) => (shared ? 'Closed, shared' : 'Closed') }));
vi.mock('./personalItems', () => ({
  syncPersonalItems: vi.fn(), putPersonalObject: vi.fn(), deletePersonalObject: vi.fn(), encodeBase64: (b: Uint8Array) => btoa(String.fromCharCode(...b)),
  keyChanged: 'rotate_required', keyChangedText: 'The key changed.', errorCode: async (r: Response) => ((await r.json().catch(() => ({}))) as { code?: string }).code ?? '',
  ItemConflict: class ItemConflict extends Error {},
  ItemWriteFailed: class ItemWriteFailed extends Error { constructor(readonly status: number, readonly code = '') { super('failed'); } },
}));
vi.mock('./api', async (real) => ({ ...await real<typeof import('./api')>(), secureFetch: vi.fn() }));
vi.mock('./calendarWasm', () => ({ calendarCrypto: {
  expandSkeleton: vi.fn(), newPersonalEvent: vi.fn(), newPersonalTask: vi.fn(), editPersonalTask: vi.fn(), editPersonalEvent: vi.fn(), deletePersonalOccurrence: vi.fn(), sealPersonalMetadata: vi.fn(),
  parseImport: vi.fn(), sealImportedObject: vi.fn(), exportBegin: vi.fn(), exportItem: vi.fn(), exportEnd: vi.fn(),
} }));
// A source listens to the page until its session ends.
const sessions: AbortController[] = [];
afterEach(() => { for (const s of sessions.splice(0)) s.abort(); cleanup(); vi.resetAllMocks(); localStorage.clear(); });
beforeEach(() => { vi.mocked(syncPersonalItems).mockResolvedValue({ token: '', items: new Map() }); });

const snapshot = { ID: '', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} };
const work: PersonalCalendar = { id: 'work', name: 'Work', named: true, components: ['VEVENT'], readOnly: false, snapshot };
const lists: PersonalCalendar = { id: 'tasks', name: 'Tasks', named: true, components: ['VTODO'], readOnly: false, snapshot };
const closed: PersonalCalendar = { id: 'closed', name: "Calendar that can't be opened here", components: ['VEVENT'], readOnly: true, unreadable: true, snapshot,
  changedMembers: [{ account: 'usr_bob', email: 'bob@example.test', safetyNumber: '11111 22222', head: 'ab' }] };
const session = () => {
  const lifetime = new AbortController();
  sessions.push(lifetime);
  return { lifetime, guard: vi.fn(async () => {}),
    writeProof: vi.fn(async (method: string, path: string) => 'proof ' + method + ' ' + path) } as unknown as CalendarSession;
};
const item = (name: string, extra: Partial<PersonalItem> = {}): PersonalItem => ({
  name, etag: 'e-' + name, partsVersion: 1, title: 'Title ' + name, notes: 'Notes ' + name, date: '',
  wire: { uid: 'uid-' + name, component: 'VEVENT', skeleton: 'SKELETON ' + name, sealed: 'AQ==' }, ...extra,
});

it('lists collections with this browser\'s colours and the right role', async () => {
  localStorage.setItem('kycalendar.calendarColors', JSON.stringify({ work: '#123456', tasks: 'red' }));
  vi.mocked(personalCalendars).mockResolvedValue([work, lists, closed]);
  const s = Object.assign(session(), { identity: { safetyNumber: '', defaultCalendarID: 'tasks', email: '' } });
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

it('shows the user\'s own events first, then as many invitations as there is room for', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const from = (answer: string) => ({ organizer: 'ann@x.test', mine: false, ended: false, mark: false, answer, guests: [] }) as unknown as PersonalItem['meeting'];
  const items = [...Array.from({ length: 4 }, (_, i) => item('i' + i, { meeting: from('NEEDS-ACTION') })), item('yes', { meeting: from('ACCEPTED') }),
    item('mine', { meeting: { ...from('')!, mine: true } }), item('own')];
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map(items.map((i) => [i.name, i])) });
  let each = 1200;
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (uid) => Array.from({ length: each }, (_, i) => ({ uid, recurrence_id: String(i), all_day: false, start_ms: i, end_ms: i + 1 })));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const titles = async () => {
    const events = await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
    return [[...new Set(events.map((e) => e.title))], events.length, data.cutShort!(events)];
  };
  expect(await titles()).toEqual([['Title mine', 'Title own', 'Title yes', 'Title i0'], 4800, true]);
  each = 10;
  expect(await titles()).toEqual([['Title mine', 'Title own', 'Title yes', 'Title i0', 'Title i1', 'Title i2', 'Title i3'], 70, false]);
  each = 3000; // the user's own alone are too many
  await expect(titles()).rejects.toThrow('Too many events');
});

it('lays out calendars of others before invitations nobody answered', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, theirs]);
  const from = (answer: string) => ({ organizer: 'ann@x.test', mine: false, ended: false, mark: false, answer, guests: [] }) as unknown as PersonalItem['meeting'];
  const mine = [item('new', { meeting: from('NEEDS-ACTION') }), item('yes', { meeting: from('ACCEPTED') }), item('own')];
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => ({ token: 't', items: new Map((c.id === 'work' ? mine : [item('shared')]).map((i) => [i.name, i])) }));
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (uid) => Array.from({ length: 1500 }, (_, i) => ({ uid, recurrence_id: String(i), all_day: false, start_ms: i, end_ms: i + 1 })));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  await waitFor(async () => {
    const events = await data.listEvents(new Date(0), new Date(1), 'UTC', ['work', theirs.id]);
    expect([[...new Set(events.map((e) => e.title))], data.cutShort!(events)]).toEqual([['Title own', 'Title yes', 'Title shared'], true]);
  });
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
  const data = sealedCalendarDataFor(session(), undefined, true);
  const [open, shut] = await data.listCalendars();
  const { RowActions, RowNote } = data;
  render(<>{RowActions && <RowActions calendar={open} onChanged={() => {}} />}{RowActions && <RowActions calendar={shut} onChanged={() => {}} />}
    {RowNote && <RowNote calendar={shut} onChanged={() => {}} />}{RowNote && <RowNote calendar={open} onChanged={() => {}} />}</>);
  expect(screen.getAllByRole('button', { name: /^Share / }).map((b) => b.getAttribute('aria-label'))).toEqual(['Share Work']);
  expect(screen.getByRole('status').textContent).toContain("confirm a member's new key");
  fireEvent.click(screen.getByRole('button', { name: 'Review key change' }));
  expect(screen.getByText('11111 22222')).toBeTruthy();
});

const theirs: PersonalCalendar = { ...work, id: 'theirs', name: 'Garden', shared: { owner: 'ann@example.test' } };

it('finishes an interrupted stop once, without holding up the list, then has the page read again', async () => {
  const due: PersonalCalendar = { ...work, readOnly: true, due: true, unfinished: true };
  vi.mocked(personalCalendars).mockResolvedValue([due]);
  let finish!: () => void;
  vi.mocked(finishAccess).mockReturnValueOnce(new Promise<void>((resolve) => { finish = resolve; }));
  const s = session();
  const data = sealedCalendarData(s);
  const told = vi.fn();
  data.onLate!(told);
  // The list is there while the key change is still under way.
  expect((await data.listCalendars()).map((r) => r.role)).toEqual(['reader']);
  expect(finishAccess).toHaveBeenCalledExactlyOnceWith(s, due);
  await data.listCalendars();
  expect(finishAccess).toHaveBeenCalledOnce();
  expect(told).not.toHaveBeenCalled();
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  finish();
  await waitFor(() => expect(told).toHaveBeenCalled());
  expect((await data.listCalendars()).map((r) => r.role)).toEqual(['owner']);
  // Opened again later, it is tried again; refused, it stays view only, says so, and is left alone.
  vi.mocked(personalCalendars).mockResolvedValue([due]);
  vi.mocked(finishAccess).mockRejectedValue(new Error('refused'));
  await data.listCalendars();
  const [row] = await data.listCalendars();
  expect(finishAccess).toHaveBeenCalledTimes(2);
  expect(row.role).toBe('reader');
  const { RowNote } = data;
  render(<>{RowNote && <RowNote calendar={row} onChanged={() => {}} />}</>);
  expect(screen.getByRole('status').textContent).toMatch(/until its new key is saved/);
});

it('offers to stop sharing with a member whose key changed', async () => {
  vi.stubGlobal('confirm', () => true);
  const shut: PersonalCalendar = { ...work, unreadable: true, readOnly: true, changedMembers: [{ account: 'usr_bob', email: 'bob@example.test', safetyNumber: '1', head: 'a' }] };
  vi.mocked(personalCalendars).mockResolvedValue([shut]);
  const { RowNote, listCalendars } = sealedCalendarData(session());
  const [row] = await listCalendars();
  const changed = vi.fn();
  render(<>{RowNote && <RowNote calendar={row} onChanged={changed} />}</>);
  fireEvent.click(screen.getByRole('button', { name: 'Review key change' }));
  fireEvent.click(screen.getByRole('button', { name: 'Stop sharing with bob@example.test' }));
  await waitFor(() => expect(changed).toHaveBeenCalledOnce());
  expect(changeAccess).toHaveBeenCalledExactlyOnceWith(expect.anything(), shut, 'usr_bob', '', 'Work');
  vi.unstubAllGlobals();
});

it("offers the last name shown when a finished key change left a calendar without one", async () => {
  const s = session();
  const { RowNote, listCalendars } = sealedCalendarData(s);
  const { named: _, ...unnamed } = { ...work, name: 'Unnamed calendar', named: undefined };
  const row = async (c: PersonalCalendar) => {
    vi.mocked(personalCalendars).mockResolvedValue([c]);
    const [r] = await listCalendars();
    cleanup();
    const changed = vi.fn();
    render(<>{RowNote && <RowNote calendar={r} onChanged={changed} />}</>);
    return changed;
  };
  // One this page never saw named asks for a name.
  const asked = await row(unnamed);
  expect(screen.queryByRole('button', { name: 'Keep this name' })).toBeNull();
  vi.mocked(calendarCrypto.sealPersonalMetadata).mockResolvedValueOnce(new Uint8Array([1]));
  vi.mocked(secureFetch).mockResolvedValueOnce(new Response(null, { status: 204 }));
  fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), { target: { value: ' Plans ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save name' }));
  await waitFor(() => expect(asked).toHaveBeenCalledOnce());
  expect(calendarCrypto.sealPersonalMetadata).toHaveBeenLastCalledWith(unnamed.snapshot, 'Plans');
  await row({ ...work, named: true });
  expect(screen.queryByRole('button')).toBeNull();
  // Not before its new key is saved.
  await row({ ...unnamed, due: true, readOnly: true });
  expect(screen.queryByRole('button')).toBeNull();
  const changed = await row(unnamed);
  expect(screen.getByRole('status').textContent).toMatch(/It was “Work”/);
  vi.mocked(calendarCrypto.sealPersonalMetadata).mockResolvedValue(new Uint8Array([1]));
  vi.mocked(secureFetch).mockResolvedValueOnce(new Response(null, { status: 500 }));
  fireEvent.click(screen.getByRole('button', { name: 'Keep this name' }));
  await screen.findByRole('alert');
  expect(changed).not.toHaveBeenCalled();
  vi.mocked(secureFetch).mockResolvedValueOnce(new Response(null, { status: 204 }));
  fireEvent.click(screen.getByRole('button', { name: 'Keep this name' }));
  await waitFor(() => expect(changed).toHaveBeenCalledOnce());
  expect(calendarCrypto.sealPersonalMetadata).toHaveBeenLastCalledWith(unnamed.snapshot, 'Work');
});

it('keeps an existing share manageable while no new one can be made, view only or not', async () => {
  const given = { ...snapshot, Grants: ['AQ=='] };
  const bob = { account: 'usr_bob', email: 'bob@example.test', role: 'editor' as const, waiting: false };
  vi.mocked(calendarMembers).mockResolvedValue([bob]);
  vi.stubGlobal('confirm', () => true);
  const show = async (c: PersonalCalendar, sharing: boolean) => {
    cleanup();
    vi.mocked(personalCalendars).mockResolvedValue([c]);
    const { RowActions, listCalendars } = sealedCalendarDataFor(session(), undefined, sharing);
    const [row] = await listCalendars();
    render(<>{RowActions && <RowActions calendar={row} onChanged={() => {}} />}</>);
  };
  for (const on of [false, true]) {
    for (const c of [{ ...work, snapshot: given }, { ...work, snapshot: given, readOnly: true, due: true as const }]) {
      const more = on && !c.readOnly;
      await show(c, on);
      fireEvent.click(screen.getByRole('button', { name: more ? 'Share Work' : 'Sharing of Work' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Stop sharing with bob@example.test' }));
      await waitFor(() => expect(changeAccess).toHaveBeenLastCalledWith(expect.anything(), c, 'usr_bob', '', 'Work'));
      expect(!!screen.queryByLabelText("Member's email")).toBe(more);
    }
  }
  expect(changeAccess).toHaveBeenCalledTimes(4);
  // Never shared: nothing to manage, and nothing to start either.
  await show(work, false);
  expect(screen.queryByRole('button')).toBeNull();
  await show(work, true);
  expect(screen.getByRole('button', { name: 'Share Work' })).toBeTruthy();
  vi.unstubAllGlobals();
});

it('lists a calendar of somebody else last, never as the user\'s to manage, and says whose it is', async () => {
  const seen = { ...theirs, id: 'seen', readOnly: true, subscribed: true as const };
  vi.mocked(personalCalendars).mockResolvedValue([theirs, seen, work]);
  const data = sealedCalendarData(session());
  const rows = await data.listCalendars();
  expect(rows.map((r) => [r.id, r.role, r.shared_by])).toEqual([['work', 'owner', undefined], ['theirs', 'editor', 'ann@example.test'], ['seen', 'reader', 'ann@example.test']]);
  expect(rows[2].subscription).toBeUndefined();
  const { RowActions, RowNote } = data;
  render(<>{rows.slice(1).map((r) => <div key={r.id}>{RowActions && <RowActions calendar={r} onChanged={() => {}} />}{RowNote && <RowNote calendar={r} onChanged={() => {}} />}</div>)}</>);
  expect(screen.queryByRole('button')).toBeNull();
  expect(screen.getAllByText('ann@example.test').map((e) => e.parentElement!.textContent)).toEqual(['From ann@example.test', 'From ann@example.test · view only']);
  await expect(data.patchCalendar!('theirs', { name: 'Mine' })).rejects.toThrow(/read-only/);
  await expect(data.createEvent!('seen', body)).rejects.toThrow(/read-only/);
  expect(secureFetch).not.toHaveBeenCalled();
  expect(putPersonalObject).not.toHaveBeenCalled();
});

it('opens a calendar from someone new only once the user accepts the identity shown', async () => {
  const owner = { account: 'usr_ann', email: 'ann@example.test', safetyNumber: '33333 44444', head: 'cd' };
  vi.mocked(personalCalendars).mockResolvedValue([work, { ...closed, name: 'Shared calendar', changedMembers: [], shared: { owner: owner.email }, newOwner: owner }]);
  const s = session();
  const data = sealedCalendarData(s);
  const [, row] = await data.listCalendars();
  const changed = vi.fn();
  const { RowNote } = data;
  render(<>{RowNote && <RowNote calendar={row} onChanged={changed} />}</>);
  fireEvent.click(screen.getByRole('button', { name: 'Review and open' }));
  expect(screen.getByText('33333 44444')).toBeTruthy();
  expect(confirmMember).not.toHaveBeenCalled();
  vi.mocked(confirmMember).mockRejectedValueOnce(new Error('The confirmation stopped before it finished. Try again.'));
  fireEvent.click(screen.getByRole('button', { name: 'Open calendar' }));
  expect((await screen.findByRole('alert')).textContent).toMatch(/Try again/);
  expect(changed).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Open calendar' }));
  await waitFor(() => expect(changed).toHaveBeenCalledOnce());
  expect(vi.mocked(confirmMember).mock.calls.at(1)).toEqual([s, 'usr_ann', 'cd', { address: 'ann@example.test', shared: 'closed' }]);
});

it('says that the owner has another address now, and offers nothing', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([{ ...closed, name: 'Shared calendar', changedMembers: [], shared: { owner: '' }, ownerMoved: true }]);
  const data = sealedCalendarData(session());
  const [row] = await data.listCalendars();
  const { RowNote } = data;
  render(<>{RowNote && <RowNote calendar={row} onChanged={() => {}} />}</>);
  expect(screen.getByRole('status').textContent).toContain("an address that isn't theirs now");
  expect(screen.queryByRole('button')).toBeNull();
});

it('a changed owner key is confirmed as a change, never as someone new', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([{ ...closed, shared: { owner: 'bob@example.test' }, changedMembers: [{ ...closed.changedMembers![0], newEmail: 'robert\u202e@example.test' }] }]);
  const s = session();
  const data = sealedCalendarData(s);
  const [row] = await data.listCalendars();
  const { RowNote } = data;
  render(<>{RowNote && <RowNote calendar={row} onChanged={() => {}} />}</>);
  expect(screen.getByRole('status').textContent).toContain("its owner's new key");
  fireEvent.click(screen.getByRole('button', { name: 'Review key change' }));
  expect(screen.getByText('robert@example.test').parentElement!.textContent).toBe('Their address is now robert@example.test.');
  fireEvent.click(screen.getByRole('button', { name: /confirm their new key/ }));
  await waitFor(() => expect(confirmMember).toHaveBeenCalledWith(s, 'usr_bob', 'ab', { address: 'robert\u202e@example.test' }));
});

it('a shared calendar that cannot be read, or holds too much, never hides the user\'s own', async () => {
  const theirTasks: PersonalCalendar = { ...lists, id: 'their-tasks', shared: { owner: 'ann@example.test' } };
  vi.mocked(personalCalendars).mockResolvedValue([theirs, theirTasks, work, lists]);
  const s = session();
  const data = sealedCalendarData(s);
  const row = (await data.listCalendars()).find((c) => c.id === 'theirs')!;
  const { RowNote } = data;
  let fault = '';
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => {
    if (c.shared && fault === 'gone') throw new Error('Could not read Calendar items.');
    return { token: '', items: new Map([['a.ics', item('a.ics', { wire: { uid: c.id, component: c.components[0], skeleton: c.id, sealed: 'AQ==' } })]]) };
  });
  const one = { uid: 'x', all_day: false, start_ms: Date.UTC(2026, 11, 14, 10), end_ms: Date.UTC(2026, 11, 14, 11) };
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (skeleton) => {
    if (skeleton === 'theirs' && fault === 'damaged') throw new Error('no');
    return skeleton === 'theirs' && fault === 'many' ? Array.from({ length: 5001 }, () => one) : [one];
  });
  const read = async () => (await data.listEvents(new Date(0), new Date(1), 'UTC', ['theirs', 'work'])).map((e) => e.calendar_id);
  const note = () => { cleanup(); render(<>{RowNote && <RowNote calendar={row} onChanged={() => {}} />}</>); return screen.queryByRole('status')?.textContent ?? ''; };
  expect(await read()).toEqual(['work', 'theirs']);
  // What was last read stays, and its row says so.
  fault = 'gone';
  expect(await read()).toEqual(['work', 'theirs']);
  expect(note()).toBe("Can't be read right now. This is how it was last read.");
  fault = 'many';
  expect(await read()).toEqual(['work']);
  expect(note()).toMatch(/Holds too much/);
  fault = 'gone';
  expect((await data.tasks.listTasks({})).map((t) => t.calendar_id)).toEqual(['tasks']);
  fault = 'damaged';
  expect(await read()).toEqual(['work']);
  fault = '';
  expect(await read()).toEqual(['work', 'theirs']);
  expect(note()).toBe('');
  fault = 'gone';
  s.lifetime.abort();
  await expect(read()).rejects.toThrow();
});

it('shows the user\'s own calendars while one of somebody else\'s is still opening, then tells once', async () => {
  let open!: (rows: PersonalCalendar[]) => void;
  vi.mocked(personalCalendars).mockImplementation((_signal, _guard, ownReady) => { ownReady?.([work], 2); return new Promise((go) => { open = go; }); });
  const data = sealedCalendarData(session());
  const told = vi.fn();
  const end = data.onLate!(told);
  expect((await data.listCalendars()).map((c) => c.id)).toEqual(['work']);
  open([work, theirs]);
  await waitFor(() => expect(told.mock.calls).toEqual([['calendars']]));
  // The page lists again; now nothing is new, so it is told nothing more.
  expect((await data.listCalendars()).map((c) => c.id)).toEqual(['work', 'theirs']);
  open([work, theirs]);
  await new Promise((r) => setTimeout(r, 700));
  expect(told).toHaveBeenCalledOnce();
  const { SharedNote } = data;
  render(<>{SharedNote && <SharedNote />}</>);
  expect(screen.getByRole('status').textContent).toBe("Only 50 calendars shared with you are opened here; 2 more aren't.");
  end();
});

it('an older listing that ends last takes nothing away', async () => {
  const ends: ((rows: PersonalCalendar[]) => void)[] = [];
  vi.mocked(personalCalendars).mockImplementation(() => new Promise((go) => { ends.push(go); }));
  const data = sealedCalendarData(session());
  const first = data.listCalendars(), second = data.listCalendars();
  ends[1]([work, lists, theirs]);
  expect((await second).map((c) => c.id)).toEqual(['work', 'tasks', 'theirs']);
  ends[0]([work]);
  expect((await first).map((c) => c.id)).toEqual(['work', 'tasks', 'theirs']);
});

it('shows the user\'s own events and tasks while a shared calendar does not answer, and ends its read in time', async () => {
  const theirTasks: PersonalCalendar = { ...lists, id: 'their-tasks', shared: { owner: 'ann@example.test' } };
  vi.mocked(personalCalendars).mockResolvedValue([work, lists, theirs, theirTasks]);
  const data = sealedCalendarData(session());
  const row = (await data.listCalendars()).find((c) => c.id === 'theirs')!;
  const { RowNote } = data;
  const note = () => { cleanup(); render(<>{RowNote && <RowNote calendar={row} onChanged={() => {}} />}</>); return screen.queryByRole('status')?.textContent ?? ''; };
  let stuck = true, slow = 0, token = 't1';
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => {
    if (c.shared && stuck) await new Promise(() => {});
    if (c.shared && slow) await new Promise((go) => { setTimeout(go, slow); });
    return { token, items: new Map([['a.ics', item('a.ics', { wire: { uid: c.id, component: c.components[0], skeleton: c.id, sealed: 'AQ==' } })]]) };
  });
  vi.mocked(calendarCrypto.expandSkeleton).mockResolvedValue([{ uid: 'x', all_day: false, start_ms: 0, end_ms: 1 }]);
  const told = vi.fn();
  data.onLate!(told);
  const read = async () => (await data.listEvents(new Date(0), new Date(1), 'UTC', ['theirs', 'work'])).map((e) => e.calendar_id);
  vi.useFakeTimers();
  try {
    const after = async <T,>(ms: number, work: Promise<T>) => { await vi.advanceTimersByTimeAsync(ms); return work; };
    expect(await after(300, read())).toEqual(['work']);
    expect(note()).toBe('Still loading…');
    expect((await after(300, data.tasks.listTasks({}))).map((t) => t.calendar_id)).toEqual(['tasks']);
    // Asking again and again leaves one read waiting behind the one that hangs.
    for (let i = 0; i < 5; i++) await after(300, read());
    expect(vi.mocked(syncPersonalItems).mock.calls.filter(([c]) => c.id === 'theirs')).toHaveLength(1);
    expect(told).not.toHaveBeenCalled();
    stuck = false;
    await vi.advanceTimersByTimeAsync(60_000);
    expect(told.mock.calls).toEqual([['items']]);
    expect(vi.mocked(syncPersonalItems).mock.calls.filter(([c]) => c.id === 'theirs')).toHaveLength(2);
    expect(await after(300, read())).toEqual(['work', 'theirs']);
    expect(note()).not.toMatch(/loading/i);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(told).toHaveBeenCalledOnce();
    // A slow read that finds nothing new tells nothing, or the page would ask forever.
    slow = 1_000;
    expect(await after(300, read())).toEqual(['work', 'theirs']);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(told).toHaveBeenCalledOnce();
    // Later it hangs again: it shows as last read.
    stuck = true;
    token = 't2';
    expect(await after(300, read())).toEqual(['work', 'theirs']);
  } finally {
    vi.useRealTimers();
  }
});

it('takes a calendar that is no longer shared off the screen with all that was read of it', async () => {
  vi.useFakeTimers();
  const s = session();
  let visible: { mockRestore(): void } | undefined;
  try {
    const own = [work, lists], garden: PersonalCalendar = { ...theirs, id: 'garden' };
    const unusable: PersonalCalendar = { ...theirs, id: 'unusable/0', unreadable: true };
    vi.mocked(personalCalendars).mockResolvedValue([...own, theirs, garden, unusable]);
    const read = (c: PersonalCalendar) => ({ token: 't', items: new Map([['a.ics', item('a.ics', { wire: { uid: c.id, component: c.components[0], skeleton: c.id, sealed: 'AQ==' } })]]) });
    let hold: Promise<void> | undefined;
    vi.mocked(syncPersonalItems).mockImplementation(async (c) => { if (c.shared) await hold; return read(c); });
    vi.mocked(calendarCrypto.expandSkeleton).mockResolvedValue([{ uid: 'x', all_day: false, start_ms: 0, end_ms: 1 }]);
    const data = sealedCalendarData(s);
    const told = vi.fn();
    data.onLate!(told);
    const list = async () => { const rows = data.listCalendars(); await vi.advanceTimersByTimeAsync(300); return (await rows).map((c) => c.id); };
    const events = async () => { const out = data.listEvents(new Date(0), new Date(1), 'UTC', ['work', 'theirs', 'garden']); await vi.advanceTimersByTimeAsync(300); return (await out).map((e) => e.calendar_id); };
    // Nobody shares anything yet: nothing is asked.
    window.dispatchEvent(new Event('focus'));
    expect(listedCalendars).not.toHaveBeenCalled();
    expect(await list()).toEqual(['work', 'tasks', 'theirs', 'garden', 'unusable/0']);
    expect(await events()).toEqual(['work', 'theirs', 'garden']);
    const reads = vi.mocked(syncPersonalItems).mock.calls.length, opens = vi.mocked(personalCalendars).mock.calls.length;

    // Without an answer everything stays; so does all that is still listed.
    vi.mocked(listedCalendars).mockRejectedValueOnce(new Error('Calendar key records are unavailable.'));
    window.dispatchEvent(new Event('focus'));
    await vi.advanceTimersByTimeAsync(1_000);
    vi.mocked(listedCalendars).mockResolvedValue(new Set(['work', 'tasks', 'theirs', 'garden']));
    window.dispatchEvent(new Event('focus'));
    await vi.advanceTimersByTimeAsync(1_000);
    expect(listedCalendars).toHaveBeenCalledTimes(2);
    expect(told).not.toHaveBeenCalled();
    // A hidden page asks nothing. A visible one asks every five minutes, for the list alone.
    let shown: DocumentVisibilityState = 'hidden';
    visible = vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => shown);
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(listedCalendars).toHaveBeenCalledTimes(2);
    shown = 'visible';
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(1_000);
    expect(listedCalendars).toHaveBeenCalledTimes(3);
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(listedCalendars).toHaveBeenCalledTimes(4);
    expect(vi.mocked(syncPersonalItems).mock.calls).toHaveLength(reads);
    expect(vi.mocked(personalCalendars).mock.calls).toHaveLength(opens);

    // One read of it and one listing are under way, and another read waits, when the server stops listing it.
    let go!: () => void;
    hold = new Promise((done) => { go = done; });
    let late!: (rows: PersonalCalendar[]) => void;
    vi.mocked(personalCalendars).mockImplementationOnce(() => new Promise((done) => { late = done; }));
    const reading = events(), older = list();
    await vi.advanceTimersByTimeAsync(100);
    expect(syncPersonalItems).toHaveBeenLastCalledWith(garden, s, expect.anything(), expect.anything());
    const next = events(), asked = () => vi.mocked(syncPersonalItems).mock.calls.filter(([c]) => c.id === 'theirs').length, before = asked();
    vi.mocked(listedCalendars).mockResolvedValue(new Set(['work', 'tasks', 'garden']));
    window.dispatchEvent(new Event('focus'));
    await vi.advanceTimersByTimeAsync(1_000);
    expect(told.mock.calls).toEqual(expect.arrayContaining([['calendars'], ['items']]));
    go();
    late([...own, theirs, garden, unusable]);
    await reading;
    await older;
    await next;
    await vi.advanceTimersByTimeAsync(100);
    expect(asked()).toBe(before);
    const { RowNote } = data;
    render(<>{RowNote && <RowNote calendar={{ id: 'theirs' } as never} onChanged={() => {}} />}</>);
    expect(document.body.textContent).toBe('');
    vi.mocked(personalCalendars).mockResolvedValue([...own, garden, unusable]);
    expect(await list()).toEqual(['work', 'tasks', 'garden', 'unusable/0']);
    expect(await events()).toEqual(['work', 'garden']);

    // Shared again, it starts afresh: nothing read before is left to build on.
    vi.mocked(personalCalendars).mockResolvedValue([...own, theirs]);
    expect(await list()).toEqual(['work', 'tasks', 'theirs']);
    vi.mocked(syncPersonalItems).mockClear();
    expect(await events()).toEqual(['work', 'theirs']);
    expect(vi.mocked(syncPersonalItems).mock.calls.find(([c]) => c.id === 'theirs')![3]).toBeUndefined();
    // A newer listing without it drops it too.
    vi.mocked(personalCalendars).mockResolvedValue(own);
    expect(await list()).toEqual(['work', 'tasks']);
    vi.mocked(personalCalendars).mockResolvedValue([...own, theirs]);
    await list();
    vi.mocked(syncPersonalItems).mockClear();
    await events();
    expect(vi.mocked(syncPersonalItems).mock.calls.find(([c]) => c.id === 'theirs')![3]).toBeUndefined();

    // A read that fails asks at once. After the session ends nothing asks.
    vi.mocked(listedCalendars).mockClear();
    vi.mocked(syncPersonalItems).mockImplementation(async (c) => { if (c.shared) throw new Error('Could not read Calendar items.'); return read(c); });
    await events();
    expect(listedCalendars).toHaveBeenCalledOnce();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await list()).toEqual(['work', 'tasks', 'theirs']);
    s.lifetime.abort();
    vi.mocked(listedCalendars).mockClear();
    window.dispatchEvent(new Event('focus'));
    await vi.advanceTimersByTimeAsync(10 * 60_000);
    expect(listedCalendars).not.toHaveBeenCalled();
  } finally {
    s.lifetime.abort();
    vi.useRealTimers();
    visible?.mockRestore();
  }
});

it('reads shared calendars side by side, keeps their order and leaves out only the one over the limit', async () => {
  const shared = ['s1', 's2', 's3'].map((id) => ({ ...theirs, id }));
  vi.mocked(personalCalendars).mockResolvedValue([...shared, work]);
  const data = sealedCalendarData(session());
  const rows = await data.listCalendars();
  const waiting: (() => void)[] = [];
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => {
    if (c.shared) await new Promise<void>((go) => { waiting.push(go); });
    return { token: '', items: new Map([['a.ics', item('a.ics', { wire: { uid: c.id, component: 'VEVENT', skeleton: c.id, sealed: 'AQ==' } })]]) };
  });
  // Each stays under the limit alone; the second no longer fits after the first.
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(async (skeleton) =>
    Array.from({ length: skeleton === 's1' || skeleton === 's2' ? 3000 : 1 }, () => ({ uid: 'x', all_day: false, start_ms: 0, end_ms: 1 })));
  const reading = data.listEvents(new Date(0), new Date(1), 'UTC', rows.map((r) => r.id));
  await waitFor(() => expect(waiting).toHaveLength(3));
  while (waiting.length > 0) { waiting.pop()!(); await new Promise((r) => setTimeout(r)); }
  expect([...new Set((await reading).map((e) => e.calendar_id))]).toEqual(['work', 's1', 's3']);
  const { RowNote } = data;
  render(<>{RowNote && rows.map((r) => <RowNote key={r.id} calendar={r} onChanged={() => {}} />)}</>);
  expect(screen.getAllByRole('status')).toHaveLength(1);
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
  // Busy: the same edit goes out again against the same version.
  const before = vi.mocked(putPersonalObject).mock.calls.length;
  vi.mocked(putPersonalObject).mockRejectedValueOnce(new ItemWriteFailed(503, 'unavailable'));
  await expect(data.updateEvent!(ev, body)).rejects.toMatchObject({ status: 503 });
  await data.updateEvent!(ev, body);
  const [refused, again] = vi.mocked(putPersonalObject).mock.calls.slice(before);
  expect(again.slice(3)).toEqual(refused.slice(3));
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

it('shows a changed occurrence without its series as an event of its own', async () => {
  const { ev } = await writableData({ alone: true, overrides: { '20261214T100000Z': { title: 'Own title', notes: '', location: '' } } });
  expect([ev.title, ev.alone, ev.recurring, ev.editable, ev.recurrence_id, ev.series_text]).toEqual(['Own title', true, false, true, '20261214T100000Z', undefined]);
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

it('removes a whole event that holds text of others, and changes nothing else of it', async () => {
  const origin = { booked: true, room: false, ended: false, email: 'eve@example.test' };
  const { data, ev } = await writableData({ editable: false, origin });
  await expect(data.updateEvent!(ev, body)).rejects.toMatchObject({ status: 412 });
  await expect(data.deleteEvent!(ev, 'this')).rejects.toMatchObject({ status: 412 });
  expect(deletePersonalObject).not.toHaveBeenCalled();
  await data.deleteEvent!(ev, 'all');
  expect(vi.mocked(deletePersonalObject).mock.calls.map((c) => c[3].etag)).toEqual(['e-a.ics']);
  // Neither where the calendar takes no change, nor what another app added to, nor an event with people to tell.
  for (const [extra, calendars] of [[{ origin }, [{ ...work, readOnly: true }]], [{}, [work]],
    [{ origin, meeting: { organizer: 'a@x.test', mine: false, ended: false, mark: false, answer: '', guests: [] } }, [work]]] as [Partial<PersonalItem>, PersonalCalendar[]][]) {
    const other = await writableData({ editable: false, ...extra }, calendars);
    await expect(other.data.deleteEvent!(other.ev, 'all')).rejects.toMatchObject({ status: 412 });
  }
  expect(deletePersonalObject).toHaveBeenCalledOnce();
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
  // "Exists" is not success when the object there does not open, or is another event, even one of the same
  // title; that refusal also ends the retry, so the next try is a new event.
  const wire = (uid: string, sent: object) => ({ wire: { uid, component: 'VEVENT' as const, skeleton: 'S', sealed: 'AQ==', ...sent } });
  for (const other of [() => ({ unreadable: true as const }), (uid: string) => wire(uid, { sealed: 'Ag==' }), (uid: string) => wire(uid, { skeleton: 'S2' }), () => wire('another', {})]) {
    lost();
    await expect(data.createEvent!('work', body)).rejects.toThrow('network');
    const pending = uidOf(vi.mocked(calendarCrypto.newPersonalEvent).mock.calls.length - 1);
    there(pending, other(pending));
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

it('a create answered with a server error is tried again as the same entry, and saved once', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, lists]);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  // The server's store: a create only where nothing is, and what it holds is served as it came.
  const stored = new Map<string, PersonalItem>();
  let answers: (number | 'network' | 'ok')[] = [], stores: boolean[] = [], sealing = 0;
  vi.mocked(putPersonalObject).mockImplementation(async (c, _session, _signal, name, out) => {
    const answer = answers.shift() ?? 'ok', store = stores.shift() ?? answer === 'ok';
    if (answer === 'ok' && stored.has(name)) throw new ItemConflict();
    if (store && !stored.has(name)) {
      stored.set(name, item(name, { title: 'T', wire: { uid: name.slice(0, -4), component: c.components[0], skeleton: out.skeleton, sealed: btoa(String.fromCharCode(...out.sealed)) } }));
    }
    if (answer === 'network') throw new TypeError('network');
    if (answer !== 'ok') throw new ItemWriteFailed(answer, answer === 409 ? 'rotate_required' : '');
  });
  vi.mocked(syncPersonalItems).mockImplementation(async () => ({ token: 't', items: new Map(stored) }));
  // Each sealing of the same fields gives other bytes.
  const seal = async () => ({ skeleton: 'S' + ++sealing, sealed: new Uint8Array([sealing]) });
  vi.mocked(calendarCrypto.newPersonalEvent).mockImplementation(seal);
  vi.mocked(calendarCrypto.newPersonalTask).mockImplementation(seal);

  for (const save of [async () => (await data.createEvent!('work', body)).uid, () => data.tasks.createTask('tasks', { title: 'T' })]) {
    // [answers, what of it was stored]: the last answer is the one that says it was saved.
    for (const [given, kept] of [
      [[502], [true]], [[502], [false]], [[500, 503], [false, true]], [['network', 502], [true]],
      // A refusal of a later try says nothing about the first.
      [[502, 409], [true]], [[504, 403], [true]], [['network', 429], [true]], [[502, 429], [false]],
    ] as [typeof answers, boolean[]][]) {
      stored.clear();
      answers = [...given];
      stores = [...kept];
      for (const _ of given) await expect(save()).rejects.toThrow();
      const uid = await save();
      expect([given, [...stored.keys()]]).toEqual([given, [uid + '.ics']]);
      // Saved: the same fields again are another entry.
      expect(await save()).not.toBe(uid);
    }
    // A refused first try stored nothing, so the next one is new.
    for (const refused of [403, 409, 413, 422, 429]) {
      answers = [refused];
      await expect(save()).rejects.toThrow();
      const calls = vi.mocked(putPersonalObject).mock.calls;
      const first = calls[calls.length - 1][3];
      expect(await save() + '.ics').not.toBe(first);
    }
  }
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
  expect([url, init?.method, init?.body]).toEqual(['/api/e2ee/v1/calendars/work/metadata', 'PUT', JSON.stringify({ sealed_metadata: 'AQ==' })]);
  expect((init?.headers as Record<string, string>)['X-Ky-Device-Proof']).toBe('proof PUT /api/e2ee/v1/calendars/work/metadata');
  expect(s.writeProof).toHaveBeenLastCalledWith('PUT', url, { body: init?.body });
  // A colour alone touches only this browser.
  await data.patchCalendar!('work', { name: 'Work', color: '#111111' });
  expect(secureFetch).toHaveBeenCalledOnce();
  expect(savedColors().work).toBe('#111111');
});

it('reads the calendars again when a key it still used was replaced', async () => {
  const { data } = await writableData();
  const told = vi.fn();
  data.onLate!(told);
  vi.mocked(calendarCrypto.sealPersonalMetadata).mockResolvedValue(new Uint8Array([1]));
  vi.mocked(secureFetch).mockResolvedValue(Response.json({ code: 'rotate_required' }, { status: 409 }));
  await expect(data.patchCalendar!('work', { name: 'Job' })).rejects.toMatchObject({ status: 409, code: 'rotate_required', message: 'The key changed.' });
  await vi.waitFor(() => expect(told.mock.calls.flat().sort()).toEqual(['calendars', 'items']), 3000);
  told.mockClear();
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue(sealedOut);
  vi.mocked(putPersonalObject).mockRejectedValueOnce(new ItemWriteFailed(409, 'rotate_required'));
  await expect(data.createEvent!('work', body)).rejects.toMatchObject({ code: 'rotate_required' });
  await vi.waitFor(() => expect(told.mock.calls.flat().sort()).toEqual(['calendars', 'items']), 3000);
  // Any other refusal says nothing about the key.
  told.mockClear();
  vi.mocked(secureFetch).mockResolvedValue(new Response('', { status: 500 }));
  await expect(data.patchCalendar!('work', { name: 'Job' })).rejects.toMatchObject({ code: 'rename_failed' });
  await new Promise((go) => setTimeout(go, 1200));
  expect(told).not.toHaveBeenCalled();
});

it('says why a calendar whose key must be replaced is view only, and offers no new name', async () => {
  const due = { readOnly: true, due: true as const };
  vi.mocked(personalCalendars).mockResolvedValue([{ ...work, ...due }, { ...work, ...due, id: 'feed', subscribed: true }, { ...theirs, ...due }]);
  const data = sealedCalendarData(session());
  const rows = await data.listCalendars();
  expect(rows.map((r) => r.role)).toEqual(['reader', 'reader', 'reader']);
  const { RowNote } = data;
  render(<>{rows.map((r) => <div key={r.id} data-testid="note">{RowNote && <RowNote calendar={r} onChanged={() => {}} />}</div>)}</>);
  const own = 'View only until its new key is saved. Reload the page to try again.';
  expect(screen.getAllByTestId('note').map((e) => e.textContent)).toEqual([own, own, 'From ann@example.test · view only until its encryption key is replaced']);
  for (const { id } of rows) await expect(data.patchCalendar!(id, { name: 'Job' })).rejects.toThrow(/read-only/);
  expect(calendarCrypto.sealPersonalMetadata).not.toHaveBeenCalled();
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
  expect(vi.mocked(calendarCrypto.newPersonalTask).mock.calls[0].slice(1)).toEqual([{ uid, component: 'VTODO' }, // In the browser's zone, so a repeating task stays at its time when the clocks change.
    { title: 'New', due: '2026-12-21', zone: Intl.DateTimeFormat().resolvedOptions().timeZone }]);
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

const feed: PersonalCalendar = { id: 'feed', name: 'Team feed', components: ['VEVENT'], readOnly: true, subscribed: true, snapshot };
const reply = (status: number, body: unknown) => ({ ok: status < 300, status, json: async () => body }) as Response;

it('shows an outside calendar to its owner with the link status the server lists, its events read-only', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, feed]);
  vi.mocked(secureFetch).mockResolvedValue(reply(200, [{ id: 'feed', subscription: { host: 'outlook.example', refreshed_at: null, checked_at: null, error: 'gone' } }]));
  const rows = await sealedCalendarData(session()).listCalendars();
  expect(rows[0].subscription).toBeUndefined();
  expect(rows[1]).toMatchObject({ role: 'owner', subscription: { host: 'outlook.example', error: 'gone' } });
  expect(vi.mocked(secureFetch).mock.calls.map((c) => c[0])).toEqual(['/api/calendars']);
});

/** What the session signed, and what was sent with the proof it gave: the same method, path and body. */
const signedWrites = (s: CalendarSession) => vi.mocked(s.writeProof).mock.calls.map(([method, path, write]) => [method, path, write?.body, 'proof ' + method + ' ' + path]);
const sentSubscriptions = () => vi.mocked(secureFetch).mock.calls.filter(([, init]) => init?.method)
  .map(([path, init]) => [init!.method, path, init!.body, new Headers(init!.headers).get('X-Ky-Device-Proof')]);

it('subscribes a new sealed calendar with only its ID and the link, and reuses it after a failed link', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(createCollection).mockResolvedValue(undefined);
  vi.mocked(secureFetch)
    .mockResolvedValueOnce(reply(422, { error: 'The link did not answer.' }))
    .mockResolvedValueOnce(reply(201, { id: 'x', name: '', subscription: { host: 'outlook.example', refreshed_at: '2026-12-16T10:00:00Z', checked_at: null } }));
  const s = session();
  const data = sealedCalendarData(s);
  await data.listCalendars();
  await expect(data.subscribeCalendar!('https://outlook.example/a.ics', 'Team', '#112233')).rejects.toThrow(
    'The link did not answer. The calendar “Team” was created and stays empty until a link loads.');
  // The sidebar lists the calendars again after the failure: the empty one is still reused.
  const empty = vi.mocked(createCollection).mock.calls[0][1] as string;
  vi.mocked(personalCalendars).mockResolvedValue([work, { id: empty, name: 'Team', components: ['VEVENT'], readOnly: false, snapshot }]);
  await data.listCalendars();
  const made = await data.subscribeCalendar!('https://outlook.example/b.ics', 'Team', '#112233');
  expect(createCollection).toHaveBeenCalledOnce();
  const [id, name, kind, feed] = vi.mocked(createCollection).mock.calls[0].slice(1);
  // Made for a subscription: the holder's sealed marker lets its feed's events open.
  expect([name, kind, feed]).toEqual(['Team', 'VEVENT', true]);
  const bodies = vi.mocked(secureFetch).mock.calls.map((c) => [c[0], c[1]?.method, JSON.parse(String(c[1]?.body))]);
  expect(bodies).toEqual([
    ['/api/subscriptions', 'POST', { calendar_id: id, url: 'https://outlook.example/a.ics' }],
    ['/api/subscriptions', 'POST', { calendar_id: id, url: 'https://outlook.example/b.ics' }],
  ]);
  expect(made).toMatchObject({ id, name: 'Team', role: 'owner', subscription: { host: 'outlook.example' } });
  expect(savedColors()[id as string]).toBe('#112233');
  expect(signedWrites(s)).toEqual(sentSubscriptions());
});

it('goes no further with a subscription once the session is locked', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  let made!: () => void;
  vi.mocked(createCollection).mockImplementation(() => new Promise<void>((go) => { made = go; }));
  const s = session(), data = sealedCalendarData(s);
  await data.listCalendars();
  const adding = data.subscribeCalendar!('https://outlook.example/a.ics', 'Team', '#112233');
  s.lifetime.abort();
  made();
  await expect(adding).rejects.toThrow();
  expect(secureFetch).not.toHaveBeenCalled();
});

it('counts each way an imported row can fail, and stops only where the server cannot take more', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const rows = [1, 2, 3, 4, 5, 6].map((row) => ({ row, uid: 'u' + row, name: 'u' + row + '.ics', component: 'VEVENT' as const, fields: {} }));
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({ rows, skipped: [] });
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue(sealedOut);
  vi.mocked(putPersonalObject)
    .mockResolvedValueOnce(undefined)
    .mockRejectedValueOnce(new ItemConflict())
    .mockRejectedValueOnce(new ItemWriteFailed(409, 'uid_conflict'))
    .mockRejectedValueOnce(new ItemWriteFailed(413))
    .mockRejectedValueOnce(new ItemWriteFailed(409, 'rotate_required'));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const out = await data.importCSV!('work', new Blob(['x']), 'UTC', 'mdy');
  expect([out.imported, out.duplicates, out.skipped.map((s) => s.row)]).toEqual([1, 2, [4]]);
  expect(out.stopped).toMatch(/^Stopped at row 5: Calendar could not confirm the save/);
  expect(putPersonalObject).toHaveBeenCalledTimes(5);
});

// A CSV row's UID is random, so a row already imported is found by what it reads as, against the
// events opened in this browser; a repeat inside the file counts the same way.
it('counts a CSV row that reads as an event already in the calendar as a duplicate', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const at = (day: number) => ({ all_day: false, series_start: `2026-12-${day}T09:00:00Z`, series_end: `2026-12-${day}T09:15:00Z` });
  const there = item('a', { title: 'Standup', notes: 'Agenda', location: 'Room A', ...at(14) });
  const other = item('b', { title: 'Standup', notes: 'Agenda', location: 'Room A', ...at(15) });
  const placeholder = item('c', { unreadable: true, title: '', notes: '', ...at(16) });
  const imported = item('d', { title: 'Weekly', import_key: 'k-weekly', ...at(18) });
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', there], ['b', other], ['c', placeholder], ['d', imported]]) });
  const key = (day: number, location = 'Room A') => ['csv', 'Standup', location, day === 16 ? '' : 'Agenda', 'false', `2026-12-${day}T09:00:00Z`, `2026-12-${day}T09:15:00Z`].join('\0');
  const csv = (k: string, i: number) => ({ row: i + 2, uid: 'csv-r' + i, name: 'csv-r' + i + '.ics', component: 'VEVENT' as const, key: k, fields: {} });
  // Already there; at a placeholder's time; twice in the file; the same time and title in
  // another room (a different event); an .ics item imported before, and one not.
  const rows = [key(14), key(16), key(17), key(17), key(14, 'Room B'), 'ics\0k-weekly', 'ics\0k-other'].map(csv);
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({ rows, skipped: [] });
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue(sealedOut);
  vi.mocked(putPersonalObject).mockResolvedValue(undefined);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const out = await data.importCSV!('work', new Blob(['x']), 'UTC', 'mdy');
  expect([out.imported, out.duplicates]).toEqual([4, 3]);
  expect(vi.mocked(putPersonalObject).mock.calls.map((c) => c[3])).toEqual(['csv-r1.ics', 'csv-r2.ics', 'csv-r4.ics', 'csv-r6.ics']);
  // The key never leaves the browser: nothing written carries it.
  expect(JSON.stringify(vi.mocked(putPersonalObject).mock.calls)).not.toContain('Standup');
});

it('skips a row the module refuses, and stops when sealing itself fails', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const rows = [1, 2, 3].map((row) => ({ row, uid: 'u' + row, name: 'u' + row + '.ics', component: 'VEVENT' as const, fields: {} }));
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({ rows, skipped: [] });
  vi.mocked(putPersonalObject).mockResolvedValue(undefined);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const refused = new Error('Calendar operation failed');
  // One row refused: skipped, the rest imported.
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValueOnce(sealedOut).mockRejectedValueOnce(refused).mockResolvedValueOnce(sealedOut);
  let out = await data.importCSV!('work', new Blob(['a']), 'UTC', 'mdy');
  expect([out.imported, out.skipped.map((s) => s.row), out.stopped]).toEqual([2, [2], undefined]);
  // The module itself failing (here its service-worker check) stops at once.
  vi.mocked(calendarCrypto.newPersonalEvent).mockReset().mockRejectedValue(new Error('Clear site data and reload to unlock.'));
  out = await data.importCSV!('work', new Blob(['b']), 'UTC', 'mdy');
  expect([out.imported, out.skipped, out.stopped]).toEqual([0, [], 'Stopped at row 1: this browser could not seal it. Reload the page and import the file again']);
  // Every row refused is the browser's failure, not the file's.
  vi.mocked(calendarCrypto.newPersonalEvent).mockReset().mockRejectedValue(refused);
  out = await data.importCSV!('work', new Blob(['c']), 'UTC', 'mdy');
  expect([out.imported, out.skipped_count, out.stopped]).toEqual([0, 3, 'Nothing could be sealed in this browser. Reload the page and import the file again']);
});

it('does not reuse an empty calendar that the server has since made a subscription', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(createCollection).mockResolvedValue(undefined);
  vi.mocked(secureFetch).mockResolvedValueOnce(reply(503, { error: 'Try again.' }));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  await expect(data.subscribeCalendar!('https://outlook.example/a.ics', 'Team', '#112233')).rejects.toThrow();
  const first = vi.mocked(createCollection).mock.calls[0][1] as string;
  vi.mocked(personalCalendars).mockResolvedValue([work, { ...feed, id: first, name: 'Team' }]);
  vi.mocked(secureFetch).mockResolvedValueOnce(reply(200, []));
  await data.listCalendars();
  vi.mocked(secureFetch).mockResolvedValueOnce(reply(201, { id: 'x', name: '', subscription: { host: 'outlook.example', refreshed_at: null, checked_at: null } }));
  await data.subscribeCalendar!('https://outlook.example/a.ics', 'Team', '#112233');
  expect(createCollection).toHaveBeenCalledTimes(2);
  expect(vi.mocked(createCollection).mock.calls[1][1]).not.toBe(first);
});

it('changes the link and refreshes with the hosted shapes, and only on a subscribed calendar', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, feed]);
  vi.mocked(secureFetch).mockResolvedValueOnce(reply(200, []))
    .mockResolvedValueOnce(reply(200, { subscription: { host: 'new.example', refreshed_at: null, checked_at: null } }))
    .mockResolvedValueOnce(reply(429, { error: 'Refreshed less than a minute ago' }));
  const s = session(), data = sealedCalendarData(s);
  await data.listCalendars();
  expect(await data.updateSubscriptionLink!('feed', 'https://new.example/c.ics')).toMatchObject({ name: 'Team feed', subscription: { host: 'new.example' } });
  await expect(data.refreshSubscription!('feed')).rejects.toMatchObject({ status: 429 });
  await expect(data.refreshSubscription!('work')).rejects.toMatchObject({ status: 404 });
  const calls = vi.mocked(secureFetch).mock.calls.slice(1).map((c) => [c[0], c[1]?.method, c[1]?.body]);
  expect(calls).toEqual([
    ['/api/subscriptions/feed', 'PATCH', JSON.stringify({ url: 'https://new.example/c.ics' })],
    ['/api/calendars/feed/refresh', 'POST', undefined],
  ]);
  expect(signedWrites(s)).toEqual(sentSubscriptions());
});

it('unsubscribes only from an outside calendar of its own, and takes one already gone as done', async () => {
  const theirs = { ...feed, id: 'theirs', shared: { owner: 'bob@example.test' } };
  const closed = { ...feed, id: 'closed', unreadable: true as const };
  vi.mocked(personalCalendars).mockResolvedValue([work, feed, closed, theirs]);
  vi.mocked(secureFetch).mockResolvedValueOnce(reply(200, []))
    .mockResolvedValueOnce(reply(204, undefined)).mockResolvedValueOnce(reply(404, { error: 'No such subscription' }))
    .mockResolvedValueOnce(reply(500, { error: 'Failed to remove the subscription' }));
  const s = session(), data = sealedCalendarData(s);
  await data.listCalendars();
  await data.unsubscribeCalendar!('feed');
  await data.unsubscribeCalendar!('closed');
  await expect(data.unsubscribeCalendar!('feed')).rejects.toMatchObject({ status: 500, message: 'Failed to remove the subscription' });
  for (const id of ['work', 'theirs', 'none']) await expect(data.unsubscribeCalendar!(id)).rejects.toMatchObject({ status: 404 });
  expect(vi.mocked(secureFetch).mock.calls.slice(1).map((c) => [c[0], c[1]?.method, c[1]?.body])).toEqual(
    ['feed', 'closed', 'feed'].map((id) => ['/api/subscriptions/' + id, 'DELETE', undefined]));
  expect(signedWrites(s)).toEqual(sentSubscriptions());
});

it('imports a file row by row through the sealed create path, reporting duplicates, skips and a stop', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  const row = (n: number) => ({ row: n, uid: 'csv-' + n, name: 'csv-' + n + '.ics', component: 'VEVENT' as const, fields: { title: 'Row ' + n } });
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({
    rows: [row(2), row(3), row(4), { row: 5, uid: 'todo', name: 'todo.ics', component: 'VTODO', ics: 'X' }, row(6), row(7)],
    skipped: [{ row: 8, reason: 'years must be 1900 to 9000' }],
  });
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue({ skeleton: 'S', sealed: new Uint8Array([1]) });
  vi.mocked(putPersonalObject)
    .mockResolvedValueOnce(undefined)
    .mockRejectedValueOnce(new ItemConflict())
    .mockRejectedValueOnce(new ItemWriteFailed(413))
    .mockRejectedValueOnce(new ItemWriteFailed(507));
  // The calendar was made after the list was read: the import reads the list again.
  vi.mocked(personalCalendars).mockResolvedValueOnce([]).mockResolvedValue([work]);
  const s = session();
  const data = sealedCalendarData(s);
  await data.listCalendars();
  vi.mocked(s.guard).mockImplementation(async (fresh?: boolean) => {
    if (fresh) expect(putPersonalObject).not.toHaveBeenCalled();
  });
  const file = new File(['Subject,Start Date'], 'a.csv');
  const result = await data.importCSV!('work', file, 'Europe/London', 'dmy');
  expect(s.guard).toHaveBeenCalledWith(true);
  expect(personalCalendars).toHaveBeenCalledTimes(2);
  expect(calendarCrypto.parseImport).toHaveBeenCalledWith(expect.any(Uint8Array), 'Europe/London', 'dmy');
  expect(vi.mocked(calendarCrypto.newPersonalEvent).mock.calls[0].slice(1)).toEqual([{ uid: 'csv-2', component: 'VEVENT' }, { title: 'Row 2' }]);
  expect(vi.mocked(putPersonalObject).mock.calls.map((c) => [c[3], c[5]])).toEqual([
    ['csv-2.ics', undefined], ['csv-3.ics', undefined], ['csv-4.ics', undefined], ['csv-6.ics', undefined],
  ]);
  expect(result).toEqual({
    imported: 1, duplicates: 1, skipped_count: 3, stopped: 'Stopped at row 6: your storage is full. Rows already imported stay',
    skipped: [{ row: 4, reason: 'it is too large' }, { row: 5, reason: 'it is a task; this calendar holds events' }, { row: 8, reason: 'years must be 1900 to 9000' }],
  });
});

it('stops an import that the page is too old for, and says to reload', async () => {
  const { data } = await writableData();
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({
    rows: [2, 3].map((n) => ({ row: n, uid: 'csv-' + n, name: 'csv-' + n + '.ics', component: 'VEVENT' as const, fields: { title: 'Row ' + n } })), skipped: [] });
  vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue(sealedOut);
  vi.mocked(putPersonalObject).mockRejectedValue(new ReloadRequired());
  const result = await data.importCSV!('work', new File(['Subject'], 'a.csv'), 'UTC', 'dmy');
  expect(result).toMatchObject({ imported: 0, stopped: expect.stringMatching(/row 2: Calendar was updated\. Reload/) });
  expect(putPersonalObject).toHaveBeenCalledOnce();
});

it('reads an import file once, before any calendar is made for it, and refuses one that is not a calendar', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, feed]);
  vi.mocked(secureFetch).mockResolvedValue(reply(200, []));
  vi.mocked(calendarCrypto.parseImport).mockResolvedValueOnce({ refused: 'not_calendar' })
    .mockResolvedValueOnce({ rows: [{ row: 1, uid: 'ics-1', name: 'ics-1.ics', component: 'VEVENT', key: 'ics\0a', ics: 'X' }], skipped: [] })
    .mockResolvedValueOnce({ rows: [], skipped: [{ row: 1, reason: 'it is not a valid calendar item' }] })
    .mockResolvedValueOnce({ refused: 'too_large' })
    .mockResolvedValueOnce({ refused: 'too_complex' })
    .mockResolvedValueOnce({ rows: [{ row: 1, uid: 'ics-2', name: 'ics-2.ics', component: 'VTODO', key: 'ics\0b', ics: 'X' }], skipped: [] });
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const bad = new File(['hello'], 'a.csv');
  await expect(data.checkImport!(bad, 'UTC', 'mdy')).rejects.toMatchObject({ status: 422, code: 'not_calendar' });
  const good = new File(['BEGIN:VCALENDAR'], 'b.ics');
  vi.mocked(calendarCrypto.sealImportedObject).mockResolvedValue(sealedOut);
  vi.mocked(putPersonalObject).mockResolvedValue(undefined);
  await data.checkImport!(good, 'UTC', 'mdy');
  await data.importCSV!('work', good, 'UTC', 'mdy');
  expect(calendarCrypto.parseImport).toHaveBeenCalledTimes(2);
  const big = new File([new Uint8Array((1 << 20) + 1)], 'c.csv');
  await expect(data.checkImport!(big, 'UTC', 'mdy')).rejects.toMatchObject({ status: 413 });
  await expect(data.importCSV!('feed', good, 'UTC', 'mdy')).rejects.toMatchObject({ status: 403 });
  // A file with nothing to add, or one that makes too much, makes no calendar.
  await expect(data.checkImport!(new File(['BEGIN:VCALENDAR'], 'd.ics'), 'UTC', 'mdy')).rejects.toMatchObject({ status: 422, code: 'nothing_to_import' });
  await expect(data.checkImport!(new File(['BEGIN:VCALENDAR'], 'e.ics'), 'UTC', 'mdy')).rejects.toMatchObject({ status: 413, code: 'too_large' });
  await expect(data.checkImport!(new File(['BEGIN:VCALENDAR'], 'f.ics'), 'UTC', 'mdy')).rejects.toMatchObject({ status: 422, code: 'too_complex' });
  await expect(data.checkImport!(new File(['BEGIN:VCALENDAR'], 'g.ics'), 'UTC', 'mdy')).rejects.toMatchObject({ status: 422, code: 'nothing_to_import' });
});

it('seals an .ics item through the import check, and skips one that does not seal', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({ rows: [
    { row: 1, uid: 'a@x', name: 'h1.ics', component: 'VEVENT', ics: 'ICS A' },
    { row: 2, uid: 'b@x', name: 'h2.ics', component: 'VEVENT', ics: 'ICS B' },
  ], skipped: [] });
  vi.mocked(calendarCrypto.sealImportedObject).mockResolvedValueOnce({ skeleton: 'S', sealed: new Uint8Array([1]) })
    .mockRejectedValueOnce(new Error('Calendar operation failed'));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const result = await data.importCSV!('work', new File(['BEGIN:VCALENDAR'], 'a.ics'), 'UTC', 'mdy');
  expect(vi.mocked(calendarCrypto.sealImportedObject).mock.calls[0].slice(1)).toEqual([{ uid: 'a@x', component: 'VEVENT' }, 'ICS A']);
  expect(vi.mocked(putPersonalObject).mock.calls.map((c) => c[3])).toEqual(['h1.ics']);
  expect(result).toMatchObject({ imported: 1, skipped: [{ row: 2, reason: 'it could not be read as an event' }] });
});

const piece = (text: string) => new TextEncoder().encode(text);
/** The unencrypted bytes a mocked export handed out, and whether they are all overwritten. */
const handed: Uint8Array[] = [];
const hand = (text: string) => { handed.push(piece(text)); return handed.at(-1)!; };
const wiped = () => { const all = handed.length > 0 && handed.every((bytes) => bytes.every((b) => b === 0)); handed.length = 0; return all; };
const pieces = (list: Uint8Array[]) => list.map((p) => new TextDecoder().decode(p));

it('exports every owned collection, item by item, and lists what does not open', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work, lists, closed]);
  vi.mocked(otherCalendars).mockResolvedValue({ shared: 2, own: 0 });
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => ({ token: 't', items: new Map(c.id === 'work'
    ? [['a', item('a')], ['b', item('b', { unreadable: true })], ['c', item('c')], ['d', item('d')]] : [['t', item('t')]]) }));
  vi.mocked(calendarCrypto.exportItem).mockImplementation(async (_, wire) => {
    const { uid } = wire as { uid: string };
    if (uid === 'uid-c') throw new Error('Calendar operation failed');
    return { ics: piece(uid + ';'), merged: uid !== 'uid-d' };
  });
  vi.mocked(calendarCrypto.exportEnd).mockResolvedValue(piece('end'));
  const s = session(), named: string[] = [];
  const out = await sealedCalendarData(s).exportAll(new AbortController().signal, (name) => named.push(name));
  expect(named).toEqual(['Work', 'Tasks', closed.name]);
  expect(out.leftOut).toEqual({ shared: 2, own: 0, named: [] });
  expect(out.calendars.map((c) => [c.name, c.kind, c.closed, pieces(c.ics), pieces(c.separate), c.items.map((i) => i.name), c.unreadable.map((i) => i.name)])).toEqual([
    ['Work', 'VEVENT', undefined, ['uid-a;', 'end'], ['uid-d;'], ['a', 'd'], ['b', 'c']],
    ['Tasks', 'VTODO', undefined, ['uid-t;', 'end'], [], ['t'], []],
    [closed.name, 'VEVENT', { id: closed.id, why: "the key of somebody you share it with changed, and you haven't confirmed the new one" }, [], [], [], []],
  ]);
  expect(calendarCrypto.exportBegin).toHaveBeenCalledTimes(2);
  // Reading only: no write proof, no request of its own.
  expect(s.writeProof).not.toHaveBeenCalled();
  expect(secureFetch).not.toHaveBeenCalled();
});

it('leaves calendars of others out of the export and names those that open here', async () => {
  let open!: (rows: PersonalCalendar[]) => void;
  vi.mocked(personalCalendars).mockImplementation((_signal, _guard, ownReady) => { ownReady?.([work], 0); return new Promise((go) => { open = go; }); });
  vi.mocked(otherCalendars).mockResolvedValue({ shared: 3, own: 0 });
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => {
    // The others open only while the export is reading.
    open([work, theirs, { ...closed, id: 'shut', shared: { owner: '' } }]);
    return { token: 't', items: new Map([['a', item('a', { title: c.id })]]) };
  });
  vi.mocked(calendarCrypto.exportItem).mockResolvedValue({ ics: piece('a;'), merged: true });
  vi.mocked(calendarCrypto.exportEnd).mockResolvedValue(piece('end'));
  const data = sealedCalendarData(session());
  for (let i = 0; i < 2; i++) { // the second time they are listed before it starts
    const out = await data.exportAll(new AbortController().signal, () => {});
    expect(out.calendars.map((c) => c.name)).toEqual(['Work']);
    expect(out.leftOut).toEqual({ shared: 2, own: 0, named: [{ name: 'Garden', owner: 'ann@example.test' }] });
  }
  expect(vi.mocked(syncPersonalItems).mock.calls.every(([c]) => !c.shared)).toBe(true);
  expect(vi.mocked(otherCalendars).mock.calls.map(([, listed]) => listed.map((c) => c.id))).toEqual([['work'], ['work']]);
});

it('reads a calendar that changed during the export once more, and only once', async () => {
  vi.useFakeTimers({ now: new Date('2026-12-23T09:00:00Z') });
  try {
    vi.mocked(personalCalendars).mockResolvedValue([work, lists]);
    vi.mocked(otherCalendars).mockResolvedValue({ shared: 0, own: 0 });
    // Work changes while Tasks is read, and goes on changing: its second reading is the one kept.
    let reads = 0;
    vi.mocked(syncPersonalItems).mockImplementation(async (c) => {
      vi.advanceTimersByTime(60_000);
      if (c.id !== 'work') return { token: 't', items: new Map([['t', item('t')]]) };
      reads++;
      return { token: `w${reads}`, items: new Map(Array.from({ length: reads }, (_, i) => [`e${i}`, item(`e${i}`)])) };
    });
    vi.mocked(calendarCrypto.exportItem).mockImplementation(async (_, wire) => {
      const { uid } = wire as { uid: string };
      return { ics: (reads === 1 && uid === 'uid-e0' ? hand : piece)(uid + ';'), merged: true };
    });
    vi.mocked(calendarCrypto.exportEnd).mockImplementation(async () => piece('end'));
    const named: string[] = [];
    const out = await sealedCalendarData(session()).exportAll(new AbortController().signal, (name) => named.push(name));
    expect(named).toEqual(['Work', 'Tasks', 'Work']);
    expect(reads).toBe(2);
    expect(out.calendars.map((c) => [c.name, pieces(c.ics), c.asOf?.toISOString()])).toEqual([
      ['Work', ['uid-e0;', 'uid-e1;', 'end'], '2026-12-23T09:02:00.000Z'],
      ['Tasks', ['uid-t;', 'end'], '2026-12-23T09:03:00.000Z'],
    ]);
    expect(wiped()).toBe(true); // the first reading
    expect(calendarCrypto.exportBegin).toHaveBeenCalledTimes(3);
  } finally {
    vi.useRealTimers();
  }
});

it('an export that cannot read everything fails whole, one runs at a time, and leaving stops it', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(otherCalendars).mockResolvedValue({ shared: 0, own: 0 });
  vi.mocked(calendarCrypto.exportEnd).mockResolvedValue(piece('end'));
  const data = sealedCalendarData(session()), page = new AbortController();
  vi.mocked(syncPersonalItems).mockRejectedValueOnce(new Error('offline'));
  await expect(data.exportAll(page.signal, () => {})).rejects.toThrow('offline');
  // Nor is a calendar the server gave no answer about one that doesn't open.
  vi.mocked(personalCalendars).mockResolvedValueOnce([work, { ...closed, unanswered: true }]);
  vi.mocked(syncPersonalItems).mockResolvedValueOnce({ token: 't', items: new Map() });
  await expect(data.exportAll(page.signal, () => {})).rejects.toThrow('Try again');
  vi.mocked(calendarCrypto.exportEnd).mockClear();
  // A failure of the module itself is not the item's fault.
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')], ['b', item('b')]]) });
  vi.mocked(calendarCrypto.exportItem).mockResolvedValueOnce({ ics: hand('a'), merged: true }).mockRejectedValueOnce(new Error('Could not load Calendar encryption.'));
  await expect(data.exportAll(page.signal, () => {})).rejects.toThrow('Could not load');
  expect(calendarCrypto.exportEnd).toHaveBeenCalledTimes(1); // the module lets go of the file
  expect(wiped()).toBe(true);
  vi.mocked(calendarCrypto.exportItem).mockImplementation(async () => { page.abort(); return { ics: hand('x'), merged: false }; });
  const running = data.exportAll(page.signal, () => {});
  await expect(data.exportAll(page.signal, () => {})).rejects.toThrow('already running');
  await expect(running).rejects.toThrow();
  expect(calendarCrypto.exportItem).toHaveBeenCalledTimes(3); // two up to the failure, then one before leaving
  expect(wiped()).toBe(true);
});

it('an export whose session ended while it was packed gives no file', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(otherCalendars).mockResolvedValue({ shared: 0, own: 0 });
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')]]) });
  vi.mocked(calendarCrypto.exportItem).mockResolvedValue({ ics: hand('x'), merged: true });
  const s = session();
  // The session ends after the last item was opened: only the check before the file can tell.
  vi.mocked(calendarCrypto.exportEnd).mockImplementation(async () => {
    vi.mocked(s.guard).mockRejectedValue(new Error('signed out'));
    return piece('end');
  });
  await expect(sealedCalendarData(s).exportAll(new AbortController().signal, () => {})).rejects.toThrow('signed out');
  expect(wiped()).toBe(true);
});

it('has no view of an event whose times no browser can show', () => {
  const times = (series_start?: string, series_end?: string, all_day = false) => eventView('cal', item('a', { series_start, series_end, all_day }));
  expect(times('2026-12-14T09:00:00Z', '2026-12-14T10:00:00Z')).toMatchObject({ start: '2026-12-14T09:00:00.000Z', recurring: false });
  expect(times('2026-12-14', '2026-12-15', true)).toMatchObject({ start: '2026-12-14', end: '2026-12-15' });
  for (const bad of [undefined, '10000-01-01T00:00:00Z', '-001-12-31T23:00:00Z']) {
    expect(times('2026-12-14T09:00:00Z', bad)).toBeUndefined();
    expect(times(bad, '2026-12-14T09:00:00Z')).toBeUndefined();
  }
});

it('views one date of a series: with its own times, else with those the series gives it', () => {
  const series = item('a', { series_start: '2026-12-14T09:00:00Z', series_end: '2026-12-14T10:30:00Z',
    overrides: { '20261221T090000Z': { title: 'Moved', notes: '', location: '', start: '2026-12-22T15:00:00Z', end: '2026-12-22T16:00:00Z' } } });
  expect(eventView('cal', series, '20261221T090000Z')).toMatchObject({ title: 'Moved', recurrence_id: '20261221T090000Z', start: '2026-12-22T15:00:00.000Z', end: '2026-12-22T16:00:00.000Z' });
  expect(eventView('cal', series, '20261228T090000Z')).toMatchObject({ title: 'Title a', start: '2026-12-28T09:00:00.000Z', end: '2026-12-28T10:30:00.000Z' });
  expect(eventView('cal', series)?.changed_dates).toEqual({ '20261221T090000Z': '2026-12-22T15:00:00Z' });
  expect(eventView('cal', item('a', { series_start: '2026-12-14', series_end: '2026-12-16', all_day: true }), '20261228')).toMatchObject({ start: '2026-12-28', end: '2026-12-30' });
  expect(eventView('cal', series, 'no date')).toBeUndefined();
  // One date of somebody else's series that they called off, and the others.
  const meeting = { organizer: 'pat@y.test', mine: false, ended: false, mark: false, answer: '', guests: [] };
  const called = { ...series, meeting, overrides: { '20261221T090000Z': { ...series.overrides!['20261221T090000Z'], cancelled: true as const } } };
  expect(eventView('cal', called, '20261221T090000Z')?.cancelled).toBe(true);
  expect(eventView('cal', called, '20261228T090000Z')?.cancelled).toBe(false);
});

// A calendar whose key is replaced while its entries are read: they open only with the newer record.
const newer = (c: PersonalCalendar): PersonalCalendar => ({ ...c, snapshot: { ...c.snapshot, WrapRecord: 'newer' }, keyVersion: 2 });
const opensWith = (record: string) => vi.mocked(syncPersonalItems).mockImplementation(async (c, _s, _signal, prior) => {
  const keys = c.snapshot.WrapRecord;
  if (prior?.keys === keys) return { ...prior, token: prior.token };
  return { token: 't', keys, items: new Map([['a', item('a', keys === record ? {} : { unreadable: true, seen: { sealed: 'AQ==', late: [] } })]]) };
});
const only = () => vi.mocked(personalCalendars).mock.calls.filter((c) => c[3] !== undefined).map((c) => c[3]);
const day = async () => [{ uid: 'u', all_day: true, first_date: '2026-12-16', end_date: '2026-12-17' }];

it.each([['own', work], ['shared', { ...work, shared: { owner: 'ann@example.test' } }]])('reads the keys of an %s calendar once more before an entry counts as closed', async (_, c) => {
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(day);
  opensWith('newer');
  vi.mocked(personalCalendars).mockImplementation(async (_signal, _guard, _ready, id) => [id ? newer(c) : c]);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const titles = async () => (await data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).map((e) => e.title);
  expect(await titles()).toEqual(['Title a']);
  expect(only()).toEqual(['work']);
  // What was read under the older record is what the second reading compares with.
  expect(vi.mocked(syncPersonalItems).mock.calls[1][3]?.items.get('a')?.unreadable).toBe(true);
  expect(await titles()).toEqual(['Title a']);
  expect(only()).toEqual(['work']);
});

it('asks for the keys once for an entry that stays closed, and again only when nobody answered', async () => {
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(day);
  opensWith('never');
  let answer: () => PersonalCalendar[] = () => { throw new Error('offline'); };
  vi.mocked(personalCalendars).mockImplementation(async (_signal, _guard, _ready, id) => (id ? answer() : [work]));
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const titles = async () => (await data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).map((e) => e.title);
  expect(await titles()).toEqual([UNREADABLE_TITLE]);
  answer = () => [{ ...closed, id: 'work', unanswered: true }];
  expect(await titles()).toEqual([UNREADABLE_TITLE]);
  answer = () => [work];
  for (let i = 0; i < 3; i++) expect(await titles()).toEqual([UNREADABLE_TITLE]);
  expect(only()).toHaveLength(3);
});

it.each([['the user', work], ['somebody else', { ...work, shared: { owner: 'ann@example.test' } }]])('closes a calendar of %s that comes back with an older key, until the newer one is served', async (_, c) => {
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(day);
  opensWith('newer');
  let served: PersonalCalendar[] = [newer(c)];
  vi.mocked(personalCalendars).mockImplementation(async () => served);
  vi.mocked(listedCalendars).mockImplementation(async () => new Set(served.map((r) => r.id)));
  const data = sealedCalendarData(session());
  const rows = async () => (await data.listCalendars()).map((r) => [r.name, r.role]);
  const titles = async () => (await data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).map((e) => e.title);
  const open = await rows();
  expect(await titles()).toEqual(['Title a']);
  const older = [{ ...c, name: 'Older name', keyVersion: 1 }], shut = [[c.shared ? 'Closed, shared' : 'Closed', 'reader']];
  served = older;
  expect(await rows()).toEqual(shut);
  expect(await titles()).toEqual([]);
  // Not after a listing without it either.
  served = [];
  expect(await rows()).toEqual([]);
  served = older;
  expect(await rows()).toEqual(shut);
  served = [newer(c)];
  expect(await rows()).toEqual(open);
  expect(await titles()).toEqual(['Title a']);
  expect(vi.mocked(syncPersonalItems).mock.calls.every(([used]) => used.keyVersion === 2)).toBe(true);
  // A page opened anew has seen no newer key.
  served = older;
  expect((await sealedCalendarData(session()).listCalendars())[0].name).toBe('Older name');
});

it('takes no older key when it asks for the keys once more, on the page or for an export', async () => {
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(day);
  vi.mocked(otherCalendars).mockResolvedValue({ shared: 0, own: 0 });
  vi.mocked(calendarCrypto.exportEnd).mockImplementation(async () => piece('end'));
  vi.mocked(calendarCrypto.exportItem).mockRejectedValue(new Error('Calendar operation failed'));
  const older = { ...work, keyVersion: 1 };
  vi.mocked(personalCalendars).mockImplementation(async (_signal, _guard, _ready, id) => [id ? older : newer(work)]);
  opensWith('never');
  const data = sealedCalendarData(session());
  await data.listCalendars();
  expect((await data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).map((e) => e.title)).toEqual([UNREADABLE_TITLE]);
  expect(only()).toEqual(['work']);
  expect(await data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).toEqual([]); // closed by now
  opensWith('newer');
  const out = await sealedCalendarData(session()).exportAll(new AbortController().signal, () => {});
  expect(out.calendars.map((c) => [c.name, c.unreadable.length])).toEqual([['Work', 1]]);
  expect(vi.mocked(syncPersonalItems).mock.calls.every(([used]) => used.keyVersion === 2)).toBe(true);
});

it('an export reads the keys once more before it lists an entry or a calendar as closed', async () => {
  const shut: PersonalCalendar = { ...closed, id: 'shut', changedMembers: [] };
  vi.mocked(otherCalendars).mockResolvedValue({ shared: 0, own: 0 });
  vi.mocked(calendarCrypto.exportEnd).mockImplementation(async () => piece('end'));
  // The keys change after the entries were read: only the export itself is refused.
  vi.mocked(calendarCrypto.exportItem).mockImplementation(async (s) => {
    if ((s as { WrapRecord: string }).WrapRecord !== 'newer') throw new Error('Calendar operation failed');
    return { ics: piece('a;'), merged: true };
  });
  vi.mocked(syncPersonalItems).mockImplementation(async (c) => ({ token: 't', keys: c.snapshot.WrapRecord, items: new Map([['a', item('a')]]) }));
  vi.mocked(personalCalendars).mockImplementation(async (_signal, _guard, _ready, id) => (id === 'shut' ? [newer({ ...work, id, name: 'Shut' })] : id ? [newer(work)] : [work, shut]));
  const out = await sealedCalendarData(session()).exportAll(new AbortController().signal, () => {});
  expect(out.calendars.map((c) => [c.name, c.closed, pieces(c.ics), c.unreadable.length])).toEqual([['Work', undefined, ['a;', 'end'], 0], ['Shut', undefined, ['a;', 'end'], 0]]);
  expect(only()).toEqual(['work', 'shut']);
  // Without an answer nothing is saved that may be short.
  vi.mocked(personalCalendars).mockImplementation(async (_signal, _guard, _ready, id) => { if (id) throw new Error('offline'); return [work]; });
  await expect(sealedCalendarData(session()).exportAll(new AbortController().signal, () => {})).rejects.toThrow('could not be read');
  opensWith('newer');
  await expect(sealedCalendarData(session()).exportAll(new AbortController().signal, () => {})).rejects.toThrow('could not be read');
});

it('says where an event or a task comes from, never for one that is closed', () => {
  const origin = { booked: true, room: false, ended: false, email: 'eve@example.test' };
  const at = { series_start: '2026-12-16T09:00:00Z', series_end: '2026-12-16T10:00:00Z' };
  expect(eventView('work', item('a', { ...at, origin }))?.origin).toEqual(origin);
  expect(eventView('work', item('a', at))).not.toHaveProperty('origin');
  expect(eventView('work', item('a', { ...at, origin, unreadable: true }))).not.toHaveProperty('origin');
});

it('keeps nothing it read once the session is locked, and nothing that arrives after that', async () => {
  vi.mocked(personalCalendars).mockResolvedValue([work]);
  vi.mocked(calendarCrypto.expandSkeleton).mockImplementation(day);
  vi.mocked(syncPersonalItems).mockResolvedValue({ token: 't', items: new Map([['a', item('a')]]) });
  const s = session(), data = sealedCalendarData(s);
  await data.listCalendars();
  const [event] = await data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  let arrive!: () => void;
  vi.mocked(syncPersonalItems).mockImplementation(() => new Promise((go) => { arrive = () => go({ token: 't2', items: new Map([['a', item('a')]]) }); }));
  const late = data.listEvents(new Date(0), new Date(1), 'UTC', ['work']);
  await vi.waitFor(() => expect(arrive).toBeDefined());
  const listing = data.listCalendars();
  s.lifetime.abort();
  arrive();
  await expect(late).rejects.toThrow();
  expect(await listing.catch(() => [])).toEqual([]);
  // Even with a guard that lets everything pass, no entry is left to work on.
  await expect(data.deleteEvent!(event, 'all')).rejects.toMatchObject({ status: 404 });
  await expect(data.listEvents(new Date(0), new Date(1), 'UTC', ['work'])).rejects.toThrow();
  await expect(data.tasks!.listTasks({} as never)).rejects.toThrow();
});

// Each of these uses a calendar of its own: what was seen of one stays for the page.
const seen = (id: string, sequence: number) => {
  const hash = String(sequence).repeat(43) + '=';
  sawGrant(id, { sequence, hash });
  return hash;
};

it('reads a calendar again before anything is sealed in it once who has access to it changed', async () => {
  const sealed = vi.mocked(calendarCrypto.newPersonalEvent).mockResolvedValue(sealedOut);
  vi.mocked(calendarCrypto.editPersonalEvent).mockResolvedValue(sealedOut);
  vi.mocked(calendarCrypto.sealPersonalMetadata).mockResolvedValue(new Uint8Array([1]));
  vi.mocked(secureFetch).mockResolvedValue(new Response('{}', { status: 200 }));
  const old: PersonalCalendar = { ...work, id: 'turned', mark: seen('turned', 1) };
  const { data, ev } = await writableData({}, [old]);
  await data.createEvent!('turned', body);
  expect(sealed.mock.calls[0][0]).toBe(old.snapshot);
  expect(personalCalendars).toHaveBeenCalledOnce(); // nothing changed, so nothing was asked for again
  let n = 1;
  const turn = () => {
    const fresh: PersonalCalendar = { ...old, mark: seen('turned', ++n), snapshot: { ...snapshot, WrapRecord: 'key ' + n } };
    vi.mocked(personalCalendars).mockResolvedValue([fresh]);
    return fresh.snapshot;
  };
  let now = turn();
  await data.createEvent!('turned', body);
  expect(sealed.mock.lastCall![0]).toBe(now);
  now = turn();
  await data.updateEvent!(ev, body);
  expect(vi.mocked(calendarCrypto.editPersonalEvent).mock.lastCall![0]).toBe(now);
  now = turn();
  await data.patchCalendar!('turned', { name: 'Job' });
  expect(vi.mocked(calendarCrypto.sealPersonalMetadata).mock.lastCall![0]).toBe(now);
});

it.each([
  ['does not open any more', { unreadable: true as const, readOnly: true, mark: undefined }],
  ['comes back as it was', {}],
])('seals nothing in a calendar that %s after who has access to it changed, and has the page read again', async (how, change) => {
  const id = how.replaceAll(' ', '-');
  const old: PersonalCalendar = { ...work, id, mark: seen(id, 1) };
  const { data, ev } = await writableData({}, [old]);
  const told = vi.fn();
  data.onLate!(told);
  seen(id, 2);
  vi.mocked(personalCalendars).mockResolvedValue([{ ...old, ...change }]);
  const refused = { code: 'access_changed' };
  await expect(data.createEvent!(id, body)).rejects.toMatchObject(refused);
  await vi.waitFor(() => expect(told.mock.calls.flat().sort()).toEqual(['calendars', 'items']), 3000);
  // A row that doesn't open is closed at once, and says so to whatever comes next.
  const next = (code: string) => ('unreadable' in change ? { code } : refused);
  await expect(data.createEvent!(id, body)).rejects.toMatchObject(next('forbidden'));
  await expect(data.updateEvent!(ev, body)).rejects.toThrow();
  await expect(data.patchCalendar!(id, { name: 'Job' })).rejects.toMatchObject(next('not_found'));
  for (const op of ['newPersonalEvent', 'editPersonalEvent', 'sealPersonalMetadata'] as const) expect(calendarCrypto[op]).not.toHaveBeenCalled();
  expect(putPersonalObject).not.toHaveBeenCalled();
  expect(secureFetch).not.toHaveBeenCalled();
});

it('stops an import when who has access changes, rather than calling its rows unreadable', async () => {
  const old: PersonalCalendar = { ...work, id: 'filled', mark: seen('filled', 1) };
  vi.mocked(personalCalendars).mockResolvedValue([old]);
  vi.mocked(calendarCrypto.parseImport).mockResolvedValue({ rows: ['a', 'b', 'c'].map((uid, i) => ({ row: i + 1, uid, name: uid + '.ics', component: 'VEVENT' as const, ics: uid })), skipped: [] });
  vi.mocked(calendarCrypto.sealImportedObject).mockResolvedValueOnce(sealedOut)
    .mockImplementationOnce(async () => { seen('filled', 2); throw new Error('Calendar operation failed'); });
  vi.mocked(putPersonalObject).mockResolvedValue(undefined);
  const data = sealedCalendarData(session());
  await data.listCalendars();
  const result = await data.importCSV!('filled', new File(['BEGIN:VCALENDAR'], 'a.ics'), 'UTC', 'mdy');
  expect(result).toMatchObject({ imported: 1, skipped_count: 0, stopped: expect.stringContaining('who has access to this calendar changed') });
  expect(calendarCrypto.sealImportedObject).toHaveBeenCalledTimes(2);
});

it('offers a new name only for the user\'s own calendars, whatever they may do in another', async () => {
  const lost: PersonalCalendar = { ...theirs, id: 'lost', name: 'Shared calendar', named: undefined };
  vi.mocked(personalCalendars).mockResolvedValue([work, theirs, lost, { ...theirs, id: 'viewed', name: 'Club', readOnly: true }]);
  const data = sealedCalendarData(session());
  const rows = await data.listCalendars();
  expect(rows.map((r) => r.role)).toEqual(['owner', 'editor', 'editor', 'reader']);
  render(<CalendarDataContext.Provider value={data}><CalendarSidebar calendars={rows} hidden={new Set()} onToggle={() => {}} onChanged={() => {}} /></CalendarDataContext.Provider>);
  expect(screen.getAllByRole('button', { name: /^Edit / }).map((b) => b.getAttribute('aria-label'))).toEqual(['Edit Work']);
  // One without a name shows a neutral one, and nobody but its owner is asked for another.
  expect(screen.getByRole('checkbox', { name: /Shared calendar/ })).toBeTruthy();
  expect(screen.queryByRole('button', { name: /Keep this name|Save name/ })).toBeNull();
  for (const id of ['theirs', 'lost', 'viewed']) await expect(data.patchCalendar!(id, { name: 'Mine' })).rejects.toMatchObject({ status: 403 });
  expect(calendarCrypto.sealPersonalMetadata).not.toHaveBeenCalled();
});

it('gives no name to a calendar that is no longer the user\'s to name once it is read again', async () => {
  const old: PersonalCalendar = { ...work, id: 'handed', mark: seen('handed', 1) };
  const { data } = await writableData({}, [old]);
  vi.mocked(personalCalendars).mockResolvedValue([{ ...old, mark: seen('handed', 2), due: true, readOnly: true }]);
  await expect(data.patchCalendar!('handed', { name: 'Job' })).rejects.toMatchObject({ status: 403 });
  expect(calendarCrypto.sealPersonalMetadata).not.toHaveBeenCalled();
});
