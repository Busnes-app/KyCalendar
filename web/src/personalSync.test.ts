import { afterEach, expect, it, vi } from 'vitest';
import { syncPersonalItems } from './personalItems';
import type { PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({ calendarCrypto: { readPersonalItem: vi.fn() } }));
afterEach(() => { vi.resetAllMocks(); vi.unstubAllGlobals(); });
const calendar: PersonalCalendar = { id: 'personal', name: 'Calendar', components: ['VEVENT'], readOnly: false,
  snapshot: { ID: 'personal', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } };
const tok = (seq: number, epoch = 'e1', id = 'personal') => `urn:kycalendar:sync:${epoch}:${id}:${seq}`;
const session = { guard: vi.fn(async () => {}) } as unknown as CalendarSession;
const object = (name: string) => Response.json({ name, component: 'VEVENT', etag: 'e-' + name, parts_version: 1, uid: name, skeleton: 'S ' + name, sealed: 'AQ==' });

function server(changes: (token: string) => Response, names: string[]) {
  const calls: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    calls.push(url);
    const u = new URL(url, 'https://calendar.test');
    if (u.pathname.endsWith('/changes')) return changes(u.searchParams.get('sync_token') ?? '');
    if (u.pathname.endsWith('/objects')) return Response.json({ names, has_more: false });
    return object(decodeURIComponent(u.pathname.split('/').pop()!));
  }));
  return calls;
}

it('reads everything once, then only what changed', async () => {
  vi.mocked(calendarCrypto.readPersonalItem).mockImplementation(async (_s, item) => ({ title: 'T ' + (item as { uid: string }).uid, notes: '', date: '' }));
  let calls = server(() => Response.json({ changes: [{ seq: 1, name: 'a.ics', deleted: false }], sync_token: tok(1), has_more: false }), ['a.ics', 'b.ics']);
  const first = await syncPersonalItems(calendar, session, new AbortController().signal);
  expect(first.token).toBe(tok(1));
  expect([...first.items.keys()]).toEqual(['a.ics', 'b.ics']);
  // The head token is read before the listing, so a write during the read shows up next time.
  expect(calls.findIndex((c) => c.includes('/changes')) < calls.findIndex((c) => c.includes('/objects?'))).toBe(true);

  calls = server((token) => token === tok(1)
    ? Response.json({ changes: [{ seq: 2, name: 'b.ics', deleted: false }, { seq: 3, name: 'a.ics', deleted: true }, { seq: 4, name: 'c.ics', deleted: false }], sync_token: tok(4), has_more: false })
    : new Response(null, { status: 500 }), []);
  const second = await syncPersonalItems(calendar, session, new AbortController().signal, first);
  expect(second.token).toBe(tok(4));
  expect([...second.items.keys()].sort()).toEqual(['b.ics', 'c.ics']);
  expect(calls.filter((c) => c.includes('/objects/')).sort()).toEqual(['/api/e2ee/v1/calendars/personal/objects/b.ics', '/api/e2ee/v1/calendars/personal/objects/c.ics']);
  expect(first.items.has('a.ics')).toBe(true); // the prior snapshot is never changed in place
});

it('an expired token, or a delta over one page, reads everything again', async () => {
  vi.mocked(calendarCrypto.readPersonalItem).mockResolvedValue({ title: 'T', notes: '', date: '' });
  const prior = { token: tok(2), items: new Map() };
  for (const stale of [new Response(null, { status: 410 }), Response.json({ changes: [], sync_token: tok(3), has_more: true })]) {
    let delta = stale;
    const calls = server((token) => {
      if (token === tok(2)) return delta;
      return token === '' ? Response.json({ changes: [], sync_token: tok(1), has_more: true }) : Response.json({ changes: [], sync_token: tok(4), has_more: false });
    }, ['a.ics']);
    delta = stale;
    const next = await syncPersonalItems(calendar, session, new AbortController().signal, prior);
    expect(next.token).toBe(tok(4));
    expect([...next.items.keys()]).toEqual(['a.ics']);
    expect(calls.some((c) => c.includes('/objects?'))).toBe(true);
  }
});

