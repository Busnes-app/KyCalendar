import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { secureFetch } from './api';
import { confirmMember, guestContacts, postSteps, type PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import type { EventBody, EventInfo } from './calendarApi';
import type { SealedInvite } from './calendarWasm';
import { guestsData, GuestsRefused, type InboxItem } from './guestsData';
import type { PersonalItem } from './personalItems';

vi.mock('./api', () => ({ secureFetch: vi.fn() }));
vi.mock('./calendarAccount', () => ({ confirmMember: vi.fn(), postSteps: vi.fn(), readPins: vi.fn(async () => ['pins']),
  guestContacts: vi.fn(async (about: string[]) => ({ ids: new Map(about.map((a) => a.toLowerCase()).map((a) => [a, 'usr_' + a.split('@')[0]])), absent: [], contacts: { served: about } })) }));

const mine: PersonalCalendar = { id: 'cal/1', name: 'Mine', components: ['VEVENT'], readOnly: false,
  snapshot: { ID: 'cal/1', Chain: [], WrapRecord: '', WrappedSeed: '', Metadata: '', Grants: [], Contacts: {} } };
const invite = (extra: Partial<SealedInvite> = {}): SealedInvite => ({ organizer: 'me@x.test', mine: true, ended: false, mark: false, answer: '',
  guests: [{ address: 'bob@x.test', message_id: 'm1' }, { address: 'cleo@x.test', message_id: 'm2', delivered: true }], ...extra });
const stored = (meeting: SealedInvite, uid = 'u1'): PersonalItem => ({ name: uid + '.ics', etag: '"4"', partsVersion: 7, title: 'Lunch', notes: '', date: '', meeting,
  wire: { uid, component: 'VEVENT', skeleton: 'S', sealed: 'AA==' } });
const event = (item: PersonalItem) => ({ calendar_id: 'cal/1', uid: item.wire.uid, etag: item.etag, title: item.title, invite: item.meeting,
  start: '2099-01-01T10:00:00Z', end: '2099-01-01T11:00:00Z' }) as EventInfo;
const body = { title: 'Lunch' } as EventBody;
const message = (id: string, method = 'REQUEST', uid = 'u9'): InboxItem => ({ id, method, uid, envelope_record: '',
  skeleton: `BEGIN:VCALENDAR\r\nORGANIZER;CN="A: B":mailto:an\r\n na@x.test\r\nATTENDEE:mailto:bob@x.test\r\nEND:VCALENDAR` });

type Call = { path: string; method: string; body?: string; headers: Record<string, string> };
let calls: Call[], items: PersonalItem[], inbox: InboxItem[], answers: (Response | Error)[];
let lifetime: AbortController, request: ReturnType<typeof vi.fn>;
const puts = () => calls.filter((c) => c.method === 'PUT');
const changed = vi.fn();

function start() {
  const session = { lifetime, guard: vi.fn(async () => {}), writeProof: vi.fn(async (_m: string, path: string) => 'proof ' + path), guestRequest: request } as unknown as CalendarSession;
  return guestsData(session, {
    own: () => [mine], sync: async () => ({ token: '', items: new Map(items.map((i) => [i.name, i])) }),
    item: async (ev) => ({ c: mine, item: items.find((i) => i.wire.uid === ev.uid)! }),
    fields: (b) => ({ fields: b.title }), view: (_c, item) => event(item as PersonalItem), conflict: () => new Error('changed meanwhile'), changed,
  }, 0);
}

beforeEach(() => {
  calls = []; items = []; inbox = []; answers = [];
  lifetime = new AbortController();
  request = vi.fn(async (): Promise<object> => ({ body: '{"the":"bytes"}', steps: [] }));
  vi.mocked(secureFetch).mockImplementation(async (path, init = {}) => {
    calls.push({ path: String(path), method: init.method ?? 'GET', body: init.body as string, headers: init.headers as Record<string, string> });
    if (String(path).endsWith('/states')) return Response.json({ states: [{ message_id: 'm1', state: 'expired', reason: 'expired' }, { message_id: 'not asked for', state: 'delivered' }] });
    if (String(path).endsWith('/inbox')) return Response.json({ items: inbox });
    if (init.method === 'DELETE') return new Response(null, { status: 204 });
    const next = answers.shift() ?? Response.json({});
    if (next instanceof Error) throw next;
    return next;
  });
});
afterEach(() => { lifetime.abort(); vi.clearAllMocks(); });

it('sends a new event and its messages in one signed request, first-use pins before it', async () => {
  request.mockResolvedValue({ body: 'BYTES', steps: [{ path: '/pins' }], notSetUp: ['cleo@x.test'] });
  expect(await start().save(undefined, 'cal/1', { body, guests: ['bob@x.test', 'cleo@x.test'], notTold: ['bob@x.test'] })).toEqual(['cleo@x.test']);
  const [op, , item, asked] = request.mock.calls[0];
  expect(op).toBe('saveGuests');
  expect(asked).toEqual({ Guests: ['bob@x.test', 'cleo@x.test'], Fields: { fields: 'Lunch' }, NotTold: ['bob@x.test'], Pins: ['pins'], Contacts: { served: ['bob@x.test', 'cleo@x.test'] } });
  expect(vi.mocked(postSteps).mock.calls[0][1]).toEqual([{ path: '/pins' }]);
  expect(puts()).toEqual([{ path: `/api/e2ee/v1/calendars/cal%2F1/objects/${item.uid}.ics/guests`, method: 'PUT', body: 'BYTES',
    headers: { 'Content-Type': 'application/json', 'If-None-Match': '*', 'X-Ky-Device-Proof': `proof /api/e2ee/v1/calendars/cal/1/objects/${item.uid}.ics/guests` } }]);
});

it('takes what became of earlier messages into a change, and names the version it was made from', async () => {
  items = [stored(invite())];
  await start().save(event(items[0]), 'cal/1', { cancel: true, guests: [], notTold: [] });
  expect(calls[0]).toMatchObject({ path: '/api/e2ee/v1/outbox/states', body: '{"message_ids":["m1"]}' }); // m2 arrived long ago
  expect(request.mock.calls[0][3]).toMatchObject({ Cancel: true, Failed: ['m1'], Delivered: [], ExpectPartsVersion: 7 });
  expect(puts()[0].headers['If-Match']).toBe('"4"');
});

it('repeats a request whose answer was lost byte for byte, also when the user tries again', async () => {
  let n = 0;
  request.mockImplementation(async () => ({ body: 'BYTES ' + ++n }));
  answers = [new TypeError('gone'), new Response(null, { status: 502 }), new Response(null, { status: 503 })];
  const data = start(), change = { body, guests: ['bob@x.test'], notTold: [] };
  await expect(data.save(undefined, 'cal/1', change)).rejects.toThrow('could not confirm');
  await data.save(undefined, 'cal/1', change);
  expect(puts().map((c) => c.body)).toEqual(Array(4).fill('BYTES 1'));
  expect(new Set(puts().map((c) => c.path)).size).toBe(1); // no second event
  await data.save(undefined, 'cal/1', change); // that one was answered: this is another event
  expect(puts().at(-1)!.body).toBe('BYTES 2');
});

it('sends nothing when the browser refuses somebody, and says who', async () => {
  request.mockResolvedValue({ refused: [{ email: 'bob@x.test', account: 'usr_bob', trust: 'changed' }] });
  const failed = await start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] }).catch((e: unknown) => e);
  expect(failed).toBeInstanceOf(GuestsRefused);
  expect((failed as GuestsRefused).people[0].email).toBe('bob@x.test');
  expect(puts()).toEqual([]);
  expect(postSteps).not.toHaveBeenCalled();
});

