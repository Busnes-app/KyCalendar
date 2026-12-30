import { secureFetch } from './api';
import { browserZone } from './calendarApi';
import type { ItemKind, PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto, type PersonalItemView } from './calendarWasm';

type WorkerKey = { id: string; key_version: number; wrapped: string };
// worker_keys are the keys, as served, of parts the calendar's holder didn't seal: a feed's base, a
// booking, a meeting's link. They read, and are never edited here. feed marks an item of a subscribed
// collection: only there does the browser open a feed's base.
type ItemWire = { uid: string; component: ItemKind; skeleton: string; sealed: string; feed?: true; worker_keys?: WorkerKey[];
  // The parts that are new under a replaced key (see Seen): they read, and never as the holder's.
  late?: number[] };
/** An item's sealed parts as this page last read them, and which of them were new under a key it knew to
 * be replaced. Somebody who once had that key could have made those, with the server's help. */
type Seen = { sealed: string; late: number[] };

function workerKeys(value: unknown): WorkerKey[] {
  // The Go client core refuses more too (clientcore.MaxWorkerKeys).
  if (!Array.isArray(value) || value.length > 16) throw new Error('Invalid sealed item.');
  return value.map((w) => {
    if (typeof w?.id !== 'string' || !Number.isSafeInteger(w.key_version) || w.key_version < 0 || typeof w.wrapped !== 'string') {
      throw new Error('Invalid sealed item.');
    }
    return { id: w.id, key_version: w.key_version, wrapped: w.wrapped };
  });
}
export type PersonalItem = PersonalItemView & {
  name: string; etag: string; partsVersion: number; wire: ItemWire;
  // Set when this browser cannot open the item (a part it doesn't know, a key it wasn't given, or a
  // damaged record). It is shown as a placeholder and never edited here.
  unreadable?: true;
  seen?: Seen;
};
export type ItemDraft = { title: string; notes: string; start: string; end: string };

function segment(value: unknown): string {
  if (typeof value !== 'string' || !value || value === '.' || value === '..' || value.includes('/')) {
    throw new Error('Invalid Calendar identifier.');
  }
  return encodeURIComponent(value);
}

function collection(calendar: PersonalCalendar) {
  return '/api/e2ee/v1/calendars/' + segment(calendar.id);
}

/** An object's path as the server reads it (decoded), which a device proof signs. */
function objectPath(calendar: PersonalCalendar, name: string) {
  segment(calendar.id);
  segment(name);
  return '/api/e2ee/v1/calendars/' + calendar.id + '/objects/' + name;
}

async function get(url: string, signal: AbortSignal) {
  const r = await secureFetch(url, { signal, mode: 'same-origin', cache: 'no-store', redirect: 'error' });
  if (!r.ok) throw new Error('Could not read Calendar items.');
  return r.json();
}

async function listNames(path: string, session: CalendarSession, signal: AbortSignal) {
  const names = new Set<string>();
  let after = '';
  for (;;) {
    await session.guard();
    const page = await get(path + '/objects?limit=128&after=' + encodeURIComponent(after), signal);
    if (!Array.isArray(page?.names) || page.names.length > 128 || typeof page.has_more !== 'boolean' ||
        (page.has_more && page.names.length === 0)) throw new Error('Invalid object listing.');
    for (const name of page.names) {
      segment(name);
      if (names.has(name)) throw new Error('Invalid object cursor.');
      names.add(name);
      after = name;
    }
    if (!page.has_more) return names;
  }
}

// An entry's sealed parts are larger than this only if the server made them so: they came in a write of at
// most 2 MiB (internal/api e2eeMaxBody). Two readings of an entry always fit into one check.
const maxSealed = 4 << 20;

/** What this page knows of an object's parts, now that it is served as `sealed`. `prior` is the last
 * reading of the collection; the first one has nothing to go by. Parts that couldn't be checked are not
 * `checked`: they must not be opened, and the reading before them stays the last one. */
