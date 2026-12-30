import { afterEach, expect, it, vi } from 'vitest';
import { savePersonalItem } from './personalItems';
import type { CalendarSession } from './calendarSession';
import type { PersonalCalendar } from './calendarAccount';
import { calendarCrypto } from './calendarWasm';

vi.mock('./calendarWasm', () => ({ calendarCrypto: { writePersonalItem: vi.fn(), readPersonalItem: vi.fn() } }));
const calendar: PersonalCalendar = { id: 'personal', name: 'Calendar', components: ['VEVENT'], readOnly: false,
  snapshot: { ID: 'personal', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } };
const draft = { title: 'Private title', notes: '', start: '', end: '' };
afterEach(() => { vi.resetAllMocks(); vi.unstubAllGlobals(); });

// Each write carries a device proof for its method and decoded path; making one checks the session.
const signing = (guard: (force?: boolean) => Promise<void>) => ({ guard,
  writeProof: vi.fn(async (method: string, path: string) => { await guard(true); return 'proof ' + method + ' ' + path; }) }) as unknown as CalendarSession;

it('stops before upload when the session changes during sealing', async () => {
  const guard = vi.fn().mockResolvedValueOnce(undefined).mockRejectedValueOnce(new Error('Calendar locked.'));
  const session = signing(guard);
  const fetch = vi.fn();
  vi.stubGlobal('fetch', fetch);
  vi.mocked(calendarCrypto.writePersonalItem).mockResolvedValue({ skeleton: 'skeleton', sealed: new Uint8Array([1]) });
  await expect(savePersonalItem(calendar, session, new AbortController().signal, 'VEVENT', 'id-1', draft)).rejects.toThrow('locked');
  expect(calendarCrypto.writePersonalItem).toHaveBeenCalledOnce();
  expect(fetch).not.toHaveBeenCalled();
});

it('retries a lost create response with the same target and create-only precondition', async () => {
  const session = signing(vi.fn().mockResolvedValue(undefined));
  vi.mocked(calendarCrypto.writePersonalItem).mockResolvedValue({ skeleton: 'skeleton', sealed: new Uint8Array([1]) });
  const fetch = vi.fn().mockRejectedValueOnce(new TypeError('connection lost')).mockResolvedValueOnce(new Response(null, { status: 412 }));
  vi.stubGlobal('fetch', fetch);
  const save = () => savePersonalItem(calendar, session, new AbortController().signal, 'VEVENT', 'id-1', draft);
  await expect(save()).rejects.toThrow();
  await expect(save()).rejects.toThrow('changed');
  for (const [path, init] of fetch.mock.calls) {
    expect(path).toBe('/api/e2ee/v1/calendars/personal/objects/id-1.ics');
    expect(init.headers.get('If-None-Match')).toBe('*');
    expect(init.body).not.toContain(draft.title);
    expect(session.writeProof).toHaveBeenCalledWith('PUT', path, { body: init.body, ifNoneMatch: '*' });
  }
});

it('counts a field as the edit patch stores it', async () => {
  const { patchBytes } = await import('./personalItems');
  expect(patchBytes('abc')).toBe(3);
  expect(patchBytes('日')).toBe(3);
  expect(patchBytes(',;\\\n')).toBe(8);
  expect(patchBytes(','.repeat(1024))).toBe(2048);
  expect(patchBytes(','.repeat(1025))).toBeGreaterThan(2048);
});

