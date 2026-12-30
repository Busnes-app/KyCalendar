import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ReloadRequired, secureFetch } from './api';
import { StepConflict, confirmMember, guestContacts, postSteps, readPins, type PersonalCalendar } from './calendarAccount';
import type { CalendarSession, SignedWrite } from './calendarSession';
import { browserZone, type EventBody, type EventInfo } from './calendarApi';
import type { SealedInvite } from './calendarWasm';
import { guestsData, GuestsRefused, MailUnseen, type InboxItem } from './guestsData';
import type { PersonalItem } from './personalItems';

vi.mock('./api', async (real) => ({ ...await real<typeof import('./api')>(), secureFetch: vi.fn() }));
vi.mock('./calendarAccount', () => ({ StepConflict: class extends Error {}, confirmMember: vi.fn(), postSteps: vi.fn(), readPins: vi.fn(async () => ['pins']),
  guestContacts: vi.fn(async (about: string[]) => ({ ids: new Map(about.map((a) => a.toLowerCase()).map((a) => [a, 'usr_' + a.split('@')[0]])), absent: [], contacts: { served: about } })) }));

const mine: PersonalCalendar = { id: 'cal/1', name: 'Mine', components: ['VEVENT'], readOnly: false,
  snapshot: { ID: 'cal/1', Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } };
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
let calls: Call[], items: PersonalItem[], mailed: InboxItem[], inbox: InboxItem[], answers: (Response | Error)[];
let lifetime: AbortController, request: ReturnType<typeof vi.fn>;
const puts = () => calls.filter((c) => c.method === 'PUT');
const changed = vi.fn(), readAgain = vi.fn();

const signed = vi.fn(async (_m: string, path: string, _sent: SignedWrite) => 'proof ' + path);
let own: PersonalCalendar[] = [], current = async (c: PersonalCalendar) => c, mailCell: string | undefined;
function start(view: (item: object, date?: string) => EventInfo = (item) => event(item as PersonalItem)) {
  const session = { lifetime, mailCell, guard: vi.fn(async () => {}), writeProof: signed, guestRequest: request } as unknown as CalendarSession;
  return guestsData(session, {
    own: () => own, current: (c) => current(c), sync: async () => ({ token: '', items: new Map(items.map((i) => [i.name, i])) }),
    item: async (ev) => ({ c: mine, item: items.find((i) => i.wire.uid === ev.uid)! }),
    fields: (b) => ({ fields: b.title }), view: (_c, item, date) => view(item, date), conflict: () => new Error('changed meanwhile'), readAgain, changed,
  }, 0);
}

beforeEach(() => {
  own = [mine]; current = async (c) => c; mailCell = undefined; calls = []; items = []; mailed = []; inbox = []; answers = [];
  lifetime = new AbortController();
  request = vi.fn(async (): Promise<object> => ({ body: '{"the":"bytes"}', steps: [] }));
  vi.mocked(secureFetch).mockImplementation(async (path, init = {}) => {
    calls.push({ path: String(path), method: init.method ?? 'GET', body: init.body as string, headers: init.headers as Record<string, string> });
    if (String(path).endsWith('/states')) return Response.json({ states: [{ message_id: 'm1', state: 'expired', reason: 'expired' }, { message_id: 'not asked for', state: 'delivered' }] });
    if (String(path).endsWith('/inbox') && mailed.length) return Response.json({ items: mailed, next: 'a time_id' });
    if (/\/inbox(\?after=a%20time_id)?$/.test(String(path))) return Response.json({ items: inbox });
    if (init.method === 'DELETE') return new Response(null, { status: 204 });
    const next = answers.shift() ?? Response.json({});
    if (next instanceof Error) throw next;
    return next;
  });
});
afterEach(() => { lifetime.abort(); vi.clearAllMocks(); });

it('makes a new event with guests in the calendar as it is once who has access to it changed', async () => {
  const snapshot = { ...mine.snapshot, WrapRecord: 'new key' };
  current = async (c) => ({ ...c, snapshot });
  await start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] });
  expect(JSON.stringify(request.mock.calls)).toContain('new key');
  // Not read again: nothing is sealed.
  request.mockClear();
  current = async () => { throw new Error('access changed'); };
  await expect(start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] })).rejects.toThrow('access changed');
  expect(request).not.toHaveBeenCalled();
});