async function seenParts(sealed: string, name: string, prior?: ItemSnapshot): Promise<{ seen: Seen; checked: boolean }> {
  const none: Seen = { sealed: '', late: [] };
  const before = prior?.items.get(name)?.seen ?? none;
  const newest = prior?.newest ?? 0;
  if (sealed.length > maxSealed) return { seen: before, checked: false };
  if (newest <= 1) return { seen: { sealed, late: [] }, checked: true };
  // A reading that can't be compared with counts as none: then every part under a replaced key is late.
  for (const was of [before, none]) {
    try {
      const late = await calendarCrypto.lateParts({ Sealed: sealed, Before: was.sealed, Late: was.late, Newest: newest });
      return { seen: { sealed, late }, checked: true };
    } catch { /* the next one, or not checked */ }
  }
  return { seen: before, checked: false };
}

/** Fetch and open one object. One this browser can't open becomes a read-only placeholder that
 * keeps its readable skeleton, so it still shows at its time. */
async function readObject(calendar: PersonalCalendar, session: CalendarSession, name: string, signal: AbortSignal, prior?: ItemSnapshot): Promise<PersonalItem> {
  await session.guard();
  const obj = await get(collection(calendar) + '/objects/' + segment(name), signal);
  await session.guard();
  signal.throwIfAborted();
  const skeleton = typeof obj?.skeleton === 'string' ? obj.skeleton : '';
  const { seen, checked } = await seenParts(typeof obj?.sealed === 'string' ? obj.sealed : '', name, prior);
  try {
    if (obj.name !== name || !calendar.components.includes(obj.component) || typeof obj.etag !== 'string' || !obj.etag ||
        !Number.isSafeInteger(obj.parts_version) || obj.parts_version < 0 || typeof obj.uid !== 'string' || !obj.uid ||
        typeof obj.skeleton !== 'string' || typeof obj.sealed !== 'string' || !obj.sealed || !checked) throw new Error('Invalid sealed item.');
    const wire: ItemWire = { uid: obj.uid, component: obj.component, skeleton: obj.skeleton, sealed: obj.sealed };
    if (seen.late.length) wire.late = seen.late;
    if (calendar.subscribed) wire.feed = true;
    if (obj.worker_keys !== undefined) wire.worker_keys = workerKeys(obj.worker_keys);
    const view = await calendarCrypto.readPersonalItem(calendar.snapshot, { ...wire, zone: browserZone() });
    return { ...view, name, wire, seen, etag: obj.etag, partsVersion: obj.parts_version };
  } catch (error) {
    // One item this browser can't open must not hide the rest.
    if (signal.aborted) throw error;
    const component = calendar.components.includes(obj?.component) ? obj.component : calendar.components[0];
    return { name, unreadable: true, seen, etag: '', partsVersion: 0, title: '', notes: '', date: '',
      wire: { uid: typeof obj?.uid === 'string' ? obj.uid : '', component, skeleton, sealed: '' } };
  }
}

// A few objects at a time: parallel, without one request per object at once.
const objectFetches = 6;

async function readObjects(calendar: PersonalCalendar, session: CalendarSession, names: string[], signal: AbortSignal, prior?: ItemSnapshot) {
  const items: PersonalItem[] = [];
  for (let i = 0; i < names.length; i += objectFetches) {
    items.push(...await Promise.all(names.slice(i, i + objectFetches).map(name => readObject(calendar, session, name, signal, prior))));
  }
  await session.guard();
  signal.throwIfAborted();
  return items;
}

export async function listPersonalItems(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal, prior?: ItemSnapshot) {
  return readObjects(calendar, session, [...await listNames(collection(calendar), session, signal)], signal, prior);
}

/** A collection's opened items with the sync token they are current to, and the collection's key
 * records and the browser's time zone (`keys`) they were opened with. `newest` is the newest version of
 * the collection's key this page knew then: whatever holders wrote under an older one was there already. */
export type ItemSnapshot = { token: string; items: Map<string, PersonalItem>; keys?: string; newest?: number };

const tokenPrefix = 'urn:kycalendar:sync:';

