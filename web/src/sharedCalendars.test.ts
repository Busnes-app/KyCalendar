import { afterEach, expect, it, vi } from 'vitest';
import { confirmMember, listedCalendars, personalCalendars } from './calendarAccount';
import { defaultTarget, type CalendarInfo } from './calendarApi';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { grantTargets: vi.fn(async () => []), loadPins: vi.fn(async () => true), personalMetadata: vi.fn(async () => ({ name: 'Mine', due: false, unfinished: false, version: 1 })), sharedMetadata: vi.fn(),
    chainOwner: vi.fn(async () => 'usr_ann'), contactStatus: vi.fn(async () => []), newSharedOwner: vi.fn(async () => null) },
  wipeCalendarAccount: vi.fn(),
}));
afterEach(() => { vi.clearAllMocks(); vi.unstubAllGlobals(); });

const collection = (id: string, role: string, extra = {}) => ({ id, role, kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==', ...extra });
function server(calendars: object[], lookup = async () => Response.json({ user_id: 'usr_ann' }), me = 'me@example.test') {
  const paths: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    paths.push(path);
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars });
    if (path.startsWith('/api/e2ee/v1/accounts/lookup?')) return lookup();
    if (path === '/api/auth/me') return Response.json({ authenticated: true, user: { email: me } });
    if (path.endsWith('/wraps')) {
      return Response.json({ calendar_wraps: calendars.flatMap((c) => 'id' in c ? [
        { calendar_id: c.id, version: 1, wrap_record: 'AQ==', wrapped_seed: 'AQ==' }, { calendar_id: c.id, version: 2, wrap_record: 'Ag==', wrapped_seed: 'Ag==' },
        { calendar_id: c.id, version: 3, former: true, wrap_record: 'Aw==', wrapped_seed: 'Aw==' }] : []) });
    }
    return Response.json({ records: [{ seq: 1, record: 'AQ==', sealed: 'AQ==', account_key_version: 1 }] });
  }));
  return paths;
}
const load = () => personalCalendars(new AbortController().signal, async () => {});

it('opens a shared calendar from its owner\'s chains and the owner\'s signed grant', async () => {
  const paths = server([collection('own', 'owner'), collection('edit', 'editor'), collection('read', 'reader'), collection('team', 'reader', { kind: 'group' })]);
  vi.mocked(calendarCrypto.sharedMetadata).mockImplementation(async (s) => ({ name: 'Garden', owner: 'ann@example.test', writable: (s as { ID: string }).ID === 'edit', due: false, version: 2 }));
  const rows = await load();
  expect(rows.map((r) => [r.id, r.name, r.readOnly, r.shared])).toEqual([
    ['own', 'Mine', false, undefined], ['edit', 'Garden', false, { owner: 'ann@example.test' }], ['read', 'Garden', true, { owner: 'ann@example.test' }]]);
  expect(rows.map((r) => r.keyVersion)).toEqual([1, 2, 2]);
  const snapshot = vi.mocked(calendarCrypto.sharedMetadata).mock.calls[0][0] as { WrapRecord: string; Older: object[]; Contacts: object };
  expect(snapshot.WrapRecord).toBe('Ag=='); // the newest key this account still holds
  expect(snapshot.Older).toEqual([{ WrapRecord: 'AQ==', WrappedSeed: 'AQ==' }]);
  expect(Object.keys(snapshot.Contacts)).toEqual(['usr_ann']);
  expect(paths.filter((p) => p.startsWith('/api/e2ee/v1/accounts/usr_ann/chains/bundle'))).toHaveLength(1);
  expect(vi.mocked(calendarCrypto.loadPins)).toHaveBeenCalledOnce();
});

it('the owner\'s signature decides the right to write, not the role the server lists', async () => {
  server([collection('a', 'editor')]);
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: false, due: false, version: 1 });
  expect((await load())[0].readOnly).toBe(true);
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: true, due: false, version: 1 });
  server([collection('a', 'editor', { rotate_required: true })]);
  expect((await load())[0].readOnly).toBe(true);
});