it('sends a new event and its messages in one signed request, first-use pins before it', async () => {
  request.mockResolvedValue({ body: 'BYTES', steps: [{ path: '/pins' }], notSetUp: ['cleo@x.test'] });
  expect(await start().save(undefined, 'cal/1', { body, guests: ['bob@x.test', 'cleo@x.test'], notTold: ['bob@x.test'] })).toEqual(['cleo@x.test']);
  const [op, , item, asked] = request.mock.calls[0];
  expect(op).toBe('saveGuests');
  expect(asked).toEqual({ Guests: ['bob@x.test', 'cleo@x.test'], Fields: { fields: 'Lunch' }, NotTold: ['bob@x.test'], Pins: ['pins'], Contacts: { served: ['bob@x.test', 'cleo@x.test'] },
    Named: { 'bob@x.test': 'usr_bob', 'cleo@x.test': 'usr_cleo' } }); // whom the directory names, for the module to hold their own word against
  expect(vi.mocked(postSteps).mock.calls[0][1]).toEqual([{ path: '/pins' }]);
  expect(puts()).toEqual([{ path: `/api/e2ee/v1/calendars/cal%2F1/objects/${item.uid}.ics/guests`, method: 'PUT', body: 'BYTES',
    headers: { 'Content-Type': 'application/json', 'If-None-Match': '*', 'X-Ky-Device-Proof': `proof /api/e2ee/v1/calendars/cal/1/objects/${item.uid}.ics/guests` } }]);
  expect(signed.mock.lastCall?.[2]).toEqual({ body: 'BYTES', ifNoneMatch: '*' }); // the proof covers what is sent
});

it('takes what became of earlier messages into a change, and names the version it was made from', async () => {
  items = [stored(invite())];
  await start().save(event(items[0]), 'cal/1', { cancel: true, guests: [], notTold: [] });
  expect(calls[0]).toMatchObject({ path: '/api/e2ee/v1/outbox/states', body: '{"message_ids":["m1"]}' }); // m2 arrived long ago
  expect(request.mock.calls[0][3]).toMatchObject({ Cancel: true, Failed: ['m1'], Delivered: [], ExpectPartsVersion: 7 });
  expect(puts()[0].headers['If-Match']).toBe('"4"');
  expect(signed.mock.lastCall?.[2]).toEqual({ body: puts()[0].body, ifMatch: '"4"' });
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

const refusal = (status: number, code = '') => Response.json({ code, error: 'server words' }, { status });
const gone = () => [new TypeError('gone'), new Response(null, { status: 502 }), new Response(null, { status: 503 })];

it.each([
  ['too many requests', refusal(429, 'rate_limited')],
  ['no permission', refusal(403, 'verified_device_required')],
  ['signed out', refusal(401)],
  ['not found', refusal(404, 'not_found')],
  ['changed meanwhile', refusal(412, 'conflict')],
  ['the event is there', refusal(409, 'uid_conflict')],
])('keeps a request whose answer was lost when a later try is refused: %s', async (_why, refused) => {
  let n = 0;
  request.mockImplementation(async () => ({ body: 'BYTES ' + ++n }));
  answers = [...gone(), refused];
  const data = start(), change = { body, guests: ['bob@x.test'], notTold: [] };
  await expect(data.save(undefined, 'cal/1', change)).rejects.toThrow('could not confirm');
  await expect(data.save(undefined, 'cal/1', change)).rejects.toThrow();
  await data.save(undefined, 'cal/1', change);
  // The server knows the same request again and tells nobody twice (TestGuestsEventAndMessagesAreOneWrite).
  expect(puts().map((c) => c.body)).toEqual(Array(5).fill('BYTES 1'));
  expect(new Set(puts().map((c) => c.path)).size).toBe(1);
  await data.save(undefined, 'cal/1', change); // answered now: this is another event
  expect(puts().at(-1)!.body).toBe('BYTES 2');
});

it.each([
  ['no answer', () => new TypeError('gone')],
  ['a server error', () => new Response(null, { status: 502 })],
])('keeps it too when the refusal follows within one save: %s', async (_what, unclear) => {
  let n = 0;
  request.mockImplementation(async () => ({ body: 'BYTES ' + ++n }));
  answers = [unclear(), refusal(429, 'rate_limited')];
  const data = start(), change = { body, guests: ['bob@x.test'], notTold: [] };
  await expect(data.save(undefined, 'cal/1', change)).rejects.toThrow('server words');
  await data.save(undefined, 'cal/1', change);
  expect(puts().map((c) => c.body)).toEqual(Array(3).fill('BYTES 1'));
});

it.each([
  ['the bytes are refused', gone, refusal(422, 'plaintext_refused')],
  ['a guest has left', gone, Response.json({ code: 'unknown_recipient', guests: ['bob@x.test'] }, { status: 422 })],
  ['the calendar has a newer key', gone, refusal(409, 'rotate_required')],
  ['the storage is full', gone, refusal(507)],
  ['no try was unclear: too many requests', () => [], refusal(429, 'rate_limited')],
  ['no try was unclear: no permission', () => [], refusal(403, 'verified_device_required')],
  ['no try was unclear: changed meanwhile', () => [], refusal(412, 'conflict')],
])('makes a new request once it is certain that nothing was stored: %s', async (_why, before, refused) => {
  let n = 0;
  request.mockImplementation(async () => ({ body: 'BYTES ' + ++n }));
  answers = [...before(), refused];
  const data = start(), change = { body, guests: ['bob@x.test'], notTold: [] };
  if (before === gone) await expect(data.save(undefined, 'cal/1', change)).rejects.toThrow('could not confirm');
  await expect(data.save(undefined, 'cal/1', change)).rejects.toThrow();
  await data.save(undefined, 'cal/1', change);
  expect(puts().slice(0, -1).every((c) => c.body === 'BYTES 1')).toBe(true);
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
  [Response.json({ code: 'address_changed', error: 'server words' }, { status: 403 }), 'until support has helped you'],
  [Response.json({ code: 'guest_outside', guests: ['eve@other.test', 'max@other.test'] }, { status: 422 }), 'nobody was told. Not in it: eve@other.test, max@other.test.'],
  [Response.json({ code: 'rate_limited', error: 'Wait 5 minutes' }, { status: 429 }), 'Wait 5 minutes'],
  [new Response('<html>', { status: 507 }), 'could not confirm'],
])('says what a refusal means and does not repeat it (%#)', async (answer, words) => {
  answers = [answer];
  await expect(start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] })).rejects.toThrow(words);
  expect(puts()).toHaveLength(1);
});