it('a first read starts at the head the listing gave, and from the beginning once that expired', async () => {
  vi.mocked(calendarCrypto.readPersonalItem).mockResolvedValue({ title: 'T', notes: '', date: '' });
  const listed = { ...calendar, head: tok(900) };
  const asked = (calls: string[]) => calls.filter((c) => c.includes('/changes')).map((c) => new URL(c, 'https://calendar.test').searchParams.get('sync_token'));
  let calls = server((token) => token === tok(900)
    ? Response.json({ changes: [{ seq: 901, name: 'a.ics', deleted: false }], sync_token: tok(901), has_more: false }) : new Response(null, { status: 500 }), ['a.ics']);
  const first = await syncPersonalItems(listed, session, new AbortController().signal);
  expect([first.token, [...first.items.keys()], asked(calls)]).toEqual([tok(901), ['a.ics'], [tok(900)]]);
  // A head ahead of what was seen is where the full read after an expired delta starts too.
  calls = server((token) => token === tok(900) ? Response.json({ changes: [], sync_token: tok(900), has_more: false }) : new Response(null, { status: 410 }), ['a.ics']);
  await syncPersonalItems(listed, session, new AbortController().signal, { token: tok(2), items: new Map() });
  expect(asked(calls)).toEqual([tok(2), tok(900)]);
  calls = server((token) => token ? new Response(null, { status: 410 }) : Response.json({ changes: [], sync_token: tok(3, 'e2'), has_more: false }), ['a.ics']);
  expect((await syncPersonalItems(listed, session, new AbortController().signal)).token).toBe(tok(3, 'e2'));
  expect(asked(calls)).toEqual([tok(900), null]);
  // Gone at the beginning too: refused, not asked for ever.
  calls = server(() => new Response(null, { status: 410 }), []);
  await expect(syncPersonalItems(listed, session, new AbortController().signal)).rejects.toThrow('Could not read');
  expect(calls).toHaveLength(2);
  // A token of another calendar is refused like any other.
  server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), []);
  await expect(syncPersonalItems({ ...calendar, head: tok(5, 'e1', 'other') }, session, new AbortController().signal)).rejects.toThrow('Invalid change listing');
});

it('a server that never finishes its change list is refused', async () => {
  server(() => Response.json({ changes: [], sync_token: tok(0), has_more: true }), []);
  await expect(syncPersonalItems(calendar, session, new AbortController().signal)).rejects.toThrow('Could not read');
});

it('an item that will not open keeps its skeleton as a placeholder', async () => {
  vi.mocked(calendarCrypto.readPersonalItem).mockRejectedValue(new Error('Calendar operation failed'));
  server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), ['a.ics']);
  const { items } = await syncPersonalItems(calendar, session, new AbortController().signal);
  const a = items.get('a.ics')!;
  expect([a.unreadable, a.title, a.wire.skeleton, a.etag]).toEqual([true, '', 'S a.ics', '']);
});

it('reads placeholders again once the collection\'s keys change, and only then', async () => {
  let readable = false;
  vi.mocked(calendarCrypto.readPersonalItem).mockImplementation(async (_s, item) => {
    if ((item as { uid: string }).uid === 'p.ics' && !readable) throw new Error('Calendar operation failed');
    return { title: 'T', notes: '', date: '' };
  });
  server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), ['a.ics', 'p.ics']);
  const first = await syncPersonalItems(calendar, session, new AbortController().signal);
  expect(first.items.get('p.ics')?.unreadable).toBe(true);
  readable = true;
  // Same keys: the placeholder is not fetched again.
  let calls = server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), []);
  const same = await syncPersonalItems(calendar, session, new AbortController().signal, first);
  expect(calls.filter((c) => c.includes('/objects/'))).toEqual([]);
  expect(same.items.get('p.ics')?.unreadable).toBe(true);
  // A new key record: every item is read again, and the placeholder now opens.
  const rotated = { ...calendar, snapshot: { ...calendar.snapshot, WrapRecord: 'v2' } };
  calls = server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), []);
  const next = await syncPersonalItems(rotated, session, new AbortController().signal, same);
  expect(calls.filter((c) => c.includes('/objects/')).sort()).toEqual(['/api/e2ee/v1/calendars/personal/objects/a.ics', '/api/e2ee/v1/calendars/personal/objects/p.ics']);
  expect(next.items.get('p.ics')?.unreadable).toBeUndefined();
});