it('updates and deletes only the object as it was read', async () => {
  const { putPersonalObject, deletePersonalObject, ItemConflict, ItemWriteFailed } = await import('./personalItems');
  const session = signing(vi.fn().mockResolvedValue(undefined));
  const fetch = vi.fn().mockResolvedValue(new Response('{}', { status: 200 }));
  vi.stubGlobal('fetch', fetch);
  const prior = { name: 'a b.ics', etag: '"e1"', partsVersion: 3, title: '', notes: '', date: '',
    wire: { uid: 'a', component: 'VEVENT' as const, skeleton: '', sealed: '' } };
  const signal = new AbortController().signal;
  await putPersonalObject(calendar, session, signal, prior.name, { skeleton: 'S', sealed: new Uint8Array([1, 2]) }, prior);
  await deletePersonalObject(calendar, session, signal, prior);
  const [[putPath, put], [delPath, del]] = fetch.mock.calls;
  expect([putPath, put.method, put.headers.get('If-Match'), put.headers.get('If-None-Match')])
    .toEqual(['/api/e2ee/v1/calendars/personal/objects/a%20b.ics', 'PUT', '"e1"', null]);
  expect(JSON.parse(put.body)).toEqual({ skeleton: 'S', sealed: 'AQI=', expect_parts_version: 3 });
  expect([delPath, del.method, del.headers.get('If-Match')])
    .toEqual(['/api/e2ee/v1/calendars/personal/objects/a%20b.ics?expect_parts_version=3', 'DELETE', '"e1"']);
  // Each proof covers the rest of the request exactly as it is sent.
  expect(vi.mocked(session.writeProof).mock.calls.map((c) => c[2])).toEqual([
    { body: put.body, ifMatch: '"e1"' }, { query: 'expect_parts_version=3', ifMatch: '"e1"' }]);
  // The proofs sign the decoded path the server verifies, one per method.
  expect([put.headers.get('X-Ky-Device-Proof'), del.headers.get('X-Ky-Device-Proof')])
    .toEqual(['proof PUT /api/e2ee/v1/calendars/personal/objects/a b.ics', 'proof DELETE /api/e2ee/v1/calendars/personal/objects/a b.ics']);
  fetch.mockResolvedValue(new Response('{}', { status: 412 }));
  await expect(deletePersonalObject(calendar, session, signal, prior)).rejects.toBeInstanceOf(ItemConflict);
  // A 409 is some other refusal, never "it changed" or "it exists".
  const rotate = () => new Response(JSON.stringify({ error: 'Calendar key rotation required', code: 'rotate_required' }), { status: 409 });
  fetch.mockResolvedValueOnce(rotate()).mockResolvedValueOnce(rotate());
  await expect(deletePersonalObject(calendar, session, signal, prior)).rejects.toMatchObject({ status: 409, code: 'rotate_required', message: expect.stringContaining('key changed') });
  const created = putPersonalObject(calendar, session, signal, 'n.ics', { skeleton: 'S', sealed: new Uint8Array([1]) });
  await expect(created).rejects.toBeInstanceOf(ItemWriteFailed);
  await expect(created).rejects.toMatchObject({ status: 409, code: 'rotate_required' });
  await expect(deletePersonalObject({ ...calendar, readOnly: true }, session, signal, prior)).rejects.toThrow('read-only');
  await expect(deletePersonalObject(calendar, session, signal, { ...prior, unreadable: true })).rejects.toThrow('read-only');
  expect(fetch).toHaveBeenCalledTimes(5);
});

it('hands the served worker keys to the browser, and marks a feed only in a subscribed collection', async () => {
  const { syncPersonalItems } = await import('./personalItems');
  const session = { guard: vi.fn().mockResolvedValue(undefined) } as unknown as CalendarSession;
  const obj = { name: 'o.ics', uid: 'u', component: 'VEVENT', etag: '"e"', parts_version: 1, skeleton: 'S', sealed: 'AQ==',
    worker_keys: [{ id: 'ab', key_version: 1, wrapped: 'Ag==' }] };
  const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
  const fetch = vi.fn(async (path: string) => path.includes('/changes') ? json({ changes: [], sync_token: 'urn:kycalendar:sync:e1:personal:0', has_more: false })
    : path.includes('/objects?') ? json({ names: ['o.ics'], has_more: false }) : json(obj));
  vi.stubGlobal('fetch', fetch);
  vi.mocked(calendarCrypto.readPersonalItem).mockResolvedValue({ title: 'x', notes: '', date: '' });
  await syncPersonalItems(calendar, session, new AbortController().signal);
  await syncPersonalItems({ ...calendar, readOnly: true, subscribed: true }, session, new AbortController().signal);
  const wires = vi.mocked(calendarCrypto.readPersonalItem).mock.calls.map((c) => c[1]);
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  expect(wires[0]).toEqual({ uid: 'u', component: 'VEVENT', skeleton: 'S', sealed: 'AQ==', worker_keys: obj.worker_keys, zone });
  expect(wires[1]).toEqual({ uid: 'u', component: 'VEVENT', skeleton: 'S', sealed: 'AQ==', feed: true, worker_keys: obj.worker_keys, zone });
});

it('says which error refused a write', async () => {
  const { putPersonalObject, ItemWriteFailed } = await import('./personalItems');
  const session = signing(vi.fn().mockResolvedValue(undefined));
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 507 })));
  const put = putPersonalObject(calendar, session, new AbortController().signal, 'a.ics', { skeleton: 'S', sealed: new Uint8Array([1]) });
  await expect(put).rejects.toBeInstanceOf(ItemWriteFailed);
  await expect(put).rejects.toMatchObject({ status: 507 });
});