it('asks for a reload at once when the page is from before an update', async () => {
  answers = [new ReloadRequired()];
  await expect(start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] })).rejects.toBeInstanceOf(ReloadRequired);
  expect(puts()).toHaveLength(1);
});

it('has the calendars read again when the calendar got a newer key meanwhile', async () => {
  answers = [Response.json({ code: 'rotate_required' }, { status: 409 })];
  await expect(start().save(undefined, 'cal/1', { body, guests: ['bob@x.test'], notTold: [] })).rejects.toThrow('encryption key changed');
  expect(puts()).toHaveLength(1);
  expect(readAgain).toHaveBeenCalledOnce();
});

it('lists no invitation to answer in a calendar that takes no change', async () => {
  items = [stored(invite({ mine: false, organizer: 'anna@x.test', signed_by: 'usr_anna', guests: [] }), 'u5')];
  request.mockResolvedValue({ people: [{ account: 'usr_anna', email: 'anna@x.test', trust: 'verified' }] });
  own = [{ ...mine, readOnly: true }];
  const data = start();
  await data.refresh();
  expect(data.waiting()).toEqual([]);
  own = [mine];
  await data.refresh();
  expect(data.waiting()).toHaveLength(1);
});

it('lists no invitation that holds text of others, and says why it takes no answer', async () => {
  items = [{ ...stored(invite({ mine: false, organizer: 'anna@x.test', signed_by: 'usr_anna', guests: [] }), 'u5'), origin: { booked: false, room: true, ended: false } }];
  request.mockResolvedValue({ people: [{ account: 'usr_anna', email: 'anna@x.test', trust: 'verified' }] });
  const data = start();
  await data.refresh();
  expect(data.waiting()).toEqual([]);
  request.mockResolvedValue({ problem: 'not_holders' });
  await expect(data.answer(event(items[0]), { answer: 'ACCEPTED' })).rejects.toThrow("can't be answered here");
  expect(puts()).toEqual([]);
});

it('names a guest who has left when the server refuses the message to them, and then goes on without it', async () => {
  answers = [Response.json({ code: 'unknown_recipient', guests: ['cleo@x.test'] }, { status: 422 })];
  const data = start();
  const change = { body, guests: ['bob@x.test', 'cleo@x.test'], notTold: [] as string[] };
  const failed = await data.save(undefined, 'cal/1', change).catch((e: unknown) => e);
  expect(failed).toBeInstanceOf(GuestsRefused);
  expect((failed as GuestsRefused).people).toEqual([{ email: 'cleo@x.test', gone: true }]);
  await data.save(undefined, 'cal/1', change); // an answer came, so this one is planned anew
  await data.save(undefined, 'cal/1', { ...change, notTold: ['cleo@x.test'] });
  expect(request).toHaveBeenCalledTimes(3);
  expect(puts()).toHaveLength(3);
});

it('reads past the mail that waits in front of a colleague\'s message', async () => {
  mailed = [{ ...message('mail'), mail_from: 'a@b.test' }];
  inbox = [message('off', 'CANCEL')];
  request.mockImplementation(async (op: string) => op === 'guestPeople' ? { people: [] } : { body: 'FILED' });
  const data = start();
  await data.refresh();
  expect(puts().map((c) => c.body)).toEqual(['FILED']);
  // Half an inbox is no inbox: the later page fails, and nothing is taken for gone.
  vi.mocked(secureFetch).mockImplementation(async (path) => String(path).endsWith('/inbox') ? Response.json({ items: [], next: 'x' }) : new Response(null, { status: 503 }));
  await expect(data.refresh()).rejects.toThrow('could not read your invitations');
  // A server that names the same place for ever isn't asked for ever.
  let asked = 0;
  vi.mocked(secureFetch).mockImplementation(async () => { asked++; return Response.json({ items: [], next: 'x' }); });
  await data.refresh();
  expect(asked).toBe(2);
});

