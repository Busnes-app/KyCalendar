import type { CalendarSession } from './calendarSession';
import { secureFetch } from './api';
import { calendarCrypto, wipeCalendarAccount, type ChangedMember } from './calendarWasm';
import { openEnvelope, sealEnvelope, type CachedKek } from './ky-ui/keyring';

type Account = { accountID: string; orgID: string; email: string };
type Allowance = { capability: Uint8Array; code: string; pk: string };
const api = '/api/e2ee/v1/accounts/me';

function row(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

function base64(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= 1_400_000;
}

async function get(path: string, signal: AbortSignal): Promise<unknown> {
  const response = await secureFetch(path, { signal, cache: 'no-store', mode: 'same-origin', redirect: 'error' });
  if (!response.ok) throw new Error('Calendar key records are unavailable.');
  return response.json();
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

/** Read enrollment state before any write. A dropped response and a conflict both
 * lead through the committed slot and signed chains; a failed read never restarts setup. */
export async function openCalendarAccount(account: Account, kek: CachedKek, allowance: Allowance | undefined,
    signal: AbortSignal, guard: () => Promise<void>) {
  const ctx = { app: 'kycalendar', orgId: account.orgID, userId: kek.scope[2], purpose: 'slot-seed', keyVersion: kek.key_version };
  const check = async () => { await guard(); signal.throwIfAborted(); };
  await check();
  let slot = await readSlot(signal);
  if (!slot) {
    if (!allowance) throw new Error('Sign in with your encryption key to set up Calendar.');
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
  const payload = await openEnvelope(kek.kek, ctx, slot.wrapped);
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
  // An outside calendar: the server refreshes it from a link and seals each version (EE15).
  subscribed?: true;
  // Set when this browser cannot open the collection's key or name; shown, never opened.
  unreadable?: true;
  // Members of an unreadable collection whose key changed and isn't confirmed yet.
  changedMembers?: ChangedMember[];
  // Somebody else's calendar, shared with this account: who owns it, by the address their verified
  // identity carries ('' while that isn't known).
  shared?: { owner: string };
  // The owner of an unreadable shared calendar, not accepted by this account yet.
  newOwner?: ChangedMember;
  snapshot: {
    ID: string; Chain: string[]; WrapRecord: string; WrappedSeed: string; Metadata: string;
    Grants: string[]; Contacts: Contacts;
  };
};
type Contacts = Record<string, { Bundles: string[]; Devices: string[] }>;

const accountID = /^[A-Za-z0-9_.:@-]{1,128}$/;

/** Fetch members' public chains. The browser verifies them before sealing or pinning. */
type Chains = { Bundles: string[]; Devices: string[] };
// One load shares this cache: a member granted several calendars is fetched once.
type ContactCache = Map<string, Promise<Chains>>;
const contactFetches = 6;

async function readContacts(ids: string[], signal: AbortSignal, cache: ContactCache = new Map()): Promise<Contacts> {
  for (const id of ids) if (!accountID.test(id)) throw new Error('Invalid Calendar member.');
  const contacts: Contacts = {};
  // A few at a time: parallel, without one request per member at once.
  for (let i = 0; i < ids.length; i += contactFetches) {
    await Promise.all(ids.slice(i, i + contactFetches).map(async id => {
      let chains = cache.get(id);
      if (!chains) {
        const base = '/api/e2ee/v1/accounts/' + encodeURIComponent(id) + '/chains/';
        chains = Promise.all([readChain(base + 'bundle', signal), readChain(base + 'device', signal)])
          .then(([Bundles, Devices]) => ({ Bundles, Devices }));
        cache.set(id, chains);
      }
      contacts[id] = await chains;
    }));
  }
  return contacts;
}

async function readSharing(id: string, signal: AbortSignal, extra: string[] = [], cache?: ContactCache) {
  const grants = await readChain('/api/e2ee/v1/calendars/' + encodeURIComponent(id) + '/chains/grant', signal);
  const ids = [...new Set([...await calendarCrypto.grantTargets(grants), ...extra])];
  return { grants, contacts: await readContacts(ids, signal, cache) };
}

/** Whether the server knows `owner` by the address their own signed identity claims. Nobody else
 * vouches for that address, so without this a member could offer a calendar under another's name. */
async function addressBelongs(owner: ChangedMember, signal: AbortSignal) {
  const found = await get('/api/e2ee/v1/accounts/lookup?email=' + encodeURIComponent(owner.email), signal).catch(() => undefined);
  return row(found) && found.user_id === owner.account;
}

export async function personalCalendars(signal: AbortSignal, guard: () => Promise<void>) {
  await guard();
  const [calendars, wraps] = await Promise.all([
    get('/api/e2ee/v1/calendars', signal), get(api + '/wraps', signal),
  ]);
  if (!row(calendars) || !Array.isArray(calendars.calendars) || !row(wraps) || !Array.isArray(wraps.calendar_wraps)) {
    throw new Error('Invalid Calendar collections.');
  }
  const result: PersonalCalendar[] = [];
  const contacts: ContactCache = new Map();
  // Shared collections are opened only with members matching the account's pins, so load the
  // current pins once, the first time a collection has members.
  let pinsLoaded: Promise<unknown> | undefined;
  const vouched = new Map<string, Promise<boolean>>();
  for (const calendar of calendars.calendars) {
    // A group's calendars need the group's own keys, which this browser doesn't hold.
    if (!row(calendar) || calendar.kind !== 'personal' || calendar.archived) continue;
    const shared = calendar.role !== 'owner';
    const id = calendar.id;
    if (typeof id !== 'string' || !id || id === '.' || id === '..' || !Array.isArray(calendar.components) || (!shared && !base64(calendar.sealed_metadata))) throw new Error('Invalid Calendar collection.');
    const components = calendar.components.filter((kind): kind is ItemKind => kind === 'VEVENT' || kind === 'VTODO');
    let members: Contacts = {};
    try {
      const candidates = wraps.calendar_wraps.filter(wrap => row(wrap) && wrap.calendar_id === id && !wrap.former);
      const newest = candidates.sort((a, b) => b.version - a.version)[0];
      // Another person's malformed calendar stays closed; it never keeps this account's own from opening.
      if (!base64(calendar.sealed_metadata)) throw new Error('Calendar name unavailable.');
      if (!newest || !base64(newest.wrap_record) || !base64(newest.wrapped_seed)) throw new Error('Calendar key unavailable.');
      const path = '/api/e2ee/v1/calendars/' + encodeURIComponent(id) + '/chains/';
      let chain: string[], sharing: { grants: string[]; contacts: Contacts };
      if (shared) {
        // Only the owner signs a shared calendar that opens here, so only the owner is fetched.
        const [rows, grants] = await Promise.all([readChain(path + 'calendar', signal), readChain(path + 'grant', signal)]);
        chain = rows;
        sharing = { grants, contacts: await readContacts([await calendarCrypto.chainOwner(rows)], signal, contacts) };
      } else {
        [chain, sharing] = await Promise.all([readChain(path + 'calendar', signal), readSharing(id, signal, [], contacts)]);
      }
      members = sharing.contacts;
      if (Object.keys(sharing.contacts).length > 0) {
        pinsLoaded ??= readPins(signal).then(pins => calendarCrypto.loadPins(pins));
        await pinsLoaded;
      }
      await guard();
      const snapshot = {
        ID: id, Chain: chain, WrapRecord: newest.wrap_record, WrappedSeed: newest.wrapped_seed, Metadata: calendar.sealed_metadata,
        Grants: sharing.grants, Contacts: sharing.contacts,
      };
      const meta = shared ? await calendarCrypto.sharedMetadata(snapshot) : undefined;
      const name = meta ? meta.name : await calendarCrypto.personalMetadata(snapshot);
      result.push({ id, name, snapshot, components,
        readOnly: calendar.rotate_required === true || calendar.subscribed === true || meta?.writable === false,
        ...(meta ? { shared: { owner: meta.owner } } : {}), ...(calendar.subscribed === true ? { subscribed: true as const } : {}) });
    } catch (error) {
      // One collection this browser can't open (a rotation in progress, a damaged record)
      // must not hide the others.
      if (signal.aborted) throw error;
      // A member's unconfirmed key change keeps it closed: say who, so the owner can confirm.
      const known = Object.keys(members).length > 0;
      const changedMembers = known ? await calendarCrypto.contactStatus(members).catch(() => []) : [];
      let newOwner = shared && known ? (await calendarCrypto.newOwners(members).catch(() => []))[0] : undefined;
      if (newOwner) {
        const asked = vouched.get(newOwner.account) ?? addressBelongs(newOwner, signal);
        vouched.set(newOwner.account, asked);
        if (!await asked) newOwner = undefined;
      }
      result.push({ id, name: shared ? 'Shared calendar' : "Calendar that can't be opened here", components, readOnly: true, unreadable: true, changedMembers,
        ...(shared ? { shared: { owner: (newOwner ?? changedMembers[0])?.email ?? '' } } : {}), ...(newOwner ? { newOwner } : {}),
        snapshot: { ID: id, Chain: [], WrapRecord: '', WrappedSeed: '', Metadata: '', Grants: [], Contacts: {} } });
    }
  }
  await guard();
  return result;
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

/** Confirm a member's changed key after the user compared the new safety number with them, or with
 * `first` accept the owner of a calendar shared with this account for the first time. The browser
 * signs the pin and the choice, and posts them in order. */
export async function confirmMember(session: CalendarSession, account: string, head: string, first = false) {
  const signal = session.lifetime.signal;
  await session.guard();
  const [contacts, pins] = await Promise.all([readContacts([account], signal), readPins(signal)]);
  await session.guard();
  // Wasm pins only the head whose number was shown; a different key served now is refused.
  const { steps, mismatch, full } = await session.confirmRequest({ Pins: pins, Account: account, Contact: contacts[account], Head: head, ...(first ? { New: true } : {}) })
    .catch(() => { throw new Error(first ? 'The key shown here is no longer their current one. Reload, then compare the new number.'
      : "This member's key changed again. Reload, compare the new number, then confirm."); });
  if (mismatch) throw new Error('Someone else you know in Calendar already uses that address. Nothing was opened.');
  if (full || !steps) throw new Error('This browser keeps up to 50 people you share with. Nothing was opened.');
  for (const step of steps) {
    await session.guard();
    const response = await secureFetch(step.path, {
      method: 'POST', signal, mode: 'same-origin', redirect: 'error', cache: 'no-store',
      headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': step.proof }, body: step.body,
    });
    if (!response.ok) throw new Error('The confirmation stopped before it finished. Try again.');
  }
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
  const [sharing, pins, chain] = await Promise.all([
    readSharing(calendar.id, signal, [target]), readPins(signal),
    readChain('/api/e2ee/v1/calendars/' + encodeURIComponent(calendar.id) + '/chains/calendar', signal),
  ]);
  await session.guard();
  const result = await session.shareRequest({
    // Grants and contacts travel once, outside the calendar snapshot: the Wasm input is capped.
    Calendar: { ...calendar.snapshot, Chain: chain, Grants: [], Contacts: {} },
    Grants: sharing.grants, Pins: pins, Contacts: sharing.contacts, Target: target, Role: role, Email: email.trim(),
  });
  if (result.mismatch) throw new Error('That address does not match this member\'s encryption identity yet. Nothing was shared.');
  if (result.blocked) return { shared: false, blocked: true, safetyNumber: result.safetyNumber ?? '', member: target, head: result.head ?? '' };
  if (result.downgrade) throw new Error('This member can already edit. Lowering access isn\'t available yet. Nothing was changed.');
  if (result.full || !result.steps) throw new Error('You can share with up to 50 people from this browser. Nothing was shared.');
  for (const step of result.steps) {
    await session.guard();
    const response = await secureFetch(step.path, {
      method: 'POST', signal, mode: 'same-origin', redirect: 'error', cache: 'no-store',
      headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': step.proof }, body: step.body,
    });
    if (!response.ok) throw new Error('Sharing stopped before it finished. Try again to complete it.');
  }
  return { shared: true, safetyNumber: result.safetyNumber };
}