it('somebody else\'s calendar is for reading while its key must be replaced, the owner\'s account key too', async () => {
  server([collection('a', 'editor')]);
  // The module says so once the owner's account key has another version than the one it was sealed under.
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: true, due: true, version: 1 });
  expect((await load()).map((r) => [r.name, r.unreadable, r.readOnly, r.due])).toEqual([['Garden', undefined, true, true]]);
});

it('reads one calendar alone when asked to', async () => {
  const paths = server([collection('a', 'owner'), collection('b', 'owner'), collection('c', 'editor')]);
  const rows = await personalCalendars(new AbortController().signal, async () => {}, undefined, 'b');
  expect(rows.map((r) => r.id)).toEqual(['b']);
  expect(paths.filter((p) => /calendars\/(a|c)\//.test(p))).toEqual([]);
});

it('a calendar of the user\'s own whose key is due to change opens, for reading', async () => {
  server([collection('a', 'owner'), collection('b', 'owner', { rotate_required: true })]);
  vi.mocked(calendarCrypto.personalMetadata).mockResolvedValueOnce({ name: 'Mine', due: true, unfinished: false, version: 1 });
  expect((await load()).map((r) => [r.name, r.unreadable, r.readOnly, r.due])).toEqual([['Mine', undefined, true, true], ['Mine', undefined, true, true]]);
});

it('a damaged older key closes nothing but what is under it', async () => {
  server([collection('a', 'owner')]);
  const wraps = [{ version: 2, wrap_record: 'Ag==', wrapped_seed: 'Ag==' }, { version: 1, wrap_record: 'AQ==', wrapped_seed: '' }, null];
  const served = vi.mocked(fetch).getMockImplementation()!;
  vi.mocked(fetch).mockImplementation(async (path, init) => (String(path).endsWith('/wraps')
    ? Response.json({ calendar_wraps: wraps.map((w) => w && { calendar_id: 'a', ...w }) }) : served(path, init)));
  expect((await load())[0].unreadable).toBeUndefined();
  expect(vi.mocked(calendarCrypto.personalMetadata).mock.calls[0][0]).toMatchObject({ WrapRecord: 'Ag==', Older: [] });
  // Nor does one whose version is no number change the order of the others, wherever it stands.
  const row = (version: unknown, bytes: string) => ({ version: version as number, wrap_record: bytes, wrapped_seed: bytes });
  for (const bad of [undefined, 'x', 0, 1.5, 2 ** 60, null]) {
    vi.mocked(calendarCrypto.personalMetadata).mockClear();
    wraps.splice(0, wraps.length, row(1, 'AQ=='), row(bad, 'Zg=='), row(3, 'Aw=='), row(bad, 'Zg=='), row(2, 'Ag=='));
    await load();
    expect(vi.mocked(calendarCrypto.personalMetadata).mock.calls[0][0]).toMatchObject({ WrapRecord: 'Aw==',
      Older: [{ WrapRecord: 'Ag==', WrappedSeed: 'Ag==' }, { WrapRecord: 'AQ==', WrappedSeed: 'AQ==' }] });
  }
});

it('a calendar listed as the user\'s own is opened as own only', async () => {
  server([collection('a', 'owner')]);
  vi.mocked(calendarCrypto.personalMetadata).mockRejectedValueOnce(new Error('Calendar operation failed'));
  const [row] = await load();
  expect([row.unreadable, row.shared]).toEqual([true, undefined]);
  expect(calendarCrypto.sharedMetadata).not.toHaveBeenCalled();
});

it('says who a closed shared calendar is from: someone new, or an owner whose key changed', async () => {
  const ann = { account: 'usr_ann', email: 'ann@example.test', safetyNumber: '1 2', head: 'ab' };
  server([collection('a', 'reader')]);
  vi.mocked(calendarCrypto.sharedMetadata).mockRejectedValue(new Error('Calendar operation failed'));
  vi.mocked(calendarCrypto.newSharedOwner).mockResolvedValueOnce(ann);
  expect((await load())[0]).toMatchObject({ unreadable: true, readOnly: true, shared: { owner: 'ann@example.test' }, newOwner: ann, changedMembers: [] });
  // The question is asked of the calendar's own signed records, not of whoever the list names.
  expect(vi.mocked(calendarCrypto.newSharedOwner).mock.calls[0][0]).toMatchObject({ ID: 'a', Chain: ['AQ=='], Grants: ['AQ=='], Contacts: { usr_ann: { Bundles: ['AQ=='] } } });
  vi.mocked(calendarCrypto.contactStatus).mockResolvedValueOnce([ann]);
  const [changed] = await load();
  expect(changed).toMatchObject({ unreadable: true, shared: { owner: 'ann@example.test' }, changedMembers: [ann] });
  expect(changed.newOwner).toBeUndefined();
});

it('offers a new owner only under an address the server knows them by', async () => {
  const ann = { account: 'usr_ann', email: 'boss+1@example.test', safetyNumber: '1 2', head: 'ab' };
  vi.mocked(calendarCrypto.sharedMetadata).mockRejectedValue(new Error('Calendar operation failed'));
  vi.mocked(calendarCrypto.newSharedOwner).mockResolvedValue(ann);
  const two = [collection('a', 'reader'), collection('b', 'reader')];
  const paths = server(two);
  expect((await load()).map((r) => r.newOwner)).toEqual([ann, ann]);
  expect(paths.filter((p) => p.includes('/lookup'))).toEqual(['/api/e2ee/v1/accounts/lookup?email=boss%2B1%40example.test']);
  // `moved` only on a clear answer: an outage says nothing about their address.
  for (const [lookup, moved] of [[async () => Response.json({ user_id: 'usr_boss' }), true], [async () => new Response(null, { status: 404 }), true],
      [async () => new Response(null, { status: 503 }), undefined]] as const) {
    server(two, lookup);
    expect((await load()).map((r) => r.ownerMoved)).toEqual([moved, moved]);
    for (const r of await load()) expect(r).toMatchObject({ unreadable: true, shared: { owner: '' } });
    expect((await load()).some((r) => r.newOwner)).toBe(false);
  }
  // An address that turns the text around it is nobody's, whatever the server answers.
  vi.mocked(calendarCrypto.newSharedOwner).mockResolvedValue({ ...ann, email: 'ann\u202e@example.test' });
  server(two);
  expect((await load()).some((r) => r.newOwner)).toBe(false);
  vi.mocked(calendarCrypto.newSharedOwner).mockResolvedValue(null);
});

it('a malformed shared calendar never keeps the user\'s own from opening', async () => {
  server([collection('bad', 'reader', { sealed_metadata: '' }), collection('own', 'owner')]);
  expect((await load()).map((r) => [r.id, r.unreadable === true])).toEqual([['own', false], ['bad', true]]);
  // One without a usable ID shows as closed too, under a key of this browser's; no request carries it.
  const paths = server([collection('bad', 'reader', { components: 'VEVENT' }), collection('', 'reader'), collection('..', 'editor'), { role: 'reader', kind: 'personal' },
    collection('own', 'owner'), collection('good', 'reader'), collection('unusable/0', 'reader', { kind: 'group' })]); // a key for that name changes nothing
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: false, due: false, version: 1 });
  expect((await load()).map((r) => [r.id, r.unreadable === true])).toEqual([['own', false], ['bad', true], ['good', false],
    ['unusable/0', true], ['unusable/1', true], ['unusable/2', true]]);
  expect(paths.filter((p) => /unusable|calendars\/(\/|\.)/.test(p))).toEqual([]);
  // The user's own calendars never drop out unnoticed.
  server([collection('own', 'owner', { components: null })]);
  await expect(load()).rejects.toThrow('Invalid Calendar collection.');
});