it('changes, calls off and answers one date of a series by its key', async () => {
  const date = '20990108T100000Z';
  items = [stored(invite()), stored(invite({ mine: false, organizer: 'anna@x.test', signed_by: 'usr_anna', answer: 'ACCEPTED', guests: [] }), 'u2')];
  const data = start(), asked = () => request.mock.calls[request.mock.calls.length - 1][3];
  const guests = ['bob@x.test', 'cleo@x.test'];
  await data.save(event(items[0]), 'cal/1', { cancel: true, date, guests, notTold: [] });
  expect(asked()).toMatchObject({ Cancel: true, Date: date, Guests: guests });
  await data.save(event(items[0]), 'cal/1', { body: { ...body, scope: 'this', recurrence_id: date }, guests, notTold: [] });
  expect(asked()).toMatchObject({ Guests: guests, Edit: { fields: { fields: 'Lunch' }, scope: 'this', recurrence_id: date } });
  await data.answer(event(items[1]), { answer: 'DECLINED', date });
  expect(asked()).toMatchObject({ Answer: 'DECLINED', Date: date });
  expect(changed).toHaveBeenCalledOnce(); // the calendar behind the list of invitations shows it
});

it('lists each date of an answered series that was moved since, until it is over', async () => {
  const dates = [{ date: '20990108T100000Z', answer: '' }, { date: '20200108T100000Z', answer: '' }, { date: '20990115T100000Z', answer: 'DECLINED' }];
  items = [stored(invite({ mine: false, organizer: 'anna@x.test', signed_by: 'usr_anna', answer: 'ACCEPTED', guests: [], dates }))];
  request.mockResolvedValue({ people: [{ account: 'usr_anna', email: 'anna@x.test', trust: 'verified' }] });
  const data = start((_item, date) => ({ ...event(items[0]), recurrence_id: date, end: `${date?.slice(0, 4)}-01-08T11:00:00Z` }));
  await data.refresh();
  expect(data.waiting()).toMatchObject([{ key: 'event/cal/1/u1.ics/20990108T100000Z', kind: 'invitation', date: '20990108T100000Z', event: { recurrence_id: '20990108T100000Z' } }]);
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
  expect(calls.filter((c) => c.method === 'DELETE').map((c) => [c.path, c.headers?.['X-Ky-Device-Proof']]))
    .toEqual([['/api/e2ee/v1/accounts/me/inbox/old', 'proof /api/e2ee/v1/accounts/me/inbox/old']]);
  expect(data.waiting().map((w) => [w.key, w.kind, w.trust, w.from?.account])).toEqual([
    ['inbox/new', 'invitation', 'new', undefined], ['inbox/broken', 'closed', undefined, undefined],
    ['inbox/mail', 'closed', undefined, undefined], // later, once the settings name the Krotri Mail cell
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
  expect(request.mock.calls[0][2]).toMatchObject({ zone: browserZone() }); // times without a zone are read in it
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

it('plans once more when another page of the account wrote its pins first', async () => {
  let n = 0;
  request.mockImplementation(async () => ({ body: 'BYTES ' + ++n, steps: [{ path: '/pins' }] }));
  vi.mocked(postSteps).mockRejectedValueOnce(new StepConflict('stopped'));
  const change = { body, guests: ['bob@x.test'], notTold: [] };
  await start().save(undefined, 'cal/1', change);
  expect(puts().map((c) => c.body)).toEqual(['BYTES 2']);
  expect(readPins).toHaveBeenCalledTimes(2); // from the pins as they are now
  vi.mocked(postSteps).mockRejectedValueOnce(new StepConflict('stopped')).mockRejectedValueOnce(new StepConflict('stopped'));
  await expect(start().save(undefined, 'cal/1', change)).rejects.toThrow('stopped'); // and only once
  expect(puts()).toHaveLength(1);
});

it('asks who has an address once a minute, and anew after a refusal or for somebody unknown', async () => {
  const maps: unknown[] = [];
  vi.mocked(guestContacts).mockImplementation(async (about, _signal, found) => {
    maps.push(found!.ids);
    for (const a of about) found!.ids.set(a, Promise.resolve('usr'));
    return { ids: new Map(about.map((a) => [a, 'usr'])), absent: [], contacts: {} } as never;
  });
  const now = vi.spyOn(Date, 'now').mockReturnValue(1_000_000);
  const data = start(), change = { body, guests: ['bob@x.test'], notTold: [] };
  await data.known('bob@x.test', false);
  await data.save(undefined, 'cal/1', change);
  expect(maps[1]).toBe(maps[0]);
  request.mockResolvedValueOnce({ refused: [{ email: 'bob@x.test' }] });
  await expect(data.save(undefined, 'cal/1', change)).rejects.toBeInstanceOf(GuestsRefused);
  await data.known('bob@x.test', false);
  expect(maps[3]).not.toBe(maps[0]);
  now.mockReturnValue(1_060_001);
  await data.known('bob@x.test', false);
  expect(maps[4]).not.toBe(maps[3]);
  // Somebody who left within the minute: what was kept leads nowhere, and is asked once more.
  vi.mocked(guestContacts).mockClear().mockRejectedValueOnce(new Error('unavailable')).mockResolvedValueOnce({ ids: new Map(), absent: ['bob@x.test'], contacts: {} });
  request.mockResolvedValueOnce({ refused: [{ email: 'bob@x.test' }] });
  const left = await data.save(undefined, 'cal/1', change).catch((e: unknown) => e);
  now.mockRestore();
  expect((left as GuestsRefused).people).toEqual([{ email: 'bob@x.test', gone: true }]);
  const ids = new Map([['nobody@x.test', Promise.resolve(null)]]);
  vi.mocked(guestContacts).mockImplementationOnce(async (_about, _signal, found) => { found!.ids = ids; return { ids: new Map(), absent: ['nobody@x.test'], contacts: {} }; });
  expect(await data.known('nobody@x.test', false)).toBeUndefined();
  expect(ids.size).toBe(0);
});

describe('people outside', () => {
  const classes = (map: Record<string, string>) => vi.mocked(secureFetch).mockImplementation(async (path, init = {}) => {
    calls.push({ path: String(path), method: init.method ?? 'GET', body: init.body as string, headers: init.headers as Record<string, string> });
    if (!String(path).endsWith('/mail/recipients')) return Response.json({ states: [], items: [] });
    const { recipients } = JSON.parse(init.body as string) as { recipients: string[] };
    return Object.keys(map).length === 0 ? Response.json({ error: 'Later.' }, { status: 503 }) : Response.json({ recipients: recipients.map((address) => ({ address, class: map[address] })) });
  });
  const lookups = () => calls.filter((c) => c.path.endsWith('/mail/recipients')).map((c) => JSON.parse(c.body!).recipients);
  const absent = (...who: string[]) => vi.mocked(guestContacts).mockImplementation(async (about) => ({ ids: new Map(), absent: about.map((a) => a.toLowerCase()).filter((a) => who.includes(a)), contacts: {} }) as never);
  const pat = 'pat@y.test', preview = { address: pat, subject: 'Invitation: Lunch', text: 'Come.', event: 'h1' };

  it('says who can be invited, and asks about nobody while mail is off', async () => {
    classes({ [pat]: 'outside', 'kim@y.test': 'krotri_no_key' });
    absent(pat, 'kim@y.test');
    const data = start();
    expect(await data.known('Pat@Y.test', false)).toBeUndefined();
    expect(lookups()).toEqual([]);
    expect([await data.known('Pat@Y.test', true), await data.known('kim@y.test', true), await data.known('bob@x.test', true)]).toEqual(['outside', 'elsewhere', 'inside']);
    expect([data.reach(pat), data.reach('kim@y.test'), data.reach('BOB@x.test'), data.reach('new@x.test')]).toEqual(['outside', 'elsewhere', 'inside', undefined]);
  });

  it('shows the mail first and sends nothing, then sends what was approved', async () => {
    classes({ [pat]: 'outside' });
    absent(pat);
    const data = start(), change = { body, guests: ['bob@x.test', 'Pat@y.test'], notTold: [], mail: true };
    request.mockResolvedValueOnce({ mail: [preview] });
    const unseen = await data.save(undefined, 'cal/1', change).catch((e: unknown) => e);
    expect(unseen).toBeInstanceOf(MailUnseen);
    expect((unseen as MailUnseen).mails).toEqual([preview]);
    expect(puts()).toEqual([]);
    await data.save(undefined, 'cal/1', { ...change, approved: [preview] });
    expect(request.mock.calls.map((c) => [c[3].Outside, c[3].Approved])).toEqual([[[pat], undefined], [[pat], [preview]]]);
    expect(puts()).toHaveLength(1);
    expect(lookups()).toEqual([[pat]]); // asked once
  });

  it('stops for somebody on Krotri, unless they are left out', async () => {
    classes({ [pat]: 'krotri' });
    absent(pat);
    const data = start();
    const refused = await data.save(undefined, 'cal/1', { body, guests: [pat], notTold: [], mail: true }).catch((e: unknown) => e);
    expect((refused as GuestsRefused).people).toEqual([{ email: pat, elsewhere: true }]);
    expect(request).not.toHaveBeenCalled();
    await data.save(undefined, 'cal/1', { body, guests: [pat], notTold: [pat], mail: true });
    expect(request.mock.calls[0][3].Outside).toBeUndefined();
  });

  it('goes on telling by mail whoever was told by mail while nobody can be asked, and nobody else', async () => {
    classes({});
    absent(pat, 'new@y.test');
    items = [stored(invite({ guests: [{ address: pat, told: 'outside', message_id: 'm1', delivered: true }] }))];
    const data = start();
    await data.save(event(items[0]), 'cal/1', { cancel: true, guests: [], notTold: [], mail: true });
    await data.remind(event(items[0]), [pat]); // mail is off for new guests: a cancellation still goes the way they know
    expect(request.mock.calls.map((c) => c[3].Outside)).toEqual([[pat], [pat]]);
    await expect(data.save(event(items[0]), 'cal/1', { body, guests: [pat, 'new@y.test'], notTold: [], mail: true })).rejects.toThrow('Later.');
    expect(request).toHaveBeenCalledTimes(2);
  });

  const mail = (id: string, method = 'REQUEST', uid = 'u9'): InboxItem => ({ ...message(id, method, uid), mail_from: pat, proof: 'sender', message_id: 'k-' + id });

  it('opens what came by mail without asking the directory, and files nothing by itself', async () => {
    mailCell = 'eu';
    items = [stored(invite({ guests: [{ address: pat, told: 'outside', message_id: 'm1', delivered: true }] }))];
    inbox = [mail('moved', 'REPLY', 'u1'), mail('offered', 'REPLY', 'u1'), mail('lost', 'REPLY'), mail('new')];
    request.mockImplementation(async (op: string, _c: unknown, _i: unknown, { Inbox: m, Unconfirmed }: { Inbox: InboxItem; Unconfirmed?: true }) => {
      expect(Unconfirmed).toBeUndefined();
      if (op === 'fileInboxItem') return { ask: true };
      const by = { trust: 'mail', mailFrom: pat };
      return m.id === 'new' ? { ...by, kind: 'invitation', outcome: 'new', organizer: pat, answerable: true } : { ...by, kind: 'answer', outcome: m.id === 'lost' ? 'history' : 'offered', current: m.id === 'offered', guest: pat, answer: 'DECLINED' };
    });
    const data = start();
    await data.refresh();
    expect(puts()).toEqual([]);
    expect(data.waiting()).toMatchObject([
      { key: 'inbox/moved', kind: 'answer', outcome: 'offered', current: false },
      { key: 'inbox/offered', kind: 'answer', trust: 'mail', outcome: 'offered', mailFrom: pat, current: true, answer: 'DECLINED', event: { title: 'Lunch' } },
      { key: 'inbox/lost', outcome: 'history', missing: true }, { key: 'inbox/new', kind: 'invitation', answerable: true, missing: true }]);
    expect(data.waiting()[0].missing).toBeUndefined();
    expect(vi.mocked(guestContacts).mock.calls.every(([about]) => about.length === 0)).toBe(true);
    expect(lookups()).toEqual([]);
  });

  it('answers an invitation by mail by mail, and looks nobody up when nobody is told', async () => {
    classes({ [pat]: 'outside' });
    absent(pat);
    mailCell = 'eu';
    const m = mail('i1'), w = { key: 'inbox/i1', kind: 'invitation' as const, message: m, trust: 'mail' as const };
    const data = start();
    await data.decide(w, { answer: 'ACCEPTED' });
    expect(request.mock.calls[0]).toMatchObject(['fileInboxItem', {}, {}, { Answer: 'ACCEPTED', Unconfirmed: true, Outside: [pat] }]);
    request.mockClear(); vi.mocked(guestContacts).mockClear();
    await data.decide(w, { answer: 'DECLINED', quiet: true });
    await data.decide(w, {});
    expect(request.mock.calls.filter((c) => c[0] === 'fileInboxItem').map((c) => [c[3].Unconfirmed, c[3].Outside])).toEqual([[true, undefined], [true, undefined]]);
    expect(vi.mocked(guestContacts).mock.calls.every(([about]) => about.length === 0)).toBe(true);
  });

  it('answers a filed one by mail too, but never somebody who was a colleague', async () => {
    classes({ [pat]: 'outside', 'left@x.test': 'outside' });
    absent(pat, 'left@x.test');
    items = [stored(invite({ mine: false, organizer: pat, by_mail: true, answerable: true, guests: [] })), stored(invite({ mine: false, organizer: 'left@x.test', guests: [] }), 'u2')];
    const data = start();
    await data.answer(event(items[0]), { answer: 'TENTATIVE' });
    await data.answer(event(items[1]), { answer: 'TENTATIVE' });
    expect(request.mock.calls.filter((c) => c[0] === 'answerGuests').map((c) => c[3].Outside)).toEqual([[pat], undefined]);
  });

  it('files signed mail that needs no decision, and tells nobody that a mark was taken back', async () => {
    mailCell = 'eu';
    items = [stored(invite({ mine: false, organizer: pat, by_mail: true, answerable: true, guests: [], undo_dates: ['20990101T100000Z'] }))];
    const signed = { key_version: 1, arrived_at: 1766600000, signature: 'c2ln' };
    inbox = [{ ...mail('gone', 'CANCEL', 'u1'), signed }];
    const data = start();
    await data.refresh();
    expect(request.mock.calls[0]).toMatchObject(['fileInboxItem', {}, {}, { Inbox: { id: 'gone', signed }, Auto: true }]);
    expect(puts()).toHaveLength(1);
    request.mockClear();
    await data.answer(event(items[0]), { undo: true, quiet: true, date: '20990101T100000Z' });
    const asked = request.mock.calls.find((c) => c[0] === 'answerGuests')![3];
    expect(asked).toMatchObject({ Undo: true, Quiet: true, Date: '20990101T100000Z' });
    expect(asked.Outside).toBeUndefined();
    expect(vi.mocked(guestContacts).mock.calls.every(([about]) => about.length === 0)).toBe(true);
  });

  it('asks for no answer to a cancelled date', async () => {
    const date = '20990101T100000Z';
    items = [stored(invite({ mine: false, organizer: pat, by_mail: true, answerable: true, answer: 'ACCEPTED', guests: [], dates: [{ date, answer: 'NEEDS-ACTION' }] }))];
    request.mockResolvedValue({ people: [] });
    for (const cancelled of [false, true]) {
      const data = start((item) => ({ ...event(item as PersonalItem), cancelled }));
      await data.refresh();
      expect(data.waiting().map((w) => w.date)).toEqual(cancelled ? [] : [date]);
    }
  });

  it('lists a filed one until it is answered, unless it can\'t be answered from here', async () => {
    items = [stored(invite({ mine: false, organizer: pat, by_mail: true, answerable: true, guests: [] })), stored(invite({ mine: false, organizer: pat, by_mail: true, answerable: false, guests: [] }), 'u2')];
    request.mockResolvedValue({ people: [] });
    const data = start();
    await data.refresh();
    expect(data.waiting().map((w) => [w.key, w.trust, w.answerable])).toEqual([['event/cal/1/u1.ics', 'mail', true]]);
  });

  it('sets an answer as the organizer heard it, and counts what mail couldn\'t hand over', async () => {
    items = [stored(invite({ guests: [{ address: pat, told: 'outside', message_id: 'm1', delivered: true }] }))];
    await start().setAnswer(event(items[0]), pat, 'ACCEPTED');
    expect(request.mock.calls[0]).toMatchObject(['setGuestAnswer', {}, {}, { To: [pat], Answer: 'ACCEPTED' }]);
    expect(puts()).toHaveLength(1);
    expect(await start().missed()).toBe(0);
    mailCell = 'eu';
    answers = [Response.json({ missed: 2 }), new Response(null, { status: 429 })];
    expect([await start().missed(), await start().missed()]).toEqual([2, 0]);
  });
});

it('lists an invitation until its day is over here, a series until its last date is, and says when the organizer has left', async () => {
  const invited = (uid: string, extra: object) => Object.assign(stored(invite({ mine: false, organizer: 'gone@x.test', signed_by: 'usr_gone', guests: [] }), uid), extra);
  items = [invited('today', { end: '2026-12-26' }), invited('yesterday', { end: '2026-12-25' }), invited('endless', { end: '2025-01-02', freq: 'daily' }),
    invited('lasting', { end: '2025-01-02', freq: 'custom', last_end: '2026-12-26' }), invited('past', { end: '2025-01-02', freq: 'custom', last_end: '2026-12-25' })];
  vi.mocked(guestContacts).mockResolvedValue({ ids: new Map(), absent: ['gone@x.test'], contacts: {} });
  request.mockResolvedValue({ people: [] });
  const now = vi.spyOn(Date, 'now').mockReturnValue(new Date(2026, 11, 25, 23, 30).getTime());
  const data = start((item) => {
    const own = item as PersonalItem & { end?: string; freq?: string; last_end?: string };
    return { ...event(own), all_day: !!own.end, end: own.end ?? '2099-01-01T11:00:00Z', repeat: { freq: own.freq ?? '' }, last_end: own.last_end } as EventInfo;
  });
  await data.refresh();
  now.mockRestore();
  expect(data.waiting().map((w) => [w.key, w.trust])).toEqual([['event/cal/1/today.ics', 'left'], ['event/cal/1/endless.ics', 'left'], ['event/cal/1/lasting.ics', 'left']]);
});

it('says when an answer comes from somebody who is no longer invited, and leaves the event', async () => {
  items = [stored(invite())];
  inbox = [message('late', 'REPLY', 'u1')];
  request.mockImplementation(async (op: string) => (op === 'openInboxItem' ? { problem: 'not_attendee' } : op === 'fileInboxItem' ? { problem: 'not_attendee' } : { people: [] }));
  const data = start();
  await data.refresh();
  expect(data.waiting()).toMatchObject([{ kind: 'closed', uninvited: true, event: { title: 'Lunch' } }]);
  expect(puts()).toEqual([]);
});

it('lists a message the server refuses to file, and goes on with the others', async () => {
  inbox = [message('full'), message('fine'), message('left')];
  answers = [Response.json({ code: 'quota' }, { status: 507 }), Response.json({}), Response.json({ code: 'unknown_recipient', guests: ['a@x.test'] }, { status: 422 })];
  request.mockImplementation(async (op: string, _c: unknown, _i: unknown, asked: { Inbox: InboxItem }) => {
    if (op === 'fileInboxItem') return { body: 'FILED ' + asked.Inbox.id };
    if (asked.Inbox.id === 'left') throw new Error('Calendar operation failed');
    return { kind: 'invitation', outcome: 'new', trust: 'known', organizer: 'anna@x.test' };
  });
  const data = start();
  await data.refresh();
  expect(puts().map((c) => c.body)).toEqual(['FILED full', 'FILED fine', 'FILED left']);
  expect(changed).toHaveBeenCalledOnce();
  expect(data.waiting().map((w) => [w.key, w.kind])).toEqual([['inbox/full', 'invitation'], ['inbox/left', 'closed']]);
  await data.dismiss(data.waiting()[1]);
  expect(calls.filter((c) => c.method === 'DELETE').map((c) => c.path)).toEqual(['/api/e2ee/v1/accounts/me/inbox/left']);
});

it('files a new invitation in a calendar that takes it', async () => {
  inbox = [message('i1')];
  request.mockResolvedValue({ body: 'FILED' });
  own = [{ ...mine, id: 'locked', readOnly: true }, mine];
  await start().refresh();
  expect(puts()[0].path).toContain('/calendars/cal%2F1/');
});

it('reads an answer only from a guest of an own event, and asks nobody about any other', async () => {
  const forged = (id: string, uid: string, from: string) => ({ ...message(id, 'REPLY', uid), skeleton: `BEGIN:VCALENDAR\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:${from}\r\nEND:VCALENDAR` });
  items = [stored(invite()), stored(invite({ mine: false, organizer: 'anna@x.test', answer: 'ACCEPTED' }), 'u2')];
  inbox = [forged('no such event', 'u9', 'bob@x.test'), forged('not a guest', 'u1', 'x1@x.test'), forged("somebody else's event", 'u2', 'bob@x.test'), forged('a guest', 'u1', 'BOB@x.test')];
  const data = start();
  await data.refresh();
  expect(vi.mocked(guestContacts).mock.calls.map(([about]) => about)).toEqual([['BOB@x.test']]);
  expect(puts()).toHaveLength(1);
  expect(data.waiting().map((w) => [w.message!.id, w.kind, w.uninvited])).toEqual([['no such event', 'closed', undefined], ['not a guest', 'closed', true], ["somebody else's event", 'closed', undefined]]);
});

it('goes on with the other messages when a lookup fails or an event has times nobody can show', async () => {
  inbox = [message('busy'), message('odd'), message('fine')];
  vi.mocked(guestContacts).mockRejectedValueOnce(new Error('Too many addresses in one minute.'));
  request.mockImplementation(async (op: string, _c: unknown, _i: unknown, asked: { Inbox: InboxItem }) => {
    if (op === 'fileInboxItem') return asked.Inbox.id === 'fine' ? { body: 'FILED' } : { ask: true };
    return { kind: 'invitation', outcome: 'new', trust: 'new', organizer: 'anna@x.test', event: { title: 'odd' } };
  });
  const data = start((() => undefined) as never); // what the calendar says about such times
  await data.refresh();
  expect(puts().map((c) => c.body)).toEqual(['FILED']);
  expect(data.waiting().map((w) => [w.message!.id, w.kind, w.later])).toEqual([['busy', 'closed', true], ['odd', 'closed', undefined]]);
  expect(changed).toHaveBeenCalledOnce();
  await data.dismiss(data.waiting()[0]);
  expect(calls.filter((c) => c.method === 'DELETE').map((c) => c.path)).toEqual(['/api/e2ee/v1/accounts/me/inbox/busy']);
});

it('keeps unanswered events listed while nobody can say who sent them, and keeps none once the session is locked', async () => {
  const theirs = (uid: string) => stored(invite({ mine: false, organizer: 'anna@x.test', signed_by: 'usr_anna', guests: [] }), uid);
  items = [theirs('a')];
  request.mockResolvedValue({ people: [] });
  const data = start();
  await data.refresh();
  expect(data.waiting().map((w) => w.key)).toEqual(['event/cal/1/a.ics']);
  items = [theirs('a'), theirs('b')];
  inbox = [message('later')];
  vi.mocked(guestContacts).mockRejectedValue(new Error('unavailable'));
  await data.refresh();
  expect(data.waiting().map((w) => w.key)).toEqual(['inbox/later', 'event/cal/1/a.ics']);
  vi.mocked(guestContacts).mockImplementation(async () => { lifetime.abort(); throw new Error('stopped'); });
  await expect(data.refresh()).rejects.toThrow();
  expect(data.waiting()).toEqual([]);
});