/** A sync token's epoch and sequence (calendar.FormatSyncToken), bound to this calendar. */
function parseToken(token: string, calendar: PersonalCalendar) {
  const parts = token.startsWith(tokenPrefix) ? token.slice(tokenPrefix.length).split(':') : [];
  const seq = Number(parts[2]);
  if (parts.length !== 3 || !parts[0] || parts[1] !== calendar.id || !/^\d+$/.test(parts[2]) || !Number.isSafeInteger(seq)) {
    throw new Error('Invalid change listing.');
  }
  return { epoch: parts[0], seq };
}

async function changes(calendar: PersonalCalendar, session: CalendarSession, token: string, signal: AbortSignal) {
  await session.guard();
  const response = await secureFetch(collection(calendar) + '/changes?limit=128' + (token ? '&sync_token=' + encodeURIComponent(token) : ''),
    { signal, mode: 'same-origin', cache: 'no-store', redirect: 'error' });
  if (response.status === 410) return null;
  if (!response.ok) throw new Error('Could not read Calendar items.');
  const page = await response.json();
  if (!Array.isArray(page?.changes) || page.changes.length > 128 || typeof page.sync_token !== 'string' || !page.sync_token ||
      typeof page.has_more !== 'boolean') throw new Error('Invalid change listing.');
  // The listing moves forward only: from the token asked about, in sequence order, up to its own.
  const head = parseToken(page.sync_token, calendar);
  let last = -1;
  if (token) {
    const since = parseToken(token, calendar);
    if (since.epoch !== head.epoch || head.seq < since.seq) throw new Error('Invalid change listing.');
    last = since.seq;
  }
  const changed = new Map<string, boolean>();
  for (const change of page.changes) {
    segment(change?.name);
    if (typeof change.deleted !== 'boolean' || !Number.isSafeInteger(change.seq) || change.seq <= last || change.seq > head.seq) {
      throw new Error('Invalid change listing.');
    }
    last = change.seq;
    changed.set(change.name, change.deleted);
  }
  return { token: page.sync_token as string, changed, more: page.has_more as boolean };
}

/** Bring a collection's items up to date: only what changed since `prior` is fetched again. A full
 * read takes its token first, so a write landing during the read shows up at the next sync. */
export async function syncPersonalItems(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal, prior?: ItemSnapshot): Promise<ItemSnapshot> {
  const keys = JSON.stringify([calendar.snapshot, browserZone()]);
  const newest = Math.max(prior?.newest ?? 0, calendar.keyVersion ?? 0);
  const delta = prior && await changes(calendar, session, prior.token, signal);
  if (prior && delta && !delta.more) {
    const items = new Map(prior.items);
    const fetch: string[] = [];
    for (const [name, deleted] of delta.changed) {
      if (deleted) items.delete(name);
      else fetch.push(name);
    }
    // Once the collection's keys change (a new key version, a confirmed member key, a finished
    // rotation), every item is opened again under them: a placeholder may now open, and an
    // opened item must still open. So it is once the browser is in another time zone, in which
    // the times without one are read.
    if (prior.keys !== keys) {
      for (const name of items.keys()) if (!delta.changed.has(name)) fetch.push(name);
    }
    for (const item of await readObjects(calendar, session, fetch, signal, prior)) items.set(item.name, item);
    return { token: delta.token, items, keys, newest };
  }
  // A delta over one page reads everything again. The head token is the end of the change list, which
  // starts where the listing said it was: the history before that says nothing a full read needs.
  let token = calendar.head ?? '';
  let page = await changes(calendar, session, token, signal);
  if (!page && token) page = await changes(calendar, session, token = '', signal); // expired since the listing
  for (;;) {
    if (!page || (page.more && page.token === token)) throw new Error('Could not read Calendar items.');
    token = page.token;
    if (!page.more) break;
    page = await changes(calendar, session, token, signal);
  }
  // A full read after an expired token still never goes back behind what this session saw.
  if (prior) {
    const was = parseToken(prior.token, calendar), now = parseToken(token, calendar);
    if (was.epoch === now.epoch && now.seq < was.seq) throw new Error('Could not read Calendar items.');
  }
  const items = await listPersonalItems(calendar, session, signal, prior);
  return { token, items: new Map(items.map(item => [item.name, item])), keys, newest };
}

/** A field's size as an edit patch stores it (skeleton.MaxPatchValue): UTF-8 after iCalendar
 * escaping, where comma, semicolon, backslash and newline each take two bytes. */
