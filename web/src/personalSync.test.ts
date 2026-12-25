import { afterEach, expect, it, vi } from 'vitest';
import { syncPersonalItems } from './personalItems';
import type { PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({ calendarCrypto: { readPersonalItem: vi.fn(), lateParts: vi.fn() } }));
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

it('remembers what was there when a key was replaced, and marks what is new under it', async () => {
  const signal = new AbortController().signal;
  const none = Response.json({ changes: [], sync_token: tok(1), has_more: false });
  const change = (seq: number, ...names: string[]) => Response.json({ sync_token: tok(seq), has_more: false,
    changes: names.map((name, i) => ({ seq: seq - names.length + 1 + i, name, deleted: false })) });
  // What the server serves for each object; "x" stands for something that isn't a list of parts.
  const sealed: Record<string, string> = { 'a.ics': 'A1', 'p.ics': 'P1' };
  const serve = (answer: Response, names: string[] = []) => {
    server(() => answer, names);
    const plain = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (url, init) => {
      const name = String(url).split('/objects/')[1];
      return name ? Response.json({ ...await object(name).json(), sealed: sealed[name] }) : plain(url, init);
    });
  };
  let closed = 'P1';
  vi.mocked(calendarCrypto.readPersonalItem).mockImplementation(async (_s, item) => {
    if ((item as { sealed: string }).sealed === closed) throw new Error('Calendar operation failed');
    return { title: 'T', notes: '', date: '' };
  });
  // As clientcore.LateParts, for objects of one part.
  vi.mocked(calendarCrypto.lateParts).mockImplementation(async ({ Sealed, Before, Late }) => {
    if (Sealed === 'x') throw new Error('Calendar operation failed');
    return Sealed === Before ? Late : [0];
  });
  const at = (keyVersion: number) => ({ ...calendar, keyVersion, snapshot: { ...calendar.snapshot, WrapRecord: 'v' + keyVersion } });
  const late = (s: { items: Map<string, { wire: { late?: number[] } }> }) => [...s.items].filter(([, i]) => i.wire.late).map(([n]) => n).sort();

  serve(none, ['a.ics', 'p.ics']);
  let s = await syncPersonalItems(at(1), session, signal);
  // The first reading under the new key: what came before it was seen can't be told apart.
  sealed['b.ics'] = 'B1';
  serve(change(2, 'b.ics'));
  s = await syncPersonalItems(at(2), session, signal, s);
  expect(calendarCrypto.lateParts).not.toHaveBeenCalled();
  expect([s.newest, late(s)]).toEqual([2, []]);

  // From now on: a new object, a known one with another part, and one that can't be opened yet.
  Object.assign(sealed, { 'b.ics': 'B2', 'c.ics': 'C1', 'd.ics': 'x' });
  serve(change(5, 'b.ics', 'c.ics', 'd.ics'));
  s = await syncPersonalItems(at(2), session, signal, s);
  expect(calendarCrypto.lateParts).toHaveBeenCalledWith({ Sealed: 'B2', Before: 'B1', Late: [], Newest: 2 });
  expect(late(s)).toEqual(['b.ics', 'c.ics']);
  // Served again, they stay what they were. What only opens now is judged by when it came.
  closed = '';
  sealed['d.ics'] = 'D1';
  serve(change(9, 'a.ics', 'b.ics', 'd.ics', 'p.ics'));
  s = await syncPersonalItems(at(2), session, signal, s);
  expect(late(s)).toEqual(['b.ics', 'c.ics', 'd.ics']);
  // An entry from before that was served damaged for a while is still the holder's.
  for (const [seq, wire] of [[10, 'x'], [11, 'A1']] as const) {
    sealed['a.ics'] = wire;
    serve(change(seq, 'a.ics'));
    s = await syncPersonalItems(at(2), session, signal, s);
    expect(late(s)).toEqual(['b.ics', 'c.ics', 'd.ics']);
  }
  // Nor does another key, or reading everything again, make them the holder's.
  serve(change(11));
  s = await syncPersonalItems(at(3), session, signal, s);
  expect([s.newest, late(s)]).toEqual([3, ['b.ics', 'c.ics', 'd.ics']]);
  sealed['e.ics'] = 'E1';
  let first = true;
  serve(none, ['a.ics', 'b.ics', 'c.ics', 'd.ics', 'e.ics', 'p.ics']);
  const listing = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (url, init) => {
    if (!String(url).includes('/changes')) return listing(url, init);
    if (first) { first = false; return new Response(null, { status: 410 }); }
    return change(12);
  });
  // A listing with older key records doesn't take back what was seen.
  s = await syncPersonalItems(at(1), session, signal, s);
  expect([s.newest, late(s)]).toEqual([3, ['b.ics', 'c.ics', 'd.ics', 'e.ics']]);
});

it('never opens an entry as the holder\'s when its parts could not be checked', async () => {
  const signal = new AbortController().signal;
  let sealed = 'A1';
  const read = async (seq: number, prior?: Awaited<ReturnType<typeof syncPersonalItems>>) => {
    const changes = prior ? [{ seq, name: 'a.ics', deleted: false }] : [];
    server(() => Response.json({ changes, sync_token: tok(seq), has_more: false }), ['a.ics']);
    const plain = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation(async (url, init) =>
      String(url).includes('/objects/') ? Response.json({ ...await object('a.ics').json(), sealed }) : plain(url, init));
    vi.mocked(calendarCrypto.readPersonalItem).mockClear();
    return syncPersonalItems({ ...calendar, keyVersion: 2 }, session, signal, prior);
  };
  const item = (s: Awaited<ReturnType<typeof read>>) => s.items.get('a.ics')!;
  vi.mocked(calendarCrypto.readPersonalItem).mockResolvedValue({ title: 'T', notes: '', date: '' });

  // The check fails altogether: closed, and the reading before stays the last one.
  const first = await read(1);
  expect([item(first).unreadable, item(first).wire.late]).toEqual([undefined, undefined]);
  vi.mocked(calendarCrypto.lateParts).mockRejectedValue(new Error('Calendar operation failed'));
  sealed = 'A2';
  const failed = await read(2, first);
  expect([item(failed).unreadable, item(failed).seen]).toEqual([true, { sealed: 'A1', late: [] }]);
  expect(calendarCrypto.readPersonalItem).not.toHaveBeenCalled();

  // Only the earlier reading can't be compared with: it opens, with its parts late.
  vi.mocked(calendarCrypto.lateParts).mockImplementation(async ({ Before }) => {
    if (Before) throw new Error('Calendar operation failed');
    return [0];
  });
  const late = await read(3, failed);
  expect([item(late).unreadable, item(late).wire.late]).toEqual([undefined, [0]]);

  // An oversized first reading is closed and never what a later one is compared with.
  sealed = 'A'.repeat((4 << 20) + 1);
  const large = await read(1);
  expect([item(large).unreadable, item(large).seen]).toEqual([true, { sealed: '', late: [] }]);
  expect(calendarCrypto.readPersonalItem).not.toHaveBeenCalled();
  sealed = 'A1';
  expect(item(await read(2, large)).wire.late).toEqual([0]);
});