it('loads shared calendars side by side, a few at a time, and a failure stays with its own', async () => {
  const ids = ['s0', 's1', 's2', 's3', 's4', 's5'];
  server([...ids.map((id) => collection(id, 'reader')), collection('own', 'owner')]);
  let running = 0, most = 0;
  const waiting: (() => void)[] = [];
  vi.mocked(calendarCrypto.sharedMetadata).mockImplementation(async (s) => {
    const { ID } = s as { ID: string };
    most = Math.max(most, ++running);
    await new Promise<void>((go) => { waiting.push(go); });
    running--;
    if (ID === 's1') throw new Error('Calendar operation failed');
    return { name: ID, owner: 'ann@example.test', writable: false, due: false, version: 1 };
  });
  const loading = load();
  await vi.waitFor(() => expect(waiting).toHaveLength(4));
  // The last to start finish first; the list keeps the server's order.
  while (waiting.length > 0) { waiting.pop()!(); await new Promise((r) => setTimeout(r)); }
  expect((await loading).map((r) => [r.id, r.unreadable === true])).toEqual([['own', false], ...ids.map((id) => [id, id === 's1'])]);
  expect(most).toBe(4);
});

it('hands over the user\'s own calendars before any shared one answers, and gives each a time limit', async () => {
  vi.useFakeTimers();
  try {
    server([collection('stuck', 'reader'), collection('own', 'owner'), collection('good', 'reader')]);
    vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: false, due: false, version: 1 });
    const answer = vi.mocked(fetch).getMockImplementation()!;
    let ended = false;
    vi.mocked(fetch).mockImplementation((path, init) => (String(path).includes('/calendars/stuck/')
      ? new Promise((_, reject) => { init!.signal!.addEventListener('abort', () => { ended = true; reject(new Error('aborted')); }); }) : answer(path, init)));
    const own = vi.fn();
    let done: { id: string; unreadable?: true }[] | undefined;
    void personalCalendars(new AbortController().signal, async () => {}, own).then((rows) => { done = rows; });
    await vi.advanceTimersByTimeAsync(9_000);
    expect(own.mock.calls.map(([rows, unopened]) => [rows.map((r: { id: string }) => r.id), unopened])).toEqual([[['own'], 0]]);
    expect(done).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(done!.map((r) => [r.id, r.unreadable === true])).toEqual([['own', false], ['stuck', true], ['good', false]]);
    expect(ended).toBe(true);
  } finally {
    vi.useRealTimers();
  }
});