export function patchBytes(text: string) {
  return new TextEncoder().encode(text).length + (text.match(/[,;\\\n]/g)?.length ?? 0);
}

export function encodeBase64(bytes: Uint8Array) {
  let text = '';
  for (let i = 0; i < bytes.length; i += 8192) text += String.fromCharCode(...bytes.subarray(i, i + 8192));
  return btoa(text);
}

/** The server refused a write because the object changed since it was read. */
export class ItemConflict extends Error {
  constructor() {
    super('This item changed. Reopen the calendar before saving.');
  }
}

/** PUT one sealed object: a new one only where none exists, an existing one only as read. */
export async function putPersonalObject(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal,
    name: string, sealed: { skeleton: string; sealed: Uint8Array }, prior?: PersonalItem) {
  const body = JSON.stringify({ skeleton: sealed.skeleton, sealed: encodeBase64(sealed.sealed), expect_parts_version: prior?.partsVersion });
  const proof = await session.writeProof('PUT', objectPath(calendar, name), { body, ...(prior ? { ifMatch: prior.etag } : { ifNoneMatch: '*' }) });
  signal.throwIfAborted();
  const response = await secureFetch(collection(calendar) + '/objects/' + segment(name), {
    method: 'PUT', signal, cache: 'no-store', mode: 'same-origin', redirect: 'error',
    headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': proof, ...(prior ? { 'If-Match': prior.etag } : { 'If-None-Match': '*' }) },
    body,
  });
  // Only 412 means the object is there or changed; a 409 is another refusal (a key rotation, a
  // UID under another name), never a sign that a lost create landed.
  if (response.status === 412) throw new ItemConflict();
  if (!response.ok) throw new ItemWriteFailed(response.status, await errorCode(response));
}

/** The server's answer to a write under a calendar key that has been replaced, or must be: this page
 * reads the calendar again, and what it shows then says whether it can be changed. */
export const keyChanged = 'rotate_required';
export const keyChangedText = "This calendar's encryption key changed, so this wasn't saved. The calendar is being read again; then try once more.";

/** The server answered a write with another error; status and code say which. */
export class ItemWriteFailed extends Error {
  constructor(readonly status: number, readonly code = '', action = 'save') {
    super(code === keyChanged ? keyChangedText : `Calendar could not confirm the ${action}. Reopen the calendar to check it.`);
  }
}

export async function errorCode(response: Response) {
  const body: unknown = await response.json().catch(() => undefined);
  const code = body && typeof body === 'object' && 'code' in body ? body.code : '';
  return typeof code === 'string' ? code : '';
}

/** DELETE one object as it was read. */
export async function deletePersonalObject(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal, item: PersonalItem) {
  if (calendar.readOnly || calendar.unreadable || item.unreadable) throw new Error('Calendar is read-only.');
  const query = 'expect_parts_version=' + item.partsVersion;
  const proof = await session.writeProof('DELETE', objectPath(calendar, item.name), { query, ifMatch: item.etag });
  signal.throwIfAborted();
  const response = await secureFetch(collection(calendar) + '/objects/' + segment(item.name) + '?' + query, {
    method: 'DELETE', signal, cache: 'no-store', mode: 'same-origin', redirect: 'error', headers: { 'If-Match': item.etag, 'X-Ky-Device-Proof': proof },
  });
  if (response.status === 412) throw new ItemConflict();
  if (!response.ok) throw new ItemWriteFailed(response.status, await errorCode(response), 'delete');
}

export async function savePersonalItem(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal,
    kind: ItemKind, uid: string, draft: ItemDraft, prior?: PersonalItem) {
  if (calendar.readOnly || calendar.unreadable || prior?.unreadable || !calendar.components.includes(kind)) throw new Error('Calendar is read-only.');
  await session.guard();
  signal.throwIfAborted();
  const wire = prior?.wire ?? { uid, component: kind };
  const sealed = await calendarCrypto.writePersonalItem(calendar.snapshot, wire, draft);
  await putPersonalObject(calendar, session, signal, prior?.name ?? wire.uid + '.ics', sealed, prior);
}