it('reads every item in the browser\'s time zone, and again once that changes', async () => {
  vi.mocked(calendarCrypto.readPersonalItem).mockResolvedValue({ title: 'T', notes: '', date: '' });
  const zones = () => vi.mocked(calendarCrypto.readPersonalItem).mock.calls.map(([, item]) => (item as { zone: string }).zone);
  let zone = 'Europe/Berlin';
  const real = Intl.DateTimeFormat.prototype.resolvedOptions;
  const spy = vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockImplementation(function (this: Intl.DateTimeFormat) { return { ...real.call(this), timeZone: zone }; });
  try {
    server(() => Response.json({ changes: [], sync_token: tok(1), has_more: false }), ['a.ics']);
    const first = await syncPersonalItems(calendar, session, new AbortController().signal);
    const second = await syncPersonalItems(calendar, session, new AbortController().signal, first);
    expect(zones()).toEqual(['Europe/Berlin']);
    zone = 'Asia/Tokyo';
    await syncPersonalItems(calendar, session, new AbortController().signal, second);
    expect(zones()).toEqual(['Europe/Berlin', 'Asia/Tokyo']);
  } finally { spy.mockRestore(); }
});

it('an opened item that no longer opens under new keys stops showing its text', async () => {
  let opens = true;
  vi.mocked(calendarCrypto.readPersonalItem).mockImplementation(async () => {
    if (!opens) throw new Error('Calendar operation failed');
    return { title: 'Private', notes: '', date: '' };
  });
  server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), ['a.ics']);
  const first = await syncPersonalItems(calendar, session, new AbortController().signal);
  expect(first.items.get('a.ics')?.title).toBe('Private');
  opens = false;
  const rotated = { ...calendar, snapshot: { ...calendar.snapshot, WrapRecord: 'v2' } };
  server(() => Response.json({ changes: [], sync_token: tok(5), has_more: false }), []);
  const next = await syncPersonalItems(rotated, session, new AbortController().signal, first);
  expect([next.items.get('a.ics')?.unreadable, next.items.get('a.ics')?.title]).toEqual([true, '']);
});

it('a change listing that goes back, or names another calendar, is refused', async () => {
  vi.mocked(calendarCrypto.readPersonalItem).mockResolvedValue({ title: 'T', notes: '', date: '' });
  const prior = { token: tok(5), items: new Map() };
  const bad = [
    { changes: [], sync_token: tok(4), has_more: false }, // an older head
    { changes: [{ seq: 5, name: 'a.ics', deleted: true }], sync_token: tok(6), has_more: false }, // a change already seen
    { changes: [{ seq: 7, name: 'a.ics', deleted: false }, { seq: 6, name: 'b.ics', deleted: true }], sync_token: tok(7), has_more: false }, // out of order
    { changes: [{ seq: 8, name: 'a.ics', deleted: true }], sync_token: tok(7), has_more: false }, // past its own head
    { changes: [{ name: 'a.ics', deleted: true }], sync_token: tok(6), has_more: false }, // no sequence
    { changes: [], sync_token: tok(6, 'e1', 'other'), has_more: false }, // another calendar
    { changes: [], sync_token: tok(6, 'e2'), has_more: false }, // another epoch without a 410
    { changes: [], sync_token: 'head', has_more: false },
  ];
  for (const page of bad) {
    server(() => Response.json(page), ['a.ics']);
    await expect(syncPersonalItems(calendar, session, new AbortController().signal, prior), JSON.stringify(page)).rejects.toThrow();
  }
  // An expired token's full read must not land behind what was seen, within one epoch.
  server((token) => token ? new Response(null, { status: 410 }) : Response.json({ changes: [], sync_token: tok(3), has_more: false }), ['a.ics']);
  await expect(syncPersonalItems(calendar, session, new AbortController().signal, prior)).rejects.toThrow('Could not read');
  // A new epoch (a restore) starts again.
  server((token) => token ? new Response(null, { status: 410 }) : Response.json({ changes: [], sync_token: tok(3, 'e2'), has_more: false }), ['a.ics']);
  expect((await syncPersonalItems(calendar, session, new AbortController().signal, prior)).token).toBe(tok(3, 'e2'));
});