it.each([
  [new Response(null, { status: 412 }), 'changed meanwhile'],
  [Response.json({ code: 'uid_conflict' }, { status: 409 }), 'changed meanwhile'],
  [Response.json({ code: 'invitations_unavailable', error: 'server words' }, { status: 403 }), "isn't available yet"],
  [Response.json({ code: 'guest_outside', guests: ['eve@other.test', 'max@other.test'] }, { status: 422 }), 'nobody was told. Not in it: eve@other.test, max@other.test.'],
  [Response.json({ code: 'rate_limited', error: 'Wait 5 minutes' }, { status: 429 }), 'Wait 5 minutes'],
  [new Response('<html>', { status: 507 }), 'could not confirm'],
])('says what a refusal means and does not repeat it (%#)', async (answer, words) => {
  answers = [answer];
  await expect(start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] })).rejects.toThrow(words);
  expect(puts()).toHaveLength(1);
});

it('names a guest who has left when the server refuses the message to them, and then goes on without it', async () => {
  answers = [Response.json({ code: 'unknown_recipient', guests: ['cleo@x.test'] }, { status: 422 })];
  const data = start();
  const change = { body, guests: ['bob@x.test', 'cleo@x.test'], notTold: [] as string[] };
  const failed = await data.save(undefined, 'cal/1', change).catch((e: unknown) => e);
  expect(failed).toBeInstanceOf(GuestsRefused);
  expect((failed as GuestsRefused).people).toEqual([{ email: 'cleo@x.test' }]);
  await data.save(undefined, 'cal/1', change); // an answer came, so this one is planned anew
  await data.save(undefined, 'cal/1', { ...change, notTold: ['cleo@x.test'] });
  expect(request).toHaveBeenCalledTimes(3);
  expect(puts()).toHaveLength(3);
});

