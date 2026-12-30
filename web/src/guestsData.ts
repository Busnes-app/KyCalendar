import { ReloadRequired, secureFetch } from './api';
import { ApiError, browserZone, shownText, type Answer, type EventBody, type EventInfo } from './calendarApi';
import { StepConflict, confirmMember, guestContacts, postSteps, readPins, type GuestLookups, type PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { type GuestOperation, type GuestPerson, type GuestResult, type MailPreview, type SealedInvite } from './calendarWasm';
import { parseLocal } from './eventForm';
import { unanswered } from './guestDates';
import { keyChanged, keyChangedText, type ItemSnapshot, type PersonalItem } from './personalItems';

/** Events with guests in a sealed calendar: the browser plans, signs and seals every message, and sends the
 * event and its messages in one request (`PUT …/objects/<name>/guests`). */

export const MAX_GUESTS = 25;

/** Nothing may go to these people as they are now, so nothing was saved and nobody was told. */
export class GuestsRefused extends Error {
  constructor(readonly people: NonNullable<GuestResult['refused']>) {
    super('Nothing was saved and nobody was told.');
  }
}

/** People outside get ordinary mail, which the user has to see first. Nothing was saved and nobody was told. */
export class MailUnseen extends Error {
  constructor(readonly mails: MailPreview[]) {
    super('Look at the mail first.');
  }
}

/** Who has an address: somebody in this organization, somebody in another one on Krotri, or nobody on Krotri. */
export type Reach = 'inside' | 'elsewhere' | 'outside';
/** `mail`: people outside can be told by ordinary mail. `approved`: exactly these mails were seen. */
export type Mailing = { mail?: boolean; approved?: MailPreview[] };

/** `with_mail`: Krotri Mail has it and still tries. `unknown`: the server has nothing about this message any more. */
export type Delivery = { state: 'pending' | 'with_mail' | 'delivered' | 'failed' | 'expired' | 'not_told' | 'unknown'; reason: string };
/** A message from the calendar inbox that waits for the person, or a filed event they haven't answered. */
export interface Waiting {
  key: string;
  kind: 'invitation' | 'answer' | 'closed';
  /** Set for a message still in the inbox. */
  message?: InboxItem;
  outcome?: GuestResult['outcome'];
  /** `left`: signed when it came, but nobody has the organizer's address any more. */
  trust?: GuestResult['trust'] | 'left';
  from?: GuestPerson;
  /** Of one that came by ordinary mail (`trust` is `mail`): see GuestResult. */
  mailFrom?: string;
  current?: boolean;
  answerable?: boolean;
  /** The user's calendars don't have the event it is about. */
  missing?: true;
  organizer?: string;
  timesOnly?: boolean;
  /** The event as the message says it is, or as it is in the calendar. */
  event?: EventInfo;
  guest?: string;
  answer?: string;
  /** The only date of a series that it is about, by its occurrence key; `event` is then that date. */
  date?: string;
  /** An answer from somebody who isn't invited (any more). */
  uninvited?: true;
  /** Something didn't answer while this message was read: the next pass tries again. */
  later?: true;
}
export interface InboxItem { id: string; method: string; uid: string; skeleton: string; envelope_record: string; sealed?: string;
  mail_from?: string; proof?: string; message_id?: string; inbox_key_version?: number; inbox_key_hash?: string; created_at?: string;
  /** Krotri Mail's signature over a part that came by mail; the client core checks it. */
  signed?: { key_version: number; arrived_at: number; signature: string } }
/** `date`: only this date of a series is called off, by its occurrence key. */
export interface GuestChange extends Mailing { body?: EventBody; cancel?: true; date?: string; guests: string[]; notTold: string[] }
/** `date`: the answer is for this date of a series only. `undo`: takes back what a cancellation by mail marked. */
type Reply = { answer?: Answer; remove?: true; undo?: true; quiet?: true; date?: string };

export interface GuestData {
  /** Who has the address. Without `mail` nobody outside this organization is looked for (undefined). */
  known(address: string, mail: boolean): Promise<Reach | undefined>;
  /** What `known` said about an address last. */
  reach(address: string): Reach | undefined;
  /** Saves the user's own event and tells its guests, or calls it off. Returns who has no encryption yet and got the times only. */
  save(event: EventInfo | undefined, calendarID: string, change: GuestChange): Promise<string[]>;
  /** Sends guests the event as it is now once more. */
  remind(event: EventInfo, to: string[], mailing?: Mailing): Promise<string[]>;
  /** Sets what a guest outside answered in some other way, on the user's own event. Nobody is told. */
  setAnswer(event: EventInfo, guest: string, answer: Answer): Promise<void>;
  /** How many calendar mails of the last weeks came by mail only, because Calendar couldn't take them. */
  missed(): Promise<number>;
  /** Takes the user's own cancelled event off the calendar. */
  discard(event: EventInfo): Promise<void>;
  answer(event: EventInfo, reply: Reply): Promise<void>;
  /** What became of the messages about the user's own event, by message ID. */
  deliveries(event: EventInfo): Promise<Map<string, Delivery>>;
  /** Who the people of an event are, by address, with the safety numbers to compare. */
  people(event: EventInfo): Promise<Map<string, GuestPerson>>;
  /** The user compared this person's safety number with them. */
  compared(person: GuestPerson): Promise<void>;
  /** What waits for the user, kept up to date; `watch` returns what ends it. */
  waiting(): readonly Waiting[];
  watch(changed: () => void): () => void;
  /** Reads the inbox: files what needs no decision, and lists the rest. */
  refresh(): Promise<void>;
  /** The user's decision about a message in the inbox. Without a reply it is filed as it is. */
  decide(waiting: Waiting, reply: Reply): Promise<void>;
  dismiss(waiting: Waiting): Promise<void>;
}

/** What the sealed calendar source does for events with guests. */
export interface GuestHost {
  /** The user's own calendars that take events, the default one first. */
  own(): PersonalCalendar[];
  /** It, or as it is now when who has access to it changed since it was opened. */
  current(c: PersonalCalendar): Promise<PersonalCalendar>;
  sync(calendar: PersonalCalendar): Promise<ItemSnapshot>;
  /** The item an event view came from, as last read; refuses an older view. */
  item(event: Pick<EventInfo, 'calendar_id' | 'uid' | 'etag'>): Promise<{ c: PersonalCalendar; item: PersonalItem }>;
  /** Fields of an event as the client core takes them. */
  fields(body: EventBody): object;
  /** An event as the views show it, or one date of it. */
  view(calendarID: string, item: Pick<PersonalItem, 'etag' | 'wire' | 'name'> & NonNullable<GuestResult['event']>, date?: string): EventInfo | undefined;
  conflict(): Error;
  /** The calendar's key isn't the one this page knew: the calendars are listed again. */
  readAgain(): void;
  /** Events changed without the page asking for it. */
  changed(): void;
}

const PROBLEMS: Record<string, string> = {
  too_many_guests: `An event can have up to ${MAX_GUESTS} guests. Nothing was saved.`,
  text_too_long: 'The text is too long to send to guests. Shorten the description, then save again.',
  event_repeats: "This event can't have guests the way it repeats. It must repeat at most once a day and start on one of its own days, each date can last up to 7 days, and at most 500 dates can be left out. Nothing was saved.",
  no_date: "This date isn't part of the event any more. Close and reopen the event.",
  no_guests: 'This event has no guests any more, so there is nobody to tell.',
  not_attendee: "This person isn't invited to the event any more.",
  event_ended: 'This event was cancelled. You can copy it as a new event.',
  not_invited: 'This invitation is for somebody else.',
  not_holders: "This event holds text that isn't from the people of your calendar, so it can't be answered here. You can remove it.",
  guest_outside: 'Only people in your organization can be invited for now. Nothing was saved and nobody was told.',
  guest_inside: 'Somebody you invite by mail is in your organization now. Save again: they get it in their Calendar.',
  not_mailable: "This event can't go to people outside by mail: its time has no time zone. Set one, then save again.",
  mail_off: "This version of Calendar can't send mail to people outside yet. Nothing was saved and nobody was told.",
  no_record: "This invitation can't be answered from your calendar. Answer in the mail itself.",
  invitations_unavailable: "Inviting people isn't available yet. Nothing was saved. You can save without telling them.",
  address_changed: "Your address changed. Events with guests can't be changed or answered until support has helped you. Nothing was saved.",
  quota: 'Your storage is full. Nothing was saved.',
};
const FULL = 'You can know up to 50 people in Calendar, and there is no room for another one. Nothing was saved.';
const UNCLEAR = 'Calendar could not confirm this. Reopen the calendar to check it.';

const segment = encodeURIComponent;
const wait = (ms: number) => new Promise((go) => { setTimeout(go, ms); });
const list = (v: unknown): v is unknown[] => Array.isArray(v);
/** People still invited, by address. */
export const invited = (invite: SealedInvite | undefined) => (invite?.guests ?? []).filter((g) => !g.removed).map((g) => g.address);

export function guestsData(session: CalendarSession, host: GuestHost, pause = 1000): GuestData {
  const signal = session.lifetime.signal;
  const request = (path: string, init: RequestInit = {}) =>
    secureFetch(path, { signal, mode: 'same-origin', redirect: 'error', cache: 'no-store', ...init });

  // One operation at a time: each plans from the pins and the event the one before it left.
  let last: Promise<unknown> = Promise.resolve();
  function alone<T>(work: () => Promise<T>): Promise<T> {
    const next = last.catch(() => undefined).then(work);
    last = next;
    next.catch(() => { ids = undefined; });
    return next;
  }

  // Who has an address is kept for a minute, as the server answers only so many questions in one. Anything
  // that goes wrong drops it: somebody may have left, or have another address now.
  let ids: { since: number; map: Found['ids'] } | undefined;
  function lookups(): Found {
    if (!ids || Date.now() - ids.since > 60_000) ids = { since: Date.now(), map: new Map() };
    return { ids: ids.map, chains: new Map() };
  }

  const reaches = new Map<string, Reach>();
  let asked: { since: number; map: Map<string, Reach> } | undefined;
  /** Who of these addresses, none of them in this organization, is on Krotri: only Krotri Mail knows. */
  async function lookOutside(addresses: string[]): Promise<Map<string, Reach>> {
    if (!asked || Date.now() - asked.since > 60_000) asked = { since: Date.now(), map: new Map() };
    const { map } = asked;
    const open = addresses.filter((a) => !map.has(a));
    for (let i = 0; i < open.length; i += MAX_GUESTS) {
      const response = await request('/api/e2ee/v1/mail/recipients', { method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ recipients: open.slice(i, i + MAX_GUESTS) }) });
      const body = await response.json().catch(() => undefined) as { recipients?: unknown; error?: unknown } | undefined;
      if (!response.ok) throw new ApiError(response.status, 'outside', typeof body?.error === 'string' ? body.error : 'Calendar could not look up that address. Try again.');
      if (!list(body?.recipients)) throw new Error(UNCLEAR);
      for (const r of body.recipients as { address?: unknown; class?: unknown }[]) {
        if (typeof r?.address === 'string') map.set(r.address.toLowerCase(), r.class === 'outside' ? 'outside' : 'elsewhere');
      }
    }
    for (const a of addresses) if (map.has(a)) reaches.set(a, map.get(a)!);
    return map;
  }

  /** Who of `absent`, whom this organization doesn't have, gets ordinary mail. Somebody told by mail before still
   * does while nobody can say more: Krotri Mail decides again when it sends. */
  async function outsiders(absent: string[], item: PersonalItem | undefined, mail: boolean | undefined, told: (address: string) => boolean) {
    const before = absent.filter((a) => item?.meeting?.guests.some((g) => g.told === 'outside' && g.address.toLowerCase() === a));
    const about = absent.filter(told);
    if (!mail || about.length === 0) return before;
    const found = await lookOutside(about).catch((error) => {
      if (signal.aborted || about.some((a) => !before.includes(a))) throw error;
      return new Map<string, Reach>();
    });
    const elsewhere = about.filter((a) => found.get(a) === 'elsewhere');
    if (elsewhere.length > 0) throw new GuestsRefused(elsewhere.map((email) => ({ email, elsewhere: true })));
    return absent.filter((a) => found.get(a) === 'outside' || before.includes(a));
  }

  /** `guestContacts`, asked anew when an answer that was kept leads nowhere: that person has left. */
  async function contactsOf(about: string[], found: Found) {
    const kept = about.some((a) => found.ids.has(a.toLowerCase()));
    try {
      return await guestContacts(about, signal, found);
    } catch (error) {
      if (!kept || signal.aborted) throw error;
      ids = undefined;
      Object.assign(found, { ids: lookups().ids, chains: new Map() });
      return guestContacts(about, signal, found);
    }
  }

  /** Does the work again, once, when another page of this account wrote its pins first. */
  async function again<T>(found: Found, work: () => Promise<T>): Promise<T> {
    try {
      return await work();
    } catch (error) {
      if (!(error instanceof StepConflict)) throw error;
      found.pins = undefined;
      return work();
    }
  }

  /** Runs one operation. `about` is everybody it may concern; only who the server's own directory names for an
   * address counts as that person. */
  async function plan(op: GuestOperation, c: PersonalCalendar, uid: string, item: PersonalItem | undefined, about: string[], input: object, found = lookups(), outside?: Outside) {
    const [{ ids, contacts, absent }, pins] = await Promise.all([contactsOf(about, found), found.pins ??= readPins(signal)]);
    signal.throwIfAborted();
    for (const a of about.map((x) => x.toLowerCase())) if (ids.has(a)) reaches.set(a, 'inside');
    const Outside = outside && await outsiders(absent, item, outside.mail, outside.told);
    const out = await session.guestRequest(op, c.snapshot, { ...(item?.wire ?? { uid, component: 'VEVENT', skeleton: '', sealed: '' }), zone: browserZone() },
      { ...input, Pins: pins, Contacts: contacts, Named: Object.fromEntries(ids), ...(Outside?.length ? { Outside } : {}), ...(item ? { ExpectPartsVersion: item.partsVersion } : {}) });
    const gone = (p: { email: string; account?: string }) => p.account === undefined && absent.includes(p.email.toLowerCase());
    return out.refused ? { ...out, refused: out.refused.map((p) => (gone(p) ? { email: p.email, gone: true as const } : p)) } : out;
  }

  function planned(out: GuestResult): { steps: NonNullable<GuestResult['steps']>; body: string; notSetUp: string[] } {
    if (out.refused) throw new GuestsRefused(out.refused);
    if (out.mail) throw new MailUnseen(out.mail);
    if (out.full) throw new ApiError(422, 'full', FULL);
    if (out.problem) throw new ApiError(422, out.problem, PROBLEMS[out.problem] ?? UNCLEAR);
    if (out.body === undefined) throw new ApiError(0, 'unclear', UNCLEAR);
    return { steps: out.steps ?? [], body: out.body, notSetUp: out.notSetUp ?? [] };
  }

  /** Who has these addresses, by address. */
  async function who(c: PersonalCalendar, item: PersonalItem, about: string[], found = lookups()) {
    const { ids, absent } = await contactsOf(about, found);
    const { people = [] } = await plan('guestPeople', c, item.wire.uid, item, about, {}, found);
    // The address in somebody's identity is only their own word: the directory must name them for it too.
    const known = new Map([...ids].flatMap(([address, id]) => {
      const one = people.find((p) => p.account === id && p.email.toLowerCase() === address);
      return one ? [[address, one] as const] : [];
    }));
    return { known, absent };
  }

  type Sending = { c: PersonalCalendar; name: string; etag?: string; body: string; notSetUp: string[]; unclear?: boolean };
  // A request whose answer was lost. The same change again sends it again, byte for byte: the server
  // then answers as it did, and tells nobody twice.
  let lost: { key: string; sending: Sending } | undefined;
  // Refusals that also settle what became of an earlier try: the server looks for the same request before it
  // gives one, or it is about the bytes themselves. Any other (signed out, no permission, too many requests,
  // changed meanwhile) can come although the earlier try was stored.
  const settles = [400, 409, 413, 422, 507];

  async function send(s: Sending) {
    const path = `/api/e2ee/v1/calendars/${s.c.id}/objects/${s.name}/guests`;
    for (let left = 2; ; left--) {
      const proof = await session.writeProof('PUT', path, { body: s.body, ...(s.etag ? { ifMatch: s.etag } : { ifNoneMatch: '*' }) });
      const response = await request(`/api/e2ee/v1/calendars/${segment(s.c.id)}/objects/${segment(s.name)}/guests`, {
        method: 'PUT', body: s.body,
        headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': proof, ...(s.etag ? { 'If-Match': s.etag } : { 'If-None-Match': '*' }) },
      }).catch((error) => {
        if (signal.aborted || error instanceof ReloadRequired) throw error;
        return undefined;
      });
      if (response?.ok) return;
      if (!response || (response.status >= 500 && response.status !== 507)) {
        s.unclear = true;
        if (left === 0) throw new Error(UNCLEAR);
        await wait(pause);
        continue;
      }
      const why = await response.json().catch(() => undefined) as { code?: unknown; error?: unknown; guests?: unknown } | undefined;
      const code = typeof why?.code === 'string' ? why.code : '';
      if (settles.includes(response.status) && code !== 'uid_conflict') s.unclear = false;
      if (response.status === 412 || code === 'uid_conflict') throw host.conflict();
      if (code === keyChanged) {
        host.readAgain();
        throw new ApiError(response.status, code, keyChangedText);
      }
      const about = list(why?.guests) ? why.guests.filter((g) => typeof g === 'string') : [];
      // Somebody who has left: the page then offers to go on without telling them.
      if (code === 'unknown_recipient' && about.length > 0) throw new GuestsRefused(about.map((email) => ({ email, gone: true })));
      // A limit's own words say when it ends.
      const words = response.status === 429 && typeof why?.error === 'string' ? why.error : PROBLEMS[code] ?? UNCLEAR;
      const who = code === 'guest_outside' && about.length > 0 ? ` Not in it: ${about.map(shownText).join(', ')}.` : '';
      throw new ApiError(response.status, code, words + who);
    }
  }

  async function carryOut(c: PersonalCalendar, name: string, item: PersonalItem | undefined, out: GuestResult, key?: string) {
    const { steps, body, notSetUp } = planned(out);
    await postSteps(session, steps, 'Calendar could not finish this. Nothing was saved. Try again.');
    const sending: Sending = { c, name, etag: item?.etag, body, notSetUp };
    if (key === undefined) await send(sending);
    else {
      signal.throwIfAborted();
      lost = { key, sending };
      await finish(sending);
    }
    return notSetUp;
  }

  async function finish(sending: Sending) {
    try {
      await send(sending);
    } catch (error) {
      if (!sending.unclear) lost = undefined; // nothing was stored
      throw error;
    }
    lost = undefined;
  }

  /** The user's own change: sent again as it was when its answer was lost. */
  async function change(op: GuestOperation, c: PersonalCalendar, item: PersonalItem | undefined, about: string[], input: object, outside?: Outside) {
    const key = JSON.stringify([op, c.id, item?.name, item?.etag, input]);
    if (lost?.key === key) {
      const { sending } = lost;
      await finish(sending);
      return sending.notSetUp;
    }
    const uid = item?.wire.uid ?? crypto.randomUUID();
    const settled = item?.meeting?.mine ? await settle(item.meeting) : {};
    const found = lookups();
    return again(found, async () => carryOut(c, item?.name ?? uid + '.ics', item, await plan(op, c, uid, item, about, { ...input, ...settled }, found, outside), key));
  }

  async function states(ids: string[]) {
    const out = new Map<string, Delivery>();
    if (ids.length === 0) return out;
    const response = await request('/api/e2ee/v1/outbox/states', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ message_ids: ids }),
    });
    const body = response.ok ? await response.json() : undefined;
    if (!list(body?.states)) throw new Error('Calendar could not check who was told.');
    for (const s of body.states) {
      if (ids.includes(s?.message_id) && typeof s.state === 'string') out.set(s.message_id, { state: s.state, reason: typeof s.reason === 'string' ? s.reason : '' });
    }
    return out;
  }
  const messages = (invite: SealedInvite) => invite.guests.filter((g) => g.message_id && !g.delivered).map((g) => g.message_id!);

  // What the server says became of messages goes into the event with the next change.
  async function settle(invite: SealedInvite) {
    const known = [...await states(messages(invite))];
    const of = (...which: string[]) => known.filter(([, d]) => which.includes(d.state)).map(([id]) => id);
    return { Delivered: of('delivered'), Failed: of('failed', 'expired') };
  }

  // ---------- The inbox ----------

  let waiting: readonly Waiting[] = [];
  const watchers = new Set<() => void>();
  function show(next: Waiting[]) {
    if (JSON.stringify(next) === JSON.stringify(waiting)) return;
    waiting = next;
    for (const w of watchers) w();
  }

  async function inbox(): Promise<InboxItem[]> {
    await session.guard();
    // Every page: a colleague's message may wait behind a lot of mail.
    const items: InboxItem[] = [];
    for (let after = ''; ;) {
      const response = await request('/api/e2ee/v1/accounts/me/inbox' + (after && '?after=' + encodeURIComponent(after)));
      const body = response.ok ? await response.json() : undefined;
      if (!list(body?.items)) throw new Error('Calendar could not read your invitations.');
      items.push(...body.items as InboxItem[]);
      if (typeof body.next !== 'string' || !body.next || body.next === after) break; // the same place again: nothing more comes
      after = body.next;
    }
    return items.filter((m) => typeof m?.id === 'string' && typeof m.uid === 'string' && typeof m.skeleton === 'string');
  }

  async function drop(id: string) {
    const path = '/api/e2ee/v1/accounts/me/inbox/';
    const proof = await session.writeProof('DELETE', path + id);
    const response = await request(path + segment(id), { method: 'DELETE', headers: { 'X-Ky-Device-Proof': proof } });
    if (!response.ok && response.status !== 404) throw new Error(UNCLEAR);
  }

  /** What the user's own calendars hold now. */
  async function read() {
    const all = new Map<PersonalCalendar, ItemSnapshot>();
    for (const c of host.own()) all.set(c, await host.sync(c));
    return all;
  }

  /** The event a message is about, among the user's own, and the calendar a new one goes to. */
  function place(uid: string, all: Map<PersonalCalendar, ItemSnapshot>) {
    for (const [c, { items }] of all) {
      for (const item of items.values()) if ((item.wire.uid || item.name) === uid) return { c, item };
    }
    return { c: [...all.keys()].find((c) => !c.readOnly), item: undefined };
  }

  /** Whose word a message is: the organizer of an invitation, or the guest who answers. Nobody in the directory
   * stands behind one that came by mail. */
  function sender(m: InboxItem) {
    if (m.mail_from) return [];
    const field = m.method === 'REPLY' ? 'ATTENDEE' : 'ORGANIZER';
    const unfolded = m.skeleton.replace(/\r?\n[ \t]/g, '');
    const address = new RegExp(`^${field}(?:;(?:[^":\\r\\n]|"[^"\\r\\n]*")*)?:mailto:([^\\s]+)\\r?$`, 'im').exec(unfolded)?.[1];
    return address ? [address] : [];
  }

  // An answer names its own sender, so it is read only from a guest of an event of the user's own: whatever else
  // it names costs no lookup.
  const stranger = (m: InboxItem, item: PersonalItem | undefined) => m.method === 'REPLY' && !m.mail_from
    && !(item?.meeting?.mine && sender(m).some((a) => item.meeting!.guests.some((g) => g.address.toLowerCase() === a.toLowerCase())));

  async function open(m: InboxItem, c: PersonalCalendar, item: PersonalItem | undefined, found: Found): Promise<Waiting> {
    const key = 'inbox/' + m.id;
    const out = await plan('openInboxItem', c, m.uid, item, sender(m), { Inbox: m }, found);
    if (out.problem || !out.kind) return { key, kind: 'closed', message: m, ...(out.problem === 'not_attendee' ? { uninvited: true, event: item && host.view(c.id, item) } : {}) };
    const event = out.event && host.view(c.id, { ...out.event, name: m.id, etag: '', wire: { uid: m.uid, component: 'VEVENT', skeleton: '', sealed: '' } });
    if (out.event && !event) return { key, kind: 'closed', message: m }; // times that no browser can show
    return { key, kind: out.kind, message: m, outcome: out.outcome, trust: out.trust, from: out.from, organizer: shownText(out.organizer ?? ''), timesOnly: out.timesOnly,
      ...(m.mail_from ? { mailFrom: shownText(out.mailFrom ?? ''), current: out.current, answerable: out.answerable, ...(item ? {} : { missing: true }) } : {}),
      event: event || (item && ((out.date && host.view(c.id, item, out.date)) || host.view(c.id, item))), guest: shownText(out.guest ?? ''), answer: out.answer,
      ...(out.date ? { date: out.date } : {}) };
  }

  async function goOn() {
    signal.throwIfAborted();
    await session.guard();
  }

  async function pass() {
    const found = lookups();
    const next: Waiting[] = [];
    let filed = false;
    const messages = await inbox();
    const all = await read();
    for (const m of messages) {
      const { c, item } = place(m.uid, all);
      // Without a calendar that opens there is nowhere to file it, and nothing to compare it with.
      if (!c || c.readOnly || item?.unreadable) continue;
      const closed: Waiting = { key: 'inbox/' + m.id, kind: 'closed', message: m };
      if (m.mail_from && !session.mailCell) { // the settings, which name it, didn't come
        next.push({ ...closed, later: true });
        continue;
      }
      if (stranger(m, item)) {
        next.push(item?.meeting?.mine ? { ...closed, uninvited: true, event: host.view(c.id, item) } : closed);
        continue;
      }
      try {
        const out = await again(found, async () => {
          const planned = await plan('fileInboxItem', c, m.uid, item, sender(m), { Inbox: m, Auto: true }, found);
          if (!planned.drop && planned.body !== undefined) await carryOut(c, item?.name ?? crypto.randomUUID() + '.ics', item, planned);
          return planned;
        });
        if (out.drop) await drop(m.id);
        else if (out.body !== undefined) {
          filed = true;
          if (out.steps?.length) found.pins = undefined;
          all.set(c, await host.sync(c));
        } else next.push(await open(m, c, item, found));
      } catch (error) {
        // One message hides no other, whatever is wrong with it: it waits for the user. Only the end of the session
        // ends the pass.
        await goOn();
        const failed = (e: unknown): Waiting => (refusedByModule(e) ? closed : { ...closed, later: true });
        const refused = error instanceof ApiError || error instanceof GuestsRefused; // by the server: it can still be shown
        next.push(refused ? await open(m, c, item, found).catch(failed) : failed(error));
      }
    }
    // Filed already, and not answered yet.
    for (const [c, { items }] of all) {
      if (c.readOnly) continue; // no answer can be saved until its key is replaced
      const open = [...items.values()].flatMap((item) => {
        const invite = item.meeting;
        if (!invite || invite.mine || invite.ended || item.unreadable || item.origin) return [];
        // The whole event, or the dates of an answered series that were moved since.
        const dates = unanswered(invite.answer) ? [undefined] : (invite.dates ?? []).filter((d) => unanswered(d.answer)).map((d) => d.date);
        return dates.flatMap((date) => {
          const event = host.view(c.id, item, date);
          if (!event || event.cancelled) return [];
          // A series is over after its last date. An all-day event is over at midnight here, not at midnight in UTC.
          const last = event.repeat?.freq && !date ? event.last_end : event.end;
          const end = last === undefined ? Infinity : event.all_day ? parseLocal(last).getTime() : Date.parse(last);
          return end > Date.now() ? [{ key: ['event', c.id, item.name, ...(date ? [date] : [])].join('/'), item, invite, event, ...(date ? { date } : {}) }] : [];
        });
      });
      if (open.length === 0) continue;
      const people = await who(c, open[0].item, open.filter((o) => !o.invite.by_mail).map((o) => o.invite.organizer), found).catch(() => undefined);
      if (!people) { // nobody can say now who sent them: they stay as they were listed
        await goOn();
        const keys = open.map((o) => o.key);
        next.push(...waiting.filter((w) => keys.includes(w.key)));
        continue;
      }
      const { known, absent } = people;
      for (const { key, invite, event, date } of open) {
        const about = { key, event, ...(date ? { date } : {}) };
        if (invite.by_mail) {
          const organizer = shownText(invite.organizer);
          if (invite.answerable) next.push({ ...about, kind: 'invitation', trust: 'mail', organizer, mailFrom: organizer, answerable: true });
          continue;
        }
        const from = known.get(invite.organizer.toLowerCase());
        const theirs = invite.signed_by !== undefined && from?.account === invite.signed_by;
        next.push({ ...about, kind: 'invitation', organizer: shownText(invite.organizer),
          trust: invite.signed_by !== undefined && absent.includes(invite.organizer.toLowerCase()) ? 'left' : 'unconfirmed', ...(theirs ? { from, trust: from.trust } : {}) });
      }
    }
    signal.throwIfAborted();
    show(next);
    if (filed) host.changed();
  }

  // The module's one opaque answer: this message is not one it can open.
  const refusedByModule = (error: unknown) => error instanceof Error && error.message === 'Calendar operation failed';

  const refresh = () => alone(pass);
  // After something was saved: a list that can't be read now is no failure of that.
  const reread = () => refresh().catch(() => undefined);

  // Not while a window is open: filing an answer would make the event in it out of date.
  const look = () => { if (watchers.size > 0 && document.visibilityState === 'visible' && !document.querySelector('dialog[open]')) void refresh().catch(() => undefined); };
  window.addEventListener('focus', look, { signal });
  document.addEventListener('visibilitychange', look, { signal });
  const checks = setInterval(look, 5 * 60_000);
  // Nothing that was read stays once the session is locked or has ended.
  signal.addEventListener('abort', () => {
    clearInterval(checks);
    waiting = [];
    lost = undefined;
    ids = undefined;
    last = Promise.resolve(); // it holds what the last operation answered
  }, { once: true });

  return {
    known: async (address, mail) => {
      const found = lookups(), of = address.toLowerCase();
      const { absent } = await guestContacts([address], signal, found);
      for (const a of absent) found.ids.delete(a); // they may join any moment
      if (absent.length === 0) reaches.set(of, 'inside');
      else if (mail) return (await lookOutside(absent)).get(of);
      return absent.length === 0 ? 'inside' : undefined;
    },
    reach: (address) => reaches.get(address.toLowerCase()),
    save: (event, calendarID, { body, cancel, date, guests, notTold, mail, approved }) => alone(async () => {
      const at = event ? await host.item(event) : undefined;
      const mine = at ? undefined : host.own().find((o) => o.id === calendarID);
      const c = at?.c ?? (mine && await host.current(mine));
      if (!c || c.readOnly) throw new ApiError(403, 'forbidden', 'Only an event in your own calendar can have guests.');
      const fields = body && host.fields(body);
      const before = at?.item.meeting?.guests.map((g) => g.address) ?? [];
      return change('saveGuests', c, at?.item, [...before, ...guests], {
        ...(cancel ? { Cancel: true, ...(date ? { Date: date, Guests: guests } : {}) } : { Guests: guests, ...(at ? { Edit: { fields, scope: 'all',
          ...(body?.scope === 'this' ? { scope: 'this', recurrence_id: body.recurrence_id } : {}) } } : { Fields: fields }) }), NotTold: notTold, ...(approved ? { Approved: approved } : {}) },
      { mail, told: (a) => !notTold.some((n) => n.toLowerCase() === a) });
    }),
    remind: (event, to, { mail, approved } = {}) => alone(async () => {
      const { c, item } = await host.item(event);
      return change('remindGuests', c, item, to, { To: to, ...(approved ? { Approved: approved } : {}) }, { mail, told: () => true });
    }),
    discard: (event) => alone(async () => {
      const { c, item } = await host.item(event);
      await change('discardGuests', c, item, [], {});
    }),
    answer: (event, reply) => alone(async () => {
      const { c, item } = await host.item(event);
      const mailed = item.meeting?.by_mail;
      await change('answerGuests', c, item, mailed && reply.quiet ? [] : [item.meeting?.organizer ?? ''], input(reply), mailed && !reply.quiet ? BY_MAIL : undefined);
      host.changed(); // answered from the list too, with the calendar open behind it
    }).then(reread),
    setAnswer: (event, guest, answer) => alone(async () => {
      const { c, item } = await host.item(event);
      await change('setGuestAnswer', c, item, [], { To: [guest], Answer: answer });
    }),
    missed: async () => {
      if (!session.mailCell) return 0;
      const response = await request('/api/e2ee/v1/mail/missed');
      const body = response.ok ? await response.json() as { missed?: unknown } : undefined;
      return typeof body?.missed === 'number' ? body.missed : 0;
    },
    deliveries: async (event) => states(event.invite?.mine ? messages(event.invite) : []),
    people: (event) => alone(async () => {
      const { c, item } = await host.item(event);
      const invite = item.meeting;
      return (await who(c, item, !invite ? [] : invite.mine ? invited(invite) : [invite.organizer])).known;
    }),
    compared: (person) => alone(() => again(lookups(), () => confirmMember(session, person.account, person.head, { address: person.email, compared: true }))),
    waiting: () => waiting,
    watch(changed) {
      watchers.add(changed);
      return () => { watchers.delete(changed); };
    },
    refresh,
    decide: (w, reply) => alone(async () => {
      const m = w.message!;
      const { c, item } = place(m.uid, await read());
      if (!c || c.readOnly || item?.unreadable) throw new Error(UNCLEAR);
      const found = lookups();
      await again(found, async () => {
        const tells = m.mail_from && (reply.answer || reply.remove) && !reply.quiet;
        const out = await plan('fileInboxItem', c, m.uid, item, tells ? [m.mail_from!] : sender(m),
          { Inbox: m, ...input(reply), ...(w.trust === 'unconfirmed' || w.trust === 'mail' ? { Unconfirmed: true } : {}) }, found, tells ? BY_MAIL : undefined);
        if (out.drop) return drop(m.id);
        // It isn't what was on the screen any more: shown again as it is now.
        if (out.ask || out.beside) throw new Error('This invitation changed. Look at it again, then answer.');
        await carryOut(c, item?.name ?? crypto.randomUUID() + '.ics', item, out);
        host.changed();
      });
    }).finally(reread),
    dismiss: (w) => alone(() => drop(w.message!.id)).then(reread),
  };
}

/** Whether people outside may be told by mail, and who of them is told at all. */
type Outside = { mail?: boolean; told: (address: string) => boolean };
/** An answer to somebody who invited by mail. */
const BY_MAIL: Outside = { mail: true, told: () => true };
/** What one pass over several messages reads only once. */
type Found = GuestLookups & { pins?: ReturnType<typeof readPins> };

const input = ({ answer, remove, undo, quiet, date }: Reply) =>
  ({ ...(date ? { Date: date } : {}), ...(answer ? { Answer: answer } : {}), ...(remove ? { Remove: true } : {}), ...(undo ? { Undo: true } : {}), ...(quiet ? { Quiet: true } : {}) });