it('everything done for one shared calendar ends with its time, and what several use goes on for the others', async () => {
  vi.useFakeTimers();
  try {
    const ids = ['a', 'b', 'c', 'd', 'e'];
    const ann = { account: 'usr_ann', email: 'ann@example.test', safetyNumber: '1 2', head: 'ab' };
    vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: false, due: false, version: 1 });
    const run = async (slow: (path: string) => number) => {
      const paths = server([...ids.map((id) => collection(id, 'reader')), collection('own', 'owner')]);
      const answer = vi.mocked(fetch).getMockImplementation()!;
      const ended: string[] = [];
      vi.mocked(fetch).mockImplementation(async (path, init) => {
        const wait = slow(String(path));
        if (wait > 0) {
          await new Promise<void>((go, reject) => {
            const stop = () => { clearTimeout(timer); ended.push(String(path)); reject(new Error('aborted')); };
            const timer = setTimeout(() => { init!.signal!.removeEventListener('abort', stop); go(); }, wait);
            init!.signal!.addEventListener('abort', stop);
          });
        }
        return answer(path, init);
      });
      let rows: string[] | undefined;
      void personalCalendars(new AbortController().signal, async () => {}).then((all) => { rows = all.filter((r) => r.unreadable).map((r) => r.id); });
      return { paths, ended, closed: () => rows };
    };
    // Its own records take 6 s of 'a's 10 s, so the owner's, which take 8 s, come too late for it;
    // they still open the others, 'e' among them, which starts only once one is done.
    let t = await run((p) => (p.includes('/calendars/a/') ? 6_000 : p.includes('/accounts/usr_ann/') ? 8_000 : 0));
    await vi.advanceTimersByTimeAsync(8_000);
    expect(t.closed()).toEqual([]);
    t = await run((p) => (/\/calendars\/[a-d]\//.test(p) ? 6_000 : p.includes('/accounts/usr_ann/') ? 8_000 : 0));
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.closed()).toBeUndefined();
    await vi.advanceTimersByTimeAsync(4_000);
    expect(t.closed()).toEqual(['a', 'b', 'c', 'd']);
    expect(t.ended).toEqual([]);
    expect(t.paths.filter((p) => p.includes('/accounts/usr_ann/chains/bundle'))).toHaveLength(1);
    // What nobody answers ends by itself.
    t = await run((p) => (p.includes('/accounts/usr_ann/') ? 1e9 : 0));
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.closed()).toEqual(ids);
    expect(t.ended).toHaveLength(2);

    // The questions asked once it can't be opened count too, and none is asked after its time.
    vi.mocked(calendarCrypto.sharedMetadata).mockRejectedValue(new Error('Calendar operation failed'));
    vi.mocked(calendarCrypto.newSharedOwner).mockResolvedValue(ann);
    t = await run((p) => (p.includes('/lookup') ? 1e9 : 0));
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.closed()).toEqual(ids);
    expect(t.ended.filter((p) => p.includes('/lookup'))).toHaveLength(1);
    let refuse!: () => void;
    vi.mocked(calendarCrypto.sharedMetadata).mockImplementation(() => new Promise((_, reject) => { refuse = () => reject(new Error('Calendar operation failed')); }));
    vi.mocked(calendarCrypto.newSharedOwner).mockClear();
    ids.splice(1);
    t = await run(() => 0);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(t.closed()).toEqual(['a']);
    refuse();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(calendarCrypto.newSharedOwner).not.toHaveBeenCalled();
    expect(t.paths.some((p) => p.includes('/lookup'))).toBe(false);
    // Nor does a slow step before the owner's records start their fetch afterwards.
    let owner!: (id: string) => void;
    vi.mocked(calendarCrypto.chainOwner).mockImplementationOnce(() => new Promise((go) => { owner = go; }));
    t = await run(() => 0);
    await vi.advanceTimersByTimeAsync(10_000);
    owner('usr_ann');
    await vi.advanceTimersByTimeAsync(1_000);
    expect(t.paths.some((p) => p.includes('/accounts/usr_ann/'))).toBe(false);
  } finally {
    vi.mocked(calendarCrypto.newSharedOwner).mockResolvedValue(null);
    vi.useRealTimers();
  }
});