it('files by itself what needs no decision and lists the rest', async () => {
  inbox = [message('known'), message('old'), message('new'), message('broken'), { ...message('mail'), mail_from: 'a@b.test' }];
  items = [stored(invite({ mine: false, organizer: 'Anna@x.test', signed_by: 'usr_anna', guests: [] }), 'u5'), // filed, not answered
    stored(invite({ mine: false, organizer: 'eve@x.test', signed_by: 'usr_other', guests: [] }), 'u6'),
    stored(invite({ mine: false, answer: 'ACCEPTED', guests: [] }), 'u7'), stored(invite({ mine: false, ended: true }), 'u8')];
  request.mockImplementation(async (op: string, _c: unknown, _i: unknown, asked: { Inbox?: InboxItem; Auto?: true; Contacts: { served: string[] } }) => {
    if (op === 'guestPeople') return { people: [{ account: 'usr_anna', email: 'anna@x.test', trust: 'verified' }, { account: 'usr_eve', email: 'eve@x.test', trust: 'verified' }] };
    expect(asked.Contacts.served).toEqual(['anna@x.test']); // the organizer, also over a folded line
    const id = asked.Inbox!.id;
    if (id === 'broken') throw new Error('Calendar operation failed');
    if (op === 'openInboxItem') return { kind: 'invitation', outcome: 'new', trust: 'new', organizer: 'anna@x.test' };
    expect(asked.Auto).toBe(true);
    return id === 'known' ? { body: 'FILED' } : id === 'old' ? { drop: true } : { ask: true };
  });
  const data = start(), seen = vi.fn();
  data.watch(seen);
  await data.refresh();
  expect(puts().map((c) => c.body)).toEqual(['FILED']);
  expect(calls.filter((c) => c.method === 'DELETE').map((c) => c.path)).toEqual(['/api/e2ee/v1/accounts/me/inbox/old']);
  expect(data.waiting().map((w) => [w.key, w.kind, w.trust, w.from?.account])).toEqual([
    ['inbox/new', 'invitation', 'new', undefined], ['inbox/broken', 'closed', undefined, undefined],
    // Whoever the directory names for an address counts as the sender only when they signed it.
    ['event/cal/1/u5.ics', 'invitation', 'verified', 'usr_anna'], ['event/cal/1/u6.ics', 'invitation', 'unconfirmed', undefined]]);
  expect(changed).toHaveBeenCalledOnce();
  await data.refresh();
  expect(seen).toHaveBeenCalledOnce(); // the same again is no news
});

it('files an unconfirmed invitation only as one, and never what changed since it was shown', async () => {
  inbox = [message('i1')];
  request.mockResolvedValue({ body: 'FILED' });
  const data = start();
  await data.decide({ key: 'inbox/i1', kind: 'invitation', message: inbox[0], trust: 'unconfirmed' }, { answer: 'ACCEPTED', quiet: true });
  expect(request.mock.calls[0][3]).toMatchObject({ Inbox: inbox[0], Answer: 'ACCEPTED', Quiet: true, Unconfirmed: true });
  request.mockResolvedValue({ ask: true });
  const sent = puts().length;
  await expect(data.decide({ key: 'inbox/i1', kind: 'invitation', message: inbox[0], trust: 'known' }, { answer: 'ACCEPTED' })).rejects.toThrow('This invitation changed');
  expect(request.mock.calls.at(-3)![3]).not.toHaveProperty('Unconfirmed');
  expect(puts()).toHaveLength(sent);
});

it('names somebody only when the directory gives them the address, and remembers a compared number', async () => {
  items = [stored(invite())];
  request.mockResolvedValue({ people: [{ account: 'usr_bob', email: 'Bob@x.test', head: 'h' }, { account: 'usr_mallory', email: 'cleo@x.test' }] });
  const data = start();
  const found = await data.people(event(items[0]));
  expect([...found.keys()]).toEqual(['bob@x.test']);
  await data.compared(found.get('bob@x.test')!);
  expect(vi.mocked(confirmMember).mock.calls[0].slice(1)).toEqual(['usr_bob', 'h', { address: 'Bob@x.test', compared: true }]);
  expect(vi.mocked(guestContacts).mock.calls[0][0]).toEqual(['bob@x.test', 'cleo@x.test']);
});
