import type { CalendarSession } from './calendarSession';
import { ReloadRequired, secureFetch } from './api';
import { calendarCrypto, wipeCalendarAccount, type CalendarMember, type ChangedMember, type ShareStep } from './calendarWasm';
import { shownText } from './calendarApi';
import { sawGrant, seenGrant } from './grantMarks';
import { inTime, sharedLoads, sharedMost, sharedOpenLimit, sideBySide, unless } from './sideBySide';
import { encodeBytes, KeyringError, openEnvelope, sealEnvelope, type CachedKek } from './ky-ui/keyring';

type Account = { accountID: string; orgID: string; email: string };
type Allowance = { capability: Uint8Array; code: string; pk: string };
const api = '/api/e2ee/v1/accounts/me';

function row(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

function base64(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 1_400_000;
}

/** The server gave no answer, which says nothing about what was asked for: trying again may work. */
class Unanswered extends Error {}
/** The server knows nothing by that name. */
class NotServed extends Unanswered {}

async function get(path: string, signal: AbortSignal): Promise<unknown> {
  try {
    const response = await secureFetch(path, { signal, cache: 'no-store', mode: 'same-origin', redirect: 'error' });
    if (response.ok) return await response.json();
    if (response.status === 404) throw new NotServed('Calendar key records are unavailable.');
  } catch (error) {
    if (error instanceof NotServed) throw error;
    signal.throwIfAborted();
    throw new Unanswered('Calendar key records are unavailable.', { cause: error });
  }
  throw new Unanswered('Calendar key records are unavailable.');
}

async function readSlot(signal: AbortSignal) {
  const body = await get(api + '/slots', signal);
  if (!row(body) || !Array.isArray(body.slots)) throw new Error('Invalid Calendar slots.');
  if (body.slots.length === 0) return null;
  const slots = body.slots.filter(slot => row(slot) && slot.slot_id === 'keyring');
  const slot = slots[0];
  if (slots.length !== 1 || slot.kind !== 'keyring' || !base64(slot.wrapped) || !base64(slot.account_wrap) ||
      !base64(slot.account_wrap_record) || !base64(slot.params) || !/^[A-Za-z0-9_-]+$/.test(slot.params)) {
    throw new Error('Calendar keyring slot unavailable.');
  }
  const inbox = slot.params.replaceAll('-', '+').replaceAll('_', '/');
  return {
    wrapped: Uint8Array.from(atob(slot.wrapped), c => c.charCodeAt(0)),
    accountWrap: slot.account_wrap, accountWrapRecord: slot.account_wrap_record,
    inboxWrap: inbox.padEnd(Math.ceil(inbox.length / 4) * 4, '='),
  };
}

async function readChainRows<T>(path: string, signal: AbortSignal, decode: (row: Record<string, unknown> & { record: string }) => T) {
  const records: T[] = [];
  let after = 0;
  for (;;) {
    const body = await get(path + '?limit=64&after=' + after, signal);
    if (!row(body) || !Array.isArray(body.records) || body.records.length > 64) throw new Error('Invalid Calendar chain.');
    for (const record of body.records) {
      if (!row(record) || !base64(record.record) || typeof record.seq !== 'number' ||
          !Number.isSafeInteger(record.seq) || record.seq <= after) throw new Error('Invalid Calendar record.');
      records.push(decode({ ...record, record: record.record }));
      after = record.seq;
    }
    if (body.records.length < 64) return records;
  }
}

function readChain(path: string, signal: AbortSignal) {
  return readChainRows(path, signal, row => row.record);
}

export function readPins(signal: AbortSignal) {
  return readChainRows(api + '/chains/pins', signal, row => {
    if (!base64(row.sealed) || typeof row.account_key_version !== 'number' ||
        !Number.isSafeInteger(row.account_key_version) || row.account_key_version < 1) {
      throw new Error('Invalid Calendar pin record.');
    }
    return { record: row.record, sealed: row.sealed, account_key_version: row.account_key_version };
  });
}

/** The account has no encrypted calendar, and this sign-in brought no leave to set one up. */
export class CalendarNotSetUp extends Error {
  constructor() { super('Sign in with your encryption key to set up Calendar.'); this.name = 'CalendarNotSetUp'; }
}

/** Keys are signed for the member's address once, so there are none before they have one. */
export class CalendarNoAddress extends Error {
  constructor() { super('Your mailbox address is not set up yet.'); this.name = 'CalendarNoAddress'; }
}

export async function isCalendarSetUp(signal: AbortSignal) { return await readSlot(signal) !== null; }

/** The account's copy is there, and this key doesn't open it. */
export class CalendarKeyMismatch extends Error {
  constructor() { super('This key does not open your calendar.'); this.name = 'CalendarKeyMismatch'; }
}

const slotContext = (orgId: string, kek: CachedKek) =>
  ({ app: 'kycalendar', orgId, userId: kek.scope[2], purpose: 'slot-seed', keyVersion: kek.key_version });

/** The seeds in a copy; the caller wipes them. */
async function openCopy(orgID: string, kek: CachedKek, wrapped: Uint8Array): Promise<Uint8Array> {
  try { return await openEnvelope(kek.kek, slotContext(orgID, kek), wrapped); }
  catch (error) { throw error instanceof KeyringError && error.code === 'decrypt_failed' ? new CalendarKeyMismatch() : error; }
}

async function opens(orgID: string, kek: CachedKek, wrapped: Uint8Array) {
  try { (await openCopy(orgID, kek, wrapped)).fill(0); return true; }
  catch (error) { if (error instanceof CalendarKeyMismatch) return false; throw error; }
}

/** Stores the account's copy again under `fresh`, the key this sign-in delivered, in the place of the one that only
 * `held`, the key this browser keeps, opens. The server takes it for exactly the copy read here. `fresh` takes the
 * place of `held` only once the server's copy was read again and opens with it, whatever was answered: until then
 * nothing here changes and it throws. 'sign-in': the server wants the sign-in confirmed first. */
export async function storeKeyAgain(orgID: string, held: CachedKek, fresh: CachedKek, session: CalendarSession): Promise<'stored' | 'sign-in'> {
  const signal = session.lifetime.signal;
  await session.guard(true);
  const slot = await readSlot(signal);
  if (!slot) throw new Error('Calendar keyring slot unavailable.');
  if (!await opens(orgID, fresh, slot.wrapped)) { // or another browser stored it meanwhile
    const seeds = await openCopy(orgID, held, slot.wrapped);
    let wrapped: Uint8Array;
    try {
      wrapped = await sealEnvelope(fresh.kek, slotContext(orgID, fresh), seeds);
      (await openCopy(orgID, fresh, wrapped)).fill(0); // it is authenticated, and the seeds are nowhere else once it is sent
    } finally { seeds.fill(0); }
    const replaces = new Uint8Array(await crypto.subtle.digest('SHA-256', new Uint8Array(slot.wrapped)));
    const body = JSON.stringify({ replaces: standardBase64(replaces), wrapped: standardBase64(wrapped) });
    const proof = await session.writeProof('PUT', api + '/keyring', { body });
    try {
      const response = await secureFetch(api + '/keyring', { method: 'PUT', body, signal, cache: 'no-store', mode: 'same-origin', redirect: 'error',
        headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': proof } });
      if (response.status === 403 && (await response.json().catch(() => null))?.code === 'reauth_required') return 'sign-in';
    } catch (error) {
      if (signal.aborted || error instanceof ReloadRequired) throw error;
      // It may be stored all the same: the copy read next says.
    }
    const now = await readSlot(signal);
    if (!now || !await opens(orgID, fresh, now.wrapped)) throw new Error('Your key was not stored.');
  }
  await session.handoffStore().putKek(fresh);
  return 'stored';
}

const standardBase64 = (bytes: Uint8Array) => {
  const text = encodeBytes(bytes).replaceAll('-', '+').replaceAll('_', '/');
  return text.padEnd(Math.ceil(text.length / 4) * 4, '=');
};

/** Read enrollment state before any write. A dropped response and a conflict both
 * lead through the committed slot and signed chains; a failed read never restarts setup. */
export async function openCalendarAccount(account: Account, kek: CachedKek, allowance: Allowance | undefined,
    signal: AbortSignal, guard: () => Promise<void>) {
  const ctx = slotContext(account.orgID, kek);
  const check = async () => { await guard(); signal.throwIfAborted(); };
  await check();
  let slot = await readSlot(signal);
  if (!slot) {
    if (!account.email) throw new CalendarNoAddress();
    if (!allowance) throw new CalendarNotSetUp();
    const identity = crypto.getRandomValues(new Uint8Array(64));
    // Version 2: four seeds, then the enrollment identity's fingerprint, which unlock requires.
    const payload = new Uint8Array(161);
    payload[0] = 2;
    crypto.getRandomValues(payload.subarray(1, 129));
    try {
      payload.set(await calendarCrypto.enrollmentIdentity(identity), 129);
      await check();
      const wrapped = await sealEnvelope(kek.kek, ctx, payload);
      const scope = {
        Org: account.orgID, Account: account.accountID, Email: account.email, Subject: ctx.userId,
        Code: allowance.code, PK: allowance.pk,
        CalendarID: crypto.randomUUID(), TaskListID: crypto.randomUUID(),
      };
      await check();
      const request = await calendarCrypto.enrollmentRequest(scope, payload, identity, wrapped, allowance.capability);
      await check();
      let response;
      try {
        response = await secureFetch(api + '/enroll', {
          method: 'POST', body: new Blob([new Uint8Array(request)], { type: 'application/json' }),
          signal, redirect: 'error', mode: 'same-origin', cache: 'no-store',
        });
      } catch (error) {
        if (signal.aborted) throw error;
        // The server may already have committed. Read its state below.
      }
      if (response && !response.ok && response.status < 500 && response.status !== 409) throw new Error('Calendar enrollment refused.');
    } finally {
      payload.fill(0);
      identity.fill(0);
    }
    await check();
    slot = await readSlot(signal);
    if (!slot) throw new Error('Calendar setup was interrupted. Sign in again.');
  }
  const [[Bundles, Devices, Slots], Pins] = await Promise.all([
    Promise.all(['bundle', 'device', 'slot'].map(kind => readChain(api + '/chains/' + kind, signal))),
    readPins(signal),
  ]);
  await check();
  const payload = await openCopy(account.orgID, kek, slot.wrapped);
  try {
    await check();
    const identity = await calendarCrypto.unlockAccount({
      Org: account.orgID, Account: account.accountID, Bundles, Devices, Slots, Pins,
      AccountWrap: slot.accountWrap, AccountWrapRecord: slot.accountWrapRecord, InboxWrap: slot.inboxWrap,
    }, payload);
    await check();
    return identity;
  } catch (error) {
    wipeCalendarAccount();
    throw error;
  } finally {
    payload.fill(0);
  }
}

export type ItemKind = 'VEVENT' | 'VTODO';
export type PersonalCalendar = {
  id: string; name: string; components: ItemKind[]; readOnly: boolean;
  // The name is the calendar's own, not a stand-in for one this browser can't show.
  named?: true;
  // An outside calendar: the server refreshes it from a link and seals each version (EE15).
  subscribed?: true;
  // Set when this browser cannot open the collection's key or name; shown, never opened.
  unreadable?: true;
  // Why, where that is known: the server didn't answer.
  unanswered?: true;
  // Members of an unreadable collection whose key changed and isn't confirmed yet.
  changedMembers?: ChangedMember[];
  // Somebody else's calendar, shared with this account: who owns it, by the address their verified
  // identity carries ('' while that isn't known).
  shared?: { owner: string };
  // The sync token the server listed the collection with: its change history up to then is not needed.
  head?: string;
  // The calendar's key must be replaced before anything in it, its name too, may change.
  due?: true;
  // The newest version of its key, as its signed records say.
  keyVersion?: number;
  // One of the user's own whose key change, or giving a member its keys, is still to be done
  // (finishAccess). `keyDue` is the server's word that it takes no writes until the key changes.
  unfinished?: true;
  keyDue?: true;
  // The owner of an unreadable shared calendar, not accepted by this account yet.
  newOwner?: ChangedMember;
  // It has such an owner, but the server knows somebody else, or nobody, by the address they signed.
  ownerMoved?: true;
  // The newest grant record in `snapshot`, '' without one. Once this browser has seen a newer one, Wasm
  // refuses `snapshot`, and the calendar is read again.
  mark?: string;
  snapshot: {
    ID: string; Chain: string[]; WrapRecord: string; WrappedSeed: string; Older: Wrap[]; Metadata: string;
    Grants: string[]; Contacts: Contacts;
  };
};
type Contacts = Record<string, { Bundles: string[]; Devices: string[] }>;

const accountID = /^[A-Za-z0-9_.:@-]{1,128}$/;

type Wrap = { WrapRecord: string; WrappedSeed: string };

/** The wraps of one calendar's keys served to this account: the newest version's, and the older ones,
 * which open what was written before the key changed. */
function keyWraps(wraps: unknown[], id: string) {
  // A damaged row is left out before anything is compared, so it neither hides the others nor puts
  // them in another order. Wasm refuses the calendar if the newest key's own row is missing.
  const whole: (Wrap & { version: number })[] = [];
  for (const wrap of wraps) {
    if (row(wrap) && wrap.calendar_id === id && !wrap.former && typeof wrap.version === 'number' && Number.isSafeInteger(wrap.version) &&
        wrap.version > 0 && base64(wrap.wrap_record) && base64(wrap.wrapped_seed)) {
      whole.push({ version: wrap.version, WrapRecord: wrap.wrap_record, WrappedSeed: wrap.wrapped_seed });
    }
  }
  const [newest, ...Older] = whole.sort((a, b) => b.version - a.version).map(({ WrapRecord, WrappedSeed }) => ({ WrapRecord, WrappedSeed }));
  return newest && { ...newest, Older };
}

/** Fetch members' public chains. The browser verifies them before sealing or pinning. */
type Chains = { Bundles: string[]; Devices: string[] };
// One load shares this cache: a member granted several calendars is fetched once.
type ContactCache = Map<string, Promise<Chains | null>>;
const contactFetches = 6;

/** With `goneToo`, an account the server no longer knows is left out: it gets no key. Any other failure throws. */
async function readContacts(ids: string[], signal: AbortSignal, cache: ContactCache = new Map(), goneToo = false): Promise<Contacts> {
  for (const id of ids) if (!accountID.test(id)) throw new Error('Invalid Calendar member.');
  const contacts: Contacts = {};
  // A few at a time: parallel, without one request per member at once.
  for (let i = 0; i < ids.length; i += contactFetches) {
    await Promise.all(ids.slice(i, i + contactFetches).map(async id => {
      let chains = cache.get(id);
      if (!chains) {
        const base = '/api/e2ee/v1/accounts/' + encodeURIComponent(id) + '/chains/';
        chains = Promise.all([readChain(base + 'bundle', signal), readChain(base + 'device', signal)])
          .then(([Bundles, Devices]) => ({ Bundles, Devices }))
          .catch((error) => { if (error instanceof NotServed) return null; throw error; });
        cache.set(id, chains);
      }
      const found = await chains;
      if (found) contacts[id] = found;
      else if (!goneToo) throw new NotServed('Calendar key records are unavailable.');
    }));
  }
  return contacts;
}

/** The signed records of one of the user's own calendars, and the public chains of everybody they name. */
async function readSharing(id: string, signal: AbortSignal, extra: string[] = [], cache?: ContactCache) {
  const path = '/api/e2ee/v1/calendars/' + encodeURIComponent(id) + '/chains/';
  const [chain, grants] = await Promise.all([readChain(path + 'calendar', signal), readChain(path + 'grant', signal)]);
  const ids = [...new Set([...await calendarCrypto.grantTargets(grants, chain), ...extra])];
  return { chain, grants, contacts: await readContacts(ids, signal, cache, true) };
}

/** Whether the server knows `account` by the address its own signed identity claims. Nobody else
 * vouches for that address, so without this a member could offer a calendar under another's name.
 * Undefined when the server gave no answer. */
async function addressBelongs(account: string, address: string, signal: AbortSignal) {
  // No real address holds characters that turn the text around it.
  if (shownText(address) !== address) return false;
  return lookUp(address, signal).then((id) => id === account, () => undefined);
}

/** What a calendar that doesn't open is called. */
export const closedName = (shared: boolean) => (shared ? 'Shared calendar' : "Calendar that can't be opened here");

/** The account's calendars. Its own are handed to `ownReady` as soon as they are open, with how many
 * calendars of others stay unopened (over `sharedMost`), so nobody else's calendar holds them up.
 * With `only`, just the calendar with that ID is read; with `last`, not once more when it was overtaken. */
export async function personalCalendars(signal: AbortSignal, guard: () => Promise<void>,
    ownReady?: (own: PersonalCalendar[], unopened: number) => void, only?: string, last = false): Promise<PersonalCalendar[]> {
  await guard();
  const [calendars, wraps] = await Promise.all([
    get('/api/e2ee/v1/calendars', signal), get(api + '/wraps', signal),
  ]);
  if (!row(calendars) || !Array.isArray(calendars.calendars) || !row(wraps) || !Array.isArray(wraps.calendar_wraps)) {
    throw new Error('Invalid Calendar collections.');
  }
  const contacts: ContactCache = new Map();
  // Shared collections are opened only with members matching the account's pins, so load the
  // current pins once, the first time a collection has members.
  let pinsLoaded: Promise<unknown> | undefined;
  const vouched = new Map<string, Promise<boolean | undefined>>();
  const calendarWraps = wraps.calendar_wraps;
  type Row = { calendar: Record<string, unknown>; id: string; shared: boolean; components: ItemKind[] };
  const closed = ({ id, shared, components }: Row): PersonalCalendar => ({ id, name: closedName(shared), components,
    readOnly: true, unreadable: true, ...(shared ? { shared: { owner: '' } } : {}),
    snapshot: { ID: id, Chain: [], WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: [], Contacts: {} } });
  // `limited` ends with this one collection's time limit, and with it everything done here for it.
  const open = async (r: Row, limited = signal): Promise<PersonalCalendar> => {
    const { calendar, id, shared, components } = r;
    // What several collections use is fetched under a limit of its own, so one that runs out of time
    // doesn't end it for the others; each waits for it no longer than its own limit.
    const common = <T,>(work: (signal: AbortSignal) => Promise<T>) => (shared ? inTime(signal, sharedOpenLimit, work) : work(signal));
    let members: Contacts = {};
    let snapshot: PersonalCalendar['snapshot'] | undefined;
    let served: PersonalCalendar['snapshot'] | undefined;
    const before = seenGrant(id);
    try {
      if (!Array.isArray(calendar.components)) throw new Error('Invalid Calendar collection.');
      const keys = keyWraps(calendarWraps, id);
      const named = base64(calendar.sealed_metadata) ? calendar.sealed_metadata : undefined;
      const path = '/api/e2ee/v1/calendars/' + encodeURIComponent(id) + '/chains/';
      let chain: string[], sharing: { grants: string[]; contacts: Contacts };
      if (shared) {
        // Only the owner signs a shared calendar that opens here, so only the owner is fetched.
        const [rows, grants] = await Promise.all([readChain(path + 'calendar', limited), readChain(path + 'grant', limited)]);
        chain = rows;
        const owner = await calendarCrypto.chainOwner(rows);
        sharing = { grants, contacts: await unless(limited, () => common((s) => readContacts([owner], s, contacts))) };
      } else {
        ({ chain, ...sharing } = await readSharing(id, signal, [], contacts));
      }
      if (keys && named !== undefined) members = sharing.contacts;
      if (Object.keys(sharing.contacts).length > 0) {
        await unless(limited, () => (pinsLoaded ??= common((s) => readPins(s).then(pins => calendarCrypto.loadPins(pins)))));
      }
      await unless(limited, () => guard().catch((error) => { throw new Unanswered('Calendar session unavailable.', { cause: error }); }));
      served = { ID: id, Chain: chain, WrapRecord: '', WrappedSeed: '', Older: [], Metadata: '', Grants: sharing.grants, Contacts: sharing.contacts };
      // Another person's malformed calendar stays closed; it never keeps this account's own from opening.
      if (named === undefined) throw new Error('Calendar name unavailable.');
      if (!keys) throw new Error('Calendar key unavailable.');
      snapshot = { ...served, ...keys, Metadata: named };
      const meta = shared ? await calendarCrypto.sharedMetadata(snapshot) : undefined;
      const own = meta ? undefined : await calendarCrypto.personalMetadata(snapshot);
      const { grant } = meta ?? own!;
      if (grant) sawGrant(id, grant);
      // A name nobody with the right to give one vouches for isn't shown.
      const given = shownText((meta ?? own!).name);
      const name = given || (shared ? 'Shared calendar' : 'Unnamed calendar');
      const due = calendar.rotate_required === true && calendar.role !== 'reader' || (meta ?? own!).due;
      return { id, name, ...(given ? { named: true as const } : {}), snapshot, mark: grant?.hash ?? '', components, keyVersion: (meta ?? own!).version,
        ...(typeof calendar.sync_token === 'string' ? { head: calendar.sync_token } : {}),
        readOnly: calendar.rotate_required === true || calendar.subscribed === true || meta?.writable === false || due,
        ...(due ? { due: true as const } : {}),
        ...(own && (calendar.rotate_required === true || own.unfinished) ? { unfinished: true as const } : {}),
        ...(own && calendar.rotate_required === true ? { keyDue: true as const } : {}),
        ...(meta ? { shared: { owner: shownText(meta.owner) } } : {}), ...(calendar.subscribed === true ? { subscribed: true as const } : {}) };
    } catch (error) {
      // One collection this browser can't open (a rotation in progress, a damaged record)
      // must not hide the others.
      if (limited.aborted) throw error;
      const ask = <T,>(otherwise: T, work: () => Promise<T>) => unless(limited, work).catch((late) => {
        if (limited.aborted) throw late;
        return otherwise;
      });
      // A newer grant record was seen while these were on their way: they are asked for once more.
      if (!last && seenGrant(id) !== before) {
        const [again] = await ask([], () => personalCalendars(limited, guard, undefined, id, true));
        return again ?? closed(r);
      }
      // What ended somebody's access is remembered even when the calendar doesn't open, or never does again.
      const newest = served;
      const grant = newest && await ask(null, () => calendarCrypto.grantHead(newest));
      if (grant) sawGrant(id, grant);
      // A member's unconfirmed key change keeps it closed: say who, so the owner can confirm.
      const known = Object.keys(members).length > 0;
      const changedMembers = known ? await ask([], () => calendarCrypto.contactStatus(members)) : [];
      // Someone new is named only when their signed grant really shares this calendar.
      const signed = snapshot;
      let newOwner = shared && signed ? await ask(null, () => calendarCrypto.newSharedOwner(signed)) : null;
      let ownerMoved = false;
      if (newOwner) {
        const { account, email } = newOwner;
        const known = await ask(undefined, () => {
          const asked = vouched.get(account) ?? common((s) => addressBelongs(account, email, s));
          vouched.set(account, asked);
          return asked;
        });
        ownerMoved = known === false;
        if (!known) newOwner = null;
      }
      return { ...closed(r), changedMembers, ...(error instanceof Unanswered ? { unanswered: true as const } : {}),
        ...(shared ? { shared: { owner: shownText((newOwner ?? changedMembers[0])?.email ?? '') } } : {}), ...(newOwner ? { newOwner } : {}), ...(ownerMoved ? { ownerMoved: true as const } : {}) };
    }
  };
  const rows: Row[] = [], unusable: Row[] = [];
  for (const calendar of calendars.calendars) {
    // A group's calendars need the group's own keys, which this browser doesn't hold.
    if (!row(calendar) || calendar.kind !== 'personal' || calendar.archived) continue;
    const { id, components } = calendar, shared = calendar.role !== 'owner';
    if (only !== undefined && id !== only) continue;
    const named = typeof id === 'string' && id !== '' && id !== '.' && id !== '..';
    // Somebody else's row without a usable ID shows as closed, under a key no request can carry; it
    // never hides the other calendars.
    if (shared && !named) {
      unusable.push({ calendar, id: 'unusable/' + unusable.length, shared, components: ['VEVENT'] });
      continue;
    }
    if (!named || !shared && (!Array.isArray(components) || !base64(calendar.sealed_metadata))) throw new Error('Invalid Calendar collection.');
    rows.push({ calendar, id, shared, components: Array.isArray(components)
      ? components.filter((kind): kind is ItemKind => kind === 'VEVENT' || kind === 'VTODO') : ['VEVENT'] });
  }
  const own: PersonalCalendar[] = [];
  for (const r of rows.filter((r) => !r.shared)) own.push(await open(r));
  await guard();
  const shared = [...rows.filter((r) => r.shared), ...unusable];
  ownReady?.(own, Math.max(0, shared.length - sharedMost));
  const theirs = await sideBySide(shared.slice(0, sharedMost), sharedLoads, async (r) => {
    if (unusable.includes(r)) return closed(r);
    return inTime(signal, sharedOpenLimit, (limited) => open(r, limited)).catch((error) => {
      if (signal.aborted) throw error;
      return closed(r);
    });
  });
  await guard();
  return [...own, ...theirs];
}

/** The IDs of every calendar the server lists for this account now, whoever owns it. */
export async function listedCalendars(signal: AbortSignal) {
  const body = await get('/api/e2ee/v1/calendars', signal);
  if (!row(body) || !Array.isArray(body.calendars)) throw new Error('Invalid Calendar collections.');
  return new Set<unknown>(body.calendars.filter((c) => row(c) && !c.archived).map((c) => c.id));
}

/** The other calendars the server lists for this account: `shared`, whose owner is someone else, and
 * `own`, the account's own that personalCalendars leaves out. Their names stay sealed to them. */
export async function otherCalendars(signal: AbortSignal, listed: PersonalCalendar[]) {
  const body = await get('/api/e2ee/v1/calendars', signal);
  if (!row(body) || !Array.isArray(body.calendars)) throw new Error('Invalid Calendar collections.');
  const others = body.calendars.filter((c) => row(c) && !listed.some((l) => l.id === c.id));
  const own = others.filter((c) => c.role === 'owner').length;
  return { shared: others.length - own, own };
}

/** Create an owner-signed collection. `feed` seals the marker that lets a subscription's events open in it. */
export async function createCollection(session: CalendarSession, id: string, name: string, kind: ItemKind, feed = false) {
  const { body, proof } = await session.personalCollectionRequest(id, name, kind, feed);
  await session.guard();
  const response = await secureFetch('/api/e2ee/v1/calendars', {
    method: 'POST', signal: session.lifetime.signal, mode: 'same-origin', redirect: 'error', cache: 'no-store',
    headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': proof }, body,
  });
  if (!response.ok) throw new Error('Calendar could not confirm creation.');
}

export type ShareOutcome = { shared: true; safetyNumber: string } | { shared: false; blocked: true; safetyNumber: string; member: string; head: string };

/** What the server says when a limit is reached: trying again wouldn't help. */
async function fullMessage(response: Response) {
  if (response.status !== 507) return undefined;
  const body: unknown = await response.json().catch(() => undefined);
  return row(body) && typeof body.error === 'string' ? body.error : undefined;
}

/** Confirm a member's changed key after the user compared the new safety number with them, or with
 * `shared` (a calendar's ID) accept its owner for the first time. `address` is the one shown to the
 * user that this account hasn't accepted yet: it must still be the member's now. The browser signs the
 * pin and the choice, and posts them in order. With `compared` the user compared the number of somebody
 * they exchange invitations with, met before or not, and that is remembered too. */
export async function confirmMember(session: CalendarSession, account: string, head: string,
    { address, shared, compared }: { address?: string; shared?: string; compared?: true } = {}) {
  const signal = session.lifetime.signal;
  const first = shared !== undefined;
  await session.guard();
  const path = first ? '/api/e2ee/v1/calendars/' + encodeURIComponent(shared) + '/chains/' : '';
  const [contacts, pins, Chain, Grants, theirs, mine] = await Promise.all([readContacts([account], signal), readPins(signal),
    first ? readChain(path + 'calendar', signal) : [], first ? readChain(path + 'grant', signal) : [],
    address === undefined || addressBelongs(account, address, signal), !first || ownAddressHolds(session)]);
  if (!mine) throw new Error("Your address changed after your calendar was set up, so you can't accept calendars from others for now. Nothing was changed.");
  if (!theirs) throw new Error('Calendar could not confirm that this address is theirs. Nothing was changed. Reload, then try again.');
  await session.guard();
  // Wasm pins only the head whose number was shown, which also signs the address; a different key
  // served now, or a calendar no longer shared by them, is refused.
  const { steps, mismatch, full } = await session.confirmRequest({ Pins: pins, Account: account, Contact: contacts[account], Head: head, ...(compared ? { Compared: true } : {}), ...(first ? { Shared: { ID: shared, Chain, Grants } } : {}) })
    .catch(() => { throw new Error(first ? 'They no longer share this with you, or the key shown here is no longer their current one. Reload, then look again.'
      : "This member's key changed again. Reload, compare the new number, then confirm."); });
  if (mismatch) throw new Error('Someone else you know in Calendar already uses that address. Nothing was changed.');
  if (full || !steps) throw new Error('You can know up to 50 people in Calendar. Nothing was changed.');
  await postSteps(session, steps, 'The confirmation stopped before it finished. Try again.');
}

/** Another page or device of this account wrote first: read again and sign anew. */
export class StepConflict extends Error {}

/** Post signed writes in order, up to the first the server refuses. `stopped` words that, or makes the
 * words from how many were stored before it and what the server says when a limit is reached. */
export async function postSteps(session: CalendarSession, steps: ShareStep[], stopped: string | ((stored: number, full?: string) => string)) {
  const words = (stored: number, full?: string) => (typeof stopped === 'string' ? full ?? stopped : stopped(stored, full));
  for (const [stored, step] of steps.entries()) {
    await session.guard();
    const response = await secureFetch(step.path, {
      method: 'POST', signal: session.lifetime.signal, mode: 'same-origin', redirect: 'error', cache: 'no-store',
      headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': step.proof }, body: step.body,
    }).catch((error) => {
      session.lifetime.signal.throwIfAborted();
      if (error instanceof ReloadRequired) throw error;
      throw new Error(words(stored), { cause: error }); // it may be stored all the same
    });
    if (response.status === 409) throw new StepConflict(words(stored));
    if (!response.ok) throw new Error(words(stored, await fullMessage(response)));
    if (step.grant) sawGrant(step.grant.calendar, step.grant);
  }
}

/** One of the user's own calendars as served now, for a request that signs something in it. */
async function ownRequest(calendar: PersonalCalendar, signal: AbortSignal, extra: string[] = []) {
  const [{ chain, grants, contacts }, pins, wraps] = await Promise.all([
    readSharing(calendar.id, signal, extra), readPins(signal), get(api + '/wraps', signal),
  ]);
  if (!row(wraps) || !Array.isArray(wraps.calendar_wraps)) throw new Error('Invalid Calendar collections.');
  return {
    // Grants and contacts travel once, outside the calendar snapshot: the Wasm input is capped.
    Calendar: { ...calendar.snapshot, ...keyWraps(wraps.calendar_wraps, calendar.id), Chain: chain, Grants: [], Contacts: {} },
    Grants: grants, Pins: pins, Contacts: contacts,
  };
}

/** Whom the user shares one of their own calendars with, by their own signed grants. */
export async function calendarMembers(session: CalendarSession, calendar: PersonalCalendar): Promise<CalendarMember[]> {
  await session.guard();
  const { chain, grants, contacts } = await readSharing(calendar.id, session.lifetime.signal);
  await session.guard();
  return calendarCrypto.calendarMembers({ Calendar: { ID: calendar.id, Chain: chain }, Grants: grants, Contacts: contacts });
}

/** End a member's access to one of the user's own calendars ('' as the role), or lower it to viewing. The
 * signed record goes first, so they are out at once; a calendar somebody left then gets a new key for the others. `keep` is the name the user
 * just agreed to: a member could have sealed the one it has, so without it the calendar has none under that key. */
export async function changeAccess(session: CalendarSession, calendar: PersonalCalendar, account: string, role: '' | 'reader', keep = '') {
  await session.guard();
  const request = await ownRequest(calendar, session.lifetime.signal);
  const { steps } = await session.accessRequest({ ...request, Target: account, Role: role, Name: keep });
  await postSteps(session, steps, (stored, full) => (stored === 0 ? full ?? 'Calendar could not confirm the change. Try again.'
    : 'Their access was changed, but the calendar stays read-only until its new key is saved. '
      + (full ?? 'Reload the page to finish.')));
}

/** Finish what an interrupted stop or share left open. Nobody is asked, so no name goes with a new key. */
export async function finishAccess(session: CalendarSession, calendar: PersonalCalendar) {
  await session.guard();
  const request = await ownRequest(calendar, session.lifetime.signal);
  const { steps } = await session.accessRequest({ ...request, Rotate: calendar.keyDue === true });
  await postSteps(session, steps, 'The key change stopped before it finished.');
}

/** Who has these addresses in this organization now, and their public chains. `absent` are the addresses the
 * server knows nobody for; any other failure throws, so nobody is taken for a stranger by mistake. `found`
 * keeps answers for one pass over several events. */
export async function guestContacts(addresses: string[], signal: AbortSignal, found: GuestLookups = { ids: new Map(), chains: new Map() }) {
  const ids = new Map<string, string>(), absent: string[] = [];
  const all = [...new Set(addresses.map((a) => a.toLowerCase()))];
  for (let i = 0; i < all.length; i += contactFetches) {
    await Promise.all(all.slice(i, i + contactFetches).map(async (address) => {
      const asked = found.ids.get(address) ?? lookUp(address, signal);
      found.ids.set(address, asked);
      asked.catch(() => found.ids.delete(address)); // no answer to keep
      const id = await asked;
      if (id === null) absent.push(address);
      else ids.set(address, id);
    }));
  }
  return { ids, absent, contacts: await readContacts([...new Set(ids.values())], signal, found.chains) };
}
export type GuestLookups = { ids: Map<string, Promise<string | null>>; chains: ContactCache };

async function lookUp(address: string, signal: AbortSignal) {
  const response = await secureFetch('/api/e2ee/v1/accounts/lookup?email=' + encodeURIComponent(address),
    { signal, cache: 'no-store', mode: 'same-origin', redirect: 'error' });
  if (response.status === 404 || response.status === 400) return null;
  if (response.status === 429) throw new Error('Too many addresses in one minute. Wait a moment, then try again.');
  const body: unknown = response.ok ? await response.json() : null;
  if (!row(body) || typeof body.user_id !== 'string' || !accountID.test(body.user_id)) throw new Error('Calendar could not look up that address. Try again.');
  return body.user_id;
}

/** Whether the server still knows this account by the address its own keys name. Whoever gets a calendar
 * looks that address up, and couldn't open what is shared once it changed. */
async function ownAddressHolds(session: CalendarSession) {
  const me = await get('/api/auth/me', session.lifetime.signal).catch(() => session.lifetime.signal.throwIfAborted());
  if (!row(me) || !row(me.user) || typeof me.user.email !== 'string') throw new Error('Calendar could not check your address. Try again.');
  return me.user.email.toLowerCase() === session.identity?.email.toLowerCase();
}

/** Share one of the owner's calendars with a member. The browser signs each write in order:
 * the first-use pin of the member's key, the grant, then the key wrap. A key change stops it. */
export async function shareCalendar(session: CalendarSession, calendar: PersonalCalendar, email: string, role: 'reader' | 'editor'): Promise<ShareOutcome> {
  const signal = session.lifetime.signal;
  await session.guard();
  const retry = 'Calendar could not look up that address. Try again.';
  let found: unknown;
  try {
    const lookup = await secureFetch('/api/e2ee/v1/accounts/lookup?email=' + encodeURIComponent(email.trim()),
      { signal, cache: 'no-store', mode: 'same-origin', redirect: 'error' });
    if (lookup.status === 404 || lookup.status === 400) throw new Error('No Calendar member uses that address.');
    if (!lookup.ok) throw new Error(retry);
    found = await lookup.json();
  } catch (error) {
    if (signal.aborted || (error instanceof Error && error.message.startsWith('No Calendar member'))) throw error;
    throw new Error(retry);
  }
  if (!row(found) || typeof found.user_id !== 'string' || !accountID.test(found.user_id)) throw new Error(retry);
  const target = found.user_id;
  const [request, holds] = await Promise.all([ownRequest(calendar, signal, [target]), ownAddressHolds(session)]);
  if (!holds) throw new Error("Your address changed after your calendar was set up, so others couldn't open what you share. Nothing was shared.");
  if (!request.Contacts[target]) throw new Error('No Calendar member uses that address.');
  await session.guard();
  const result = await session.shareRequest({ ...request, Target: target, Role: role, Email: email.trim() });
  if (result.mismatch) throw new Error('That address does not match this member\'s encryption identity yet. Nothing was shared.');
  if (result.blocked) return { shared: false, blocked: true, safetyNumber: result.safetyNumber ?? '', member: target, head: result.head ?? '' };
  if (result.downgrade) throw new Error('This member can already edit. To lower their access, change it in the list. Nothing was changed.');
  if (result.full || !result.steps) throw new Error('You can share with up to 50 people from this browser. Nothing was shared.');
  await postSteps(session, result.steps, 'Sharing stopped before it finished. Try again to complete it.');
  return { shared: true, safetyNumber: result.safetyNumber };
}