it('says which calendars the server still lists, and only on a clear answer', async () => {
  const signal = new AbortController().signal;
  const paths = server([collection('own', 'owner'), collection('a', 'reader'), collection('old', 'reader', { archived: true })]);
  expect([...await listedCalendars(signal)]).toEqual(['own', 'a']);
  expect(paths).toEqual(['/api/e2ee/v1/calendars']);
  for (const answer of [() => Response.json({}), () => Response.json([]), () => Response.json({ calendars: [] }, { status: 503 }), () => new Response('<html>')]) {
    vi.stubGlobal('fetch', vi.fn(async () => answer()));
    await expect(listedCalendars(signal)).rejects.toThrow();
  }
});

it('opens 50 shared calendars at most and says how many it left', async () => {
  const paths = server([...Array.from({ length: 53 }, (_, i) => collection('s' + i, 'reader')), collection('', 'reader'), collection('own', 'owner')]);
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: false, due: false, version: 1 });
  const own = vi.fn();
  expect(await personalCalendars(new AbortController().signal, async () => {}, own)).toHaveLength(51);
  expect(own.mock.calls[0][1]).toBe(4);
  expect(paths.filter((p) => /\/calendars\/s\d+\/chains\/grant/.test(p))).toHaveLength(50);
});

it('shows names and owners without characters that turn the text around them', async () => {
  server([collection('own', 'owner'), collection('a', 'reader'), collection('b', 'reader')]);
  vi.mocked(calendarCrypto.personalMetadata).mockResolvedValueOnce({ name: 'My\u200f plan', due: false, unfinished: false, version: 1 });
  vi.mocked(calendarCrypto.sharedMetadata).mockImplementation(async (s) => ({ writable: false, due: false, version: 1,
    ...((s as { ID: string }).ID === 'a' ? { name: 'Gar\u202eden\u2066', owner: 'ann\u200e@example.test' } : { name: '\u202e\u061c', owner: 'ann@example.test' }) }));
  expect((await load()).map((r) => [r.name, r.named, r.shared?.owner])).toEqual([['My plan', true, undefined], ['Garden', true, 'ann@example.test'], ['Shared calendar', undefined, 'ann@example.test']]);
});

