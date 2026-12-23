import { afterEach, expect, it, vi } from 'vitest';
import { confirmMember, personalCalendars } from './calendarAccount';
import { defaultTarget, targetName, type CalendarInfo } from './calendarApi';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({
  calendarCrypto: { grantTargets: vi.fn(async () => []), loadPins: vi.fn(async () => true), personalMetadata: vi.fn(async () => 'Mine'), sharedMetadata: vi.fn(),
    chainOwner: vi.fn(async () => 'usr_ann'), contactStatus: vi.fn(async () => []), newOwners: vi.fn(async () => []) },
  wipeCalendarAccount: vi.fn(),
}));
afterEach(() => { vi.clearAllMocks(); vi.unstubAllGlobals(); });

const collection = (id: string, role: string, extra = {}) => ({ id, role, kind: 'personal', components: ['VEVENT'], sealed_metadata: 'AQ==', ...extra });
function server(calendars: object[], lookup = async () => Response.json({ user_id: 'usr_ann' })) {
  const paths: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    paths.push(path);
    if (path === '/api/e2ee/v1/calendars') return Response.json({ calendars });
    if (path.startsWith('/api/e2ee/v1/accounts/lookup?')) return lookup();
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
  vi.mocked(calendarCrypto.sharedMetadata).mockImplementation(async (s) => ({ name: 'Garden', owner: 'ann@example.test', writable: (s as { ID: string }).ID === 'edit' }));
  const rows = await load();
  expect(rows.map((r) => [r.id, r.name, r.readOnly, r.shared])).toEqual([
    ['own', 'Mine', false, undefined], ['edit', 'Garden', false, { owner: 'ann@example.test' }], ['read', 'Garden', true, { owner: 'ann@example.test' }]]);
  const snapshot = vi.mocked(calendarCrypto.sharedMetadata).mock.calls[0][0] as { WrapRecord: string; Contacts: object };
  expect(snapshot.WrapRecord).toBe('Ag=='); // the newest key this account still holds
  expect(Object.keys(snapshot.Contacts)).toEqual(['usr_ann']);
  expect(paths.filter((p) => p.startsWith('/api/e2ee/v1/accounts/usr_ann/chains/bundle'))).toHaveLength(1);
  expect(vi.mocked(calendarCrypto.loadPins)).toHaveBeenCalledOnce();
});

it('the owner\'s signature decides the right to write, not the role the server lists', async () => {
  server([collection('a', 'editor')]);
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: false });
  expect((await load())[0].readOnly).toBe(true);
  vi.mocked(calendarCrypto.sharedMetadata).mockResolvedValue({ name: 'Garden', owner: 'ann@example.test', writable: true });
  server([collection('a', 'editor', { rotate_required: true })]);
  expect((await load())[0].readOnly).toBe(true);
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
  vi.mocked(calendarCrypto.newOwners).mockResolvedValueOnce([ann]);
  expect((await load())[0]).toMatchObject({ unreadable: true, readOnly: true, shared: { owner: 'ann@example.test' }, newOwner: ann, changedMembers: [] });
  vi.mocked(calendarCrypto.contactStatus).mockResolvedValueOnce([ann]);
  const [changed] = await load();
  expect(changed).toMatchObject({ unreadable: true, shared: { owner: 'ann@example.test' }, changedMembers: [ann] });
  expect(changed.newOwner).toBeUndefined();
});

it('offers a new owner only under an address the server knows them by', async () => {
  const ann = { account: 'usr_ann', email: 'boss+1@example.test', safetyNumber: '1 2', head: 'ab' };
  vi.mocked(calendarCrypto.sharedMetadata).mockRejectedValue(new Error('Calendar operation failed'));
  vi.mocked(calendarCrypto.newOwners).mockResolvedValue([ann]);
  const two = [collection('a', 'reader'), collection('b', 'reader')];
  const paths = server(two);
  expect((await load()).map((r) => r.newOwner)).toEqual([ann, ann]);
  expect(paths.filter((p) => p.includes('/lookup'))).toEqual(['/api/e2ee/v1/accounts/lookup?email=boss%2B1%40example.test']);
  for (const lookup of [async () => Response.json({ user_id: 'usr_boss' }), async () => new Response(null, { status: 404 }), async () => new Response(null, { status: 503 })]) {
    server(two, lookup);
    for (const r of await load()) expect(r).toMatchObject({ unreadable: true, shared: { owner: '' } });
    expect((await load()).some((r) => r.newOwner)).toBe(false);
  }
  vi.mocked(calendarCrypto.newOwners).mockResolvedValue([]);
});

it('a malformed shared calendar never keeps the user\'s own from opening', async () => {
  server([collection('bad', 'reader', { sealed_metadata: '' }), collection('own', 'owner')]);
  expect((await load()).map((r) => [r.id, r.unreadable === true])).toEqual([['bad', true], ['own', false]]);
});

it('accepts a new owner as a first contact, and writes nothing when that is refused', async () => {
  const posts = server([]);
  const steps = [{ path: '/api/e2ee/v1/accounts/me/chains/pins', body: '{}', proof: 'p' }];
  const confirmRequest = vi.fn(async (_request: object): Promise<object> => ({ steps, safetyNumber: '1 2' }));
  const session = { lifetime: new AbortController(), guard: async () => {}, confirmRequest } as unknown as CalendarSession;
  await confirmMember(session, 'usr_ann', 'ab', true);
  expect(confirmRequest.mock.calls[0][0]).toMatchObject({ Account: 'usr_ann', Head: 'ab', New: true });
  await confirmMember(session, 'usr_ann', 'ab');
  expect(confirmRequest.mock.calls[1][0]).not.toHaveProperty('New');
  const written = () => posts.filter((p) => p === steps[0].path).length;
  expect(written()).toBe(2);
  confirmRequest.mockResolvedValueOnce({ mismatch: true });
  await expect(confirmMember(session, 'usr_ann', 'ab', true)).rejects.toThrow(/already uses that address/);
  confirmRequest.mockResolvedValueOnce({ full: true });
  await expect(confirmMember(session, 'usr_ann', 'ab', true)).rejects.toThrow(/up to 50 people/);
  confirmRequest.mockRejectedValueOnce(new Error('Calendar operation failed'));
  await expect(confirmMember(session, 'usr_ann', 'ab', true)).rejects.toThrow(/no longer their current one/);
  expect(written()).toBe(2);
});

it('a new event goes to an own calendar unless the user picks a shared one', () => {
  const info = (id: string, shared_by?: string): CalendarInfo => ({ id, name: id, color: '', description: '', kind: 'personal', role: 'editor', components: ['VEVENT'], shared_by });
  const own = info('own'), second = info('second'), theirs = info('theirs', 'ann@example.test');
  expect(defaultTarget([own, second, theirs], new Set(['own'])).id).toBe('second');
  expect(defaultTarget([own, theirs], new Set(['own'])).id).toBe('own');
  expect(defaultTarget([theirs], new Set()).id).toBe('theirs');
  expect([targetName(own), targetName(theirs)]).toEqual(['own', 'theirs (shared by ann@example.test)']);
});