it('accepts a new owner as a first contact, and writes nothing when that is refused', async () => {
  let user = 'usr_ann';
  const posts = server([], async () => Response.json({ user_id: user }));
  const steps = [{ path: '/api/e2ee/v1/accounts/me/chains/pins', body: '{}', proof: 'p' }];
  const confirmRequest = vi.fn(async (_request: object): Promise<object> => ({ steps, safetyNumber: '1 2' }));
  const session = { identity: { email: 'Me@example.test' }, lifetime: new AbortController(), guard: async () => {}, confirmRequest } as unknown as CalendarSession;
  const first = { address: 'ann@example.test', shared: 'cal a' };
  await confirmMember(session, 'usr_ann', 'ab', first);
  // The calendar's records are read again now, for Wasm to check their grant once more.
  expect(confirmRequest.mock.calls[0][0]).toMatchObject({ Account: 'usr_ann', Head: 'ab', Shared: { ID: 'cal a', Chain: ['AQ=='], Grants: ['AQ=='] } });
  expect(posts).toContain('/api/e2ee/v1/calendars/cal%20a/chains/grant?limit=64&after=0');
  await confirmMember(session, 'usr_ann', 'ab');
  expect(confirmRequest.mock.calls[1][0]).not.toHaveProperty('Shared');
  expect(posts.filter((p) => p.includes('/lookup'))).toEqual(['/api/e2ee/v1/accounts/lookup?email=ann%40example.test']);
  const written = () => posts.filter((p) => p === steps[0].path).length;
  expect(written()).toBe(2);
  confirmRequest.mockResolvedValueOnce({ mismatch: true });
  await expect(confirmMember(session, 'usr_ann', 'ab', first)).rejects.toThrow(/already uses that address/);
  confirmRequest.mockResolvedValueOnce({ full: true });
  await expect(confirmMember(session, 'usr_ann', 'ab', first)).rejects.toThrow(/up to 50 people/);
  confirmRequest.mockRejectedValueOnce(new Error('Calendar operation failed'));
  await expect(confirmMember(session, 'usr_ann', 'ab', first)).rejects.toThrow(/no longer their current one/);
  // The address must still be theirs when the person confirms, for a changed key's new one too.
  user = 'usr_boss';
  const signed = confirmRequest.mock.calls.length;
  await expect(confirmMember(session, 'usr_ann', 'ab', first)).rejects.toThrow(/could not confirm that this address is theirs/);
  await expect(confirmMember(session, 'usr_ann', 'ab', { address: 'boss@example.test' })).rejects.toThrow(/could not confirm that this address is theirs/);
  expect(confirmRequest).toHaveBeenCalledTimes(signed);
  expect(written()).toBe(2);
  // Nor is anything accepted once the user's own address isn't the one their keys name. A key change is.
  const later = server([], undefined, 'mine@example.test');
  await expect(confirmMember(session, 'usr_ann', 'ab', first)).rejects.toThrow(/^Your address changed .* Nothing was changed\.$/);
  expect(confirmRequest).toHaveBeenCalledTimes(signed);
  await confirmMember(session, 'usr_ann', 'ab', { address: 'ann@example.test' });
  expect(later.filter((p) => p === steps[0].path)).toHaveLength(1);
});

it('a new event goes to an own calendar, and to nobody else\'s unless the user picks it', () => {
  const info = (id: string, shared_by?: string): CalendarInfo => ({ id, name: id, color: '', description: '', kind: 'personal', role: 'editor', components: ['VEVENT'], shared_by });
  const own = info('own'), second = info('second'), theirs = info('theirs', 'ann@example.test');
  expect(defaultTarget([own, second, theirs], new Set(['own']))).toBe('second');
  expect(defaultTarget([own, theirs], new Set(['own']))).toBe('own');
  expect(defaultTarget([theirs], new Set())).toBe('');
});
