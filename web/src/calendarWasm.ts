import { checkedWasm } from './assetPin';
import { seenGrant, type GrantMark } from './grantMarks';
import { assertWorkerFree } from './hostedWorker';

type Failure = { error: string };
type Result<T> = T | Failure;

export interface CalendarObjectScope {
  org: string;
  calendar: string;
  uid: string;
  version: number;
  sequence: bigint;
}

/** A member whose served key isn't the one this account confirmed. */
/** One occurrence laid out from a readable skeleton: Unix milliseconds when timed, local dates
 * (end exclusive) when all-day. */
export interface Occurrence {
  uid: string; recurrence_id?: string; all_day: boolean; start_ms?: number; end_ms?: number;
  first_date?: string; end_date?: string; floating?: boolean; unknown_zone?: boolean; partial?: boolean;
}

/** An opened item as the forms read it. Events also carry the series' own times, rule and zone,
 * and whether this browser may change them (only objects the holder alone wrote). */
export interface PersonalItemView {
  /** An event with guests, or the mark of one that ended. */
  meeting?: SealedInvite;
  /** Set when not all of it is from its calendar's people. */
  origin?: Origin;
  title: string; notes: string; date: string;
  location?: string; editable?: boolean; repeat?: { freq: string; weekdays: string[] }; zone?: string; unknown_zone?: boolean;
  series_start?: string; series_end?: string; all_day?: boolean;
  // A series with guests: its RRULE, and when its last date ends (none for one without end).
  rule?: string; last_end?: string;
  // Only changed occurrences, without their series: the item's own text is the first one's.
  alone?: boolean;
  // A changed occurrence's own text, its own times where they read, and the end the series gave it, by occurrence key.
  overrides?: Record<string, { title: string; notes: string; location: string;
    start?: string; end?: string; all_day?: boolean; zone?: string; floating?: boolean; was_end?: string; cancelled?: true }>;
  // An imported item's import key (a digest of its source form), kept sealed with it.
  import_key?: string;
  /** A task's fields as the Tasks API answers them (times UTC); absent when it does not read. */
  task?: {
    status: string; completed_at: string; percent: number; priority: number; due: string; start: string;
    duration_min: number; estimate_min: number; tags: string[]; parent: string; rrule: string;
    repeat_from_completion: boolean; habit: boolean; reminders: { before_min?: number; at?: string }[];
    created: string; modified: string;
  } | null;
}
/** Where an item comes from (clientcore.Origin): a visitor booked it, the server added its video link,
 * or whoever wrote it no longer had access. `name` and `email` are the visitor's. */
export interface Origin { booked: boolean; room: boolean; ended: boolean; name?: string; email?: string }
/** What a guest said, and what they said before that no longer counts. */
export interface GuestAnswer { answer?: string; answer_by?: string; answer_is_old?: boolean; earlier?: string; earlier_by?: string }
/** One guest of the account's own event (clientitip.GuestView). On a copy of somebody else's only `address`. */
export interface SealedGuest extends GuestAnswer {
  address: string;
  /** Their answers for single dates, by occurrence key. One without an answer: they were asked again for it. */
  dates?: (GuestAnswer & { date: string })[];
  message_id?: string; delivered?: boolean; times_only?: boolean; removed?: boolean; behind?: '' | 'never' | 'removed' | 'time' | 'text';
  /** How they were told last: in their calendar, or by ordinary mail. */
  told?: 'inside' | 'krotri' | 'outside';
}
/** What an event with guests shows beside its text. `mark` is what stays of one that ended: never shown. */
export interface SealedInvite {
  organizer: string; mine: boolean; ended: boolean; mark: boolean; answer: string; signed_by?: string; guests: SealedGuest[];
  /** On a copy of somebody else's series: this account's answers to single dates that aren't `answer`. */
  dates?: { date: string; answer: string }[];
  /** Somebody outside invited this account by ordinary mail. Krotri Mail takes an answer to them only if `answerable`. */
  by_mail?: true; answerable?: boolean;
  /** Cancelled by mail, the whole event or these dates by occurrence key: the user can take the mark back. */
  undo?: true; undo_dates?: string[];
}
/** The account this browser opened. `email` is the address its own signed identity names. */
export type AccountIdentity = { safetyNumber: string; defaultCalendarID: string; email: string };
/** Somebody as their served identity says. `trust`: seen first, remembered, compared, or another one than remembered. */
export interface GuestPerson { account: string; email: string; safetyNumber: string; head: string; trust: 'new' | 'known' | 'verified' | 'changed';
  /** Set when they were accepted under another address: that one. */
  knownEmail?: string;
  /** Set when somebody else is remembered under this address: comparing the number doesn't settle that. */
  taken?: true }
/** The mail somebody outside would get, word for word. `was_inside`: until now it went to them encrypted. */
export interface MailPreview { address: string; subject: string; text: string; was_inside?: boolean; /** The hash of the attached event. */ event: string }
/** What an answer by mail means (clientitip.Mail…). `offered`: the organizer says whether it counts. */
export type MailAnswerOutcome = 'offered' | 'history' | 'one_date';
export type GuestOperation = 'saveGuests' | 'remindGuests' | 'answerGuests' | 'discardGuests' | 'fileInboxItem' | 'openInboxItem' | 'guestPeople' | 'setGuestAnswer';
/** What a guest operation answers (cmd/calendarwasm guests.go): `steps` go first, in order, then `body` byte for byte. */
export type GuestResult = {
  steps?: ShareStep[]; body?: string; notSetUp?: string[];
  /** `gone`: the server knows nobody with this address any more. `krotri`: it is in another organization. */
  refused?: (GuestPerson | { email: string; account?: undefined; gone?: true; elsewhere?: true })[]; mail?: MailPreview[]; full?: true; problem?: string; ask?: true; drop?: true; beside?: true;
  people?: GuestPerson[];
  /** `mail`: it came by ordinary mail from `mailFrom`. `current`: the answer is about the event as it is. */
  kind?: 'invitation' | 'answer'; trust?: GuestPerson['trust'] | 'unconfirmed' | 'mail'; from?: GuestPerson; mailFrom?: string; current?: boolean; answerable?: boolean;
  outcome?: 'new' | 'update' | 'again' | 'cancel' | 'old' | 'beside' | MailAnswerOutcome; organizer?: string; timesOnly?: boolean; event?: PersonalItemView;
  guest?: string; answer?: string; old?: boolean;
  /** The occurrence key of the only date an answer or a cancellation is for. */
  date?: string;
};
/** A sealed object to PUT, or `delete` when an occurrence delete left nothing: delete the object. */
export type SealedWrite = { skeleton: string; sealed: Uint8Array; delete?: undefined } | { delete: true };

/** One item of an imported file to create: a CSV row's event fields or an .ics object's text. */
/** key (CSV rows) is what the row reads as, to find it already imported; it stays in the browser. */
export interface ImportRow { row: number; uid: string; name: string; component: 'VEVENT' | 'VTODO'; key?: string; fields?: object; ics?: string }
export type ParsedImport = { rows: ImportRow[]; skipped: { row: number; reason: string }[]; refused?: undefined } |
  { refused: 'not_calendar' | 'too_many_rows' | 'too_large' | 'too_complex' };

/** `newEmail`: the address their new key claims, when it isn't the one accepted before (`email`). */
export interface ChangedMember { account: string; email: string; newEmail?: string; safetyNumber: string; head: string }
/** Somebody the user shares a calendar of their own with. `email` is the address accepted for them, '' while
 * none is; `waiting`: they were not given its newest key yet. */
export interface CalendarMember { account: string; email: string; role: string; waiting: boolean }
/** `grant`: the grant record it stores, the newest of that calendar once the server has it. */
export interface ShareStep { path: string; body: string; proof: string; grant?: GrantMark & { calendar: string } }
type NoSteps = { blocked?: true; full?: true; downgrade?: true; mismatch?: true; safetyNumber?: string; head?: string; steps?: undefined };
export type ShareResult = NoSteps | { blocked?: undefined; full?: undefined; downgrade?: undefined; mismatch?: undefined; safetyNumber: string; steps: ShareStep[] };

type GuestExports = Record<GuestOperation, (snapshot: Uint8Array, item: Uint8Array, request: Uint8Array) => Result<GuestResult>>;
interface Exports extends GuestExports {
  enrollmentIdentity(identity: Uint8Array): Result<Uint8Array>;
  enrollmentRequest(scope: Uint8Array, payload: Uint8Array, identity: Uint8Array, wrapped: Uint8Array, cap: Uint8Array): Result<Uint8Array>;
  createPersonalCalendar(input: Uint8Array): Result<{body: string; proof: string}>;
  readPersonalItem(snapshot: Uint8Array, item: Uint8Array): Result<PersonalItemView>;
  lateParts(item: Uint8Array): Result<number[]>;
  newPersonalEvent(snapshot: Uint8Array, item: Uint8Array, fields: Uint8Array): Result<SealedWrite>;
  editPersonalEvent(snapshot: Uint8Array, item: Uint8Array, edit: Uint8Array): Result<SealedWrite>;
  deletePersonalOccurrence(snapshot: Uint8Array, item: Uint8Array, recurrenceID: Uint8Array): Result<SealedWrite>;
  sealPersonalMetadata(snapshot: Uint8Array, name: Uint8Array): Result<Uint8Array>;
  parseImport(file: Uint8Array, zone: Uint8Array, order: Uint8Array): Result<string>;
  sealImportedObject(snapshot: Uint8Array, item: Uint8Array, ics: Uint8Array): Result<SealedWrite>;
  exportBegin(): Result<boolean>;
  exportItem(snapshot: Uint8Array, item: Uint8Array): Result<{ ics: Uint8Array; merged: boolean }>;
  exportEnd(): Result<Uint8Array>;
  newPersonalTask(snapshot: Uint8Array, item: Uint8Array, body: Uint8Array): Result<SealedWrite>;
  editPersonalTask(snapshot: Uint8Array, item: Uint8Array, edit: Uint8Array): Result<SealedWrite>;
  writePersonalItem(snapshot: Uint8Array, item: Uint8Array, draft: Uint8Array): Result<{skeleton: string; sealed: Uint8Array}>;
  personalMetadata(snapshot: Uint8Array): Result<{ name: string; due: boolean; unfinished: boolean; version: number; grant?: GrantMark }>;
  sharedMetadata(snapshot: Uint8Array): Result<SharedMetadata>;
  chainOwner(chain: Uint8Array): Result<string>;
  grantHead(snapshot: Uint8Array): Result<GrantMark | null>;
  shareCalendar(request: Uint8Array): Result<ShareResult>;
  changeAccess(request: Uint8Array): Result<{ steps: ShareStep[] }>;
  calendarMembers(request: Uint8Array): Result<CalendarMember[]>;
  writeProof(request: Uint8Array, body: Uint8Array): Result<string>;
  grantTargets(grants: Uint8Array, chain: Uint8Array): Result<string>;
  loadPins(pins: Uint8Array): Result<boolean>;
  contactStatus(contacts: Uint8Array): Result<ChangedMember[]>;
  newSharedOwner(snapshot: Uint8Array): Result<ChangedMember | null>;
  confirmContact(request: Uint8Array): Result<ConfirmResult>;
  unlockAccount(snapshot: Uint8Array, payload: Uint8Array): Result<AccountIdentity>;
  wipeAccount(): Result<boolean>;
  generate(): Result<{ seed: Uint8Array; publicKey: Uint8Array }>;
  open(seed: Uint8Array, info: Uint8Array, aad: Uint8Array, packet: Uint8Array): Result<Uint8Array>;
  splitObject(ical: Uint8Array): Result<{ skeleton: Uint8Array; base: Uint8Array }>;
  expandSkeleton(skeleton: Uint8Array, window: Uint8Array): Result<string>;
  sealBase(seed: Uint8Array, scope: Uint8Array, base: Uint8Array): Result<Uint8Array>;
  openBase(seed: Uint8Array, scope: Uint8Array, sealed: Uint8Array): Result<Uint8Array>;
  identitySafetyNumber(org: Uint8Array, account: Uint8Array, version: Uint8Array, publicKey: Uint8Array): Result<Uint8Array>;
  newMessageID(): Result<string>;
  bookingAccessHash(token: Uint8Array): Result<string>;
  bookingPrepare(request: Uint8Array): Result<{ hold: string; link: string } | { unavailable: true }>;
  bookingRemail(request: Uint8Array): Result<{ mail: string; mail_key_version: number } | { unavailable: true }>;
}

/** A calendar somebody else shares with this account, as its owner signed it: the name, the
 * owner's address and whether this account may write. `version` is the newest key's. */
export type SharedMetadata = { name: string; owner: string; writable: boolean; due: boolean; version: number; grant?: GrantMark };
/** `mismatch`: another confirmed member already has that address. `full`: too many contacts. */
export type ConfirmResult = { steps?: ShareStep[]; safetyNumber?: string; mismatch?: true; full?: true };

type GoRuntime = { importObject: WebAssembly.Imports; run(instance: WebAssembly.Instance): Promise<void> };
const runtime = globalThis as typeof globalThis & { Go: new () => GoRuntime; calendarWasm?: Exports };

async function start() {
  await assertWorkerFree();
  const { url, pin } = await import('virtual:calendar-wasm');
  await assertWorkerFree();
  const response = await fetch(url, { credentials: 'omit', redirect: 'error' });
  if (!response.ok) throw new Error('Could not load Calendar encryption.');
  const bytes = await checkedWasm(await response.arrayBuffer(), pin);
  await assertWorkerFree();
  const go = new runtime.Go();
  const { instance } = await WebAssembly.instantiate(bytes, go.importObject);
  await assertWorkerFree();
  // Go installs the bindings synchronously on entry and then waits for callbacks.
  void go.run(instance);
  const bindings = runtime.calendarWasm;
  delete runtime.calendarWasm;
  if (!bindings) throw new Error('Calendar encryption did not start.');
  started = bindings;
  return bindings;
}

let loading: Promise<Exports> | undefined;
let started: Exports | undefined;

// Sign-out calls this synchronously, even if storage or the network is unavailable.
export function wipeCalendarAccount() {
  started?.wipeAccount();
}
async function bindings() {
  await assertWorkerFree();
  loading ??= start().catch(error => { loading = undefined; throw error; });
  const wasm = await loading;
  await assertWorkerFree();
  return wasm;
}

export async function loadCalendarWasm(): Promise<void> {
  await bindings();
}

// Recheck worker control even when a caller kept the adapter across navigation
// events. The raw Go exports stay inside this module.
async function invoke<T>(op: (wasm: Exports) => Result<T>): Promise<T> {
  const value = op(await bindings());
  if (isFailure(value)) throw new Error(value.error);
  return value;
}

function isFailure(value: unknown): value is Failure {
  return typeof value === 'object' && value !== null && 'error' in value;
}

const utf8 = new TextEncoder();
const json = (value: object) => utf8.encode(JSON.stringify(value));
/** A calendar's records with the newest grant record this browser saw of it. It is asked for here, inside the
 * call that uses them, so records opened or fetched before a newer one was seen are refused. */
const marked = <T extends object>(calendar: T) => {
  const { ID } = calendar as { ID?: unknown };
  return { ...calendar, SeenGrant: typeof ID === 'string' ? seenGrant(ID) : '' };
};
const jsonOf = (snapshot: object) => json(marked(snapshot));
/** A request about the calendar in its field `at`. */
const jsonWith = (request: object, at: 'Calendar' | 'Shared') => {
  const calendar = (request as Record<string, unknown>)[at];
  return json(typeof calendar === 'object' && calendar ? { ...request, [at]: marked(calendar) } : request);
};
function scopeBytes(scope: CalendarObjectScope): Uint8Array {
  return utf8.encode(JSON.stringify({ ...scope, sequence: scope.sequence.toString() }));
}

export const calendarXWing = {
  generate: () => invoke(wasm => wasm.generate()),
  open: (seed: Uint8Array, info: Uint8Array, aad: Uint8Array, packet: Uint8Array) =>
    invoke(wasm => wasm.open(seed, info, aad, packet)),
};

export const calendarCrypto = {
  createPersonalCalendar: (input: object) => invoke(wasm => wasm.createPersonalCalendar(json(input))),
  readPersonalItem: (snapshot: object, item: object) => invoke(wasm => wasm.readPersonalItem(jsonOf(snapshot), json(item))),
  /** The parts of an item that are new under a key known to be replaced (clientcore.LateParts). */
  lateParts: (item: { Sealed: string; Before: string; Late: number[]; Newest: number }) => invoke(wasm => wasm.lateParts(json(item))),
  writePersonalItem: (snapshot: object, item: object, draft: object) =>
    invoke(wasm => wasm.writePersonalItem(jsonOf(snapshot), json(item), json(draft))),
  newPersonalEvent: (snapshot: object, item: object, fields: object) =>
    invoke(wasm => wasm.newPersonalEvent(jsonOf(snapshot), json(item), json(fields))),
  editPersonalEvent: (snapshot: object, item: object, edit: object) =>
    invoke(wasm => wasm.editPersonalEvent(jsonOf(snapshot), json(item), json(edit))),
  deletePersonalOccurrence: (snapshot: object, item: object, recurrenceID: string) =>
    invoke(wasm => wasm.deletePersonalOccurrence(jsonOf(snapshot), json(item), utf8.encode(recurrenceID))),
  newPersonalTask: (snapshot: object, item: object, body: object) =>
    invoke(wasm => wasm.newPersonalTask(jsonOf(snapshot), json(item), json(body))),
  editPersonalTask: (snapshot: object, item: object, edit: object) =>
    invoke(wasm => wasm.editPersonalTask(jsonOf(snapshot), json(item), json(edit))),
  guests: (op: GuestOperation, snapshot: object, item: object, request: object) =>
    invoke(wasm => wasm[op](jsonOf(snapshot), json(item), json(request))),
  sealPersonalMetadata: (snapshot: object, name: string) => invoke(wasm => wasm.sealPersonalMetadata(jsonOf(snapshot), utf8.encode(name))),
  parseImport: (file: Uint8Array, zone: string, order: string) =>
    invoke(wasm => wasm.parseImport(file, utf8.encode(zone), utf8.encode(order))).then((out) => JSON.parse(out) as ParsedImport),
  sealImportedObject: (snapshot: object, item: object, ics: string) =>
    invoke(wasm => wasm.sealImportedObject(jsonOf(snapshot), json(item), utf8.encode(ics))),
  /** One calendar's .ics: exportBegin, each item in turn (its bytes follow the last one's), then
   * exportEnd for the rest. One calendar at a time. */
  exportBegin: () => invoke(wasm => wasm.exportBegin()),
  exportItem: (snapshot: object, item: object) => invoke(wasm => wasm.exportItem(jsonOf(snapshot), json(item))),
  exportEnd: () => invoke(wasm => wasm.exportEnd()),
  personalMetadata: (snapshot: object) => invoke(wasm => wasm.personalMetadata(jsonOf(snapshot))),
  sharedMetadata: (snapshot: object) => invoke(wasm => wasm.sharedMetadata(jsonOf(snapshot))),
  chainOwner: (chain: string[]) => invoke(wasm => wasm.chainOwner(json(chain))),
  /** The newest grant record that holds of a calendar that didn't open (clientcore.ServedHead). */
  grantHead: (snapshot: object) => invoke(wasm => wasm.grantHead(jsonOf(snapshot))),
  confirmContact: (request: object) => invoke(wasm => wasm.confirmContact(jsonWith(request, 'Shared'))),
  shareCalendar: (request: object) => invoke(wasm => wasm.shareCalendar(jsonWith(request, 'Calendar'))),
  changeAccess: (request: object) => invoke(wasm => wasm.changeAccess(jsonWith(request, 'Calendar'))),
  calendarMembers: (request: object) => invoke(wasm => wasm.calendarMembers(jsonWith(request, 'Calendar'))),
  writeProof: (request: object, body: string) => invoke(wasm => wasm.writeProof(json(request), utf8.encode(body))),
  loadPins: (pins: object[]) => invoke(wasm => wasm.loadPins(json(pins))),
  contactStatus: (contacts: object) => invoke(wasm => wasm.contactStatus(json(contacts))),
  newSharedOwner: (snapshot: object) => invoke(wasm => wasm.newSharedOwner(jsonOf(snapshot))),
  grantTargets: (grants: string[], chain: string[]) => invoke(wasm => wasm.grantTargets(json(grants), json(chain)))
    .then(ids => ids ? ids.split('\n') : []),
  enrollmentIdentity: (identity: Uint8Array) => invoke(wasm => wasm.enrollmentIdentity(identity)),
  enrollmentRequest: (scope: object, payload: Uint8Array, identity: Uint8Array, wrapped: Uint8Array, cap: Uint8Array) =>
    invoke(wasm => wasm.enrollmentRequest(utf8.encode(JSON.stringify(scope)), payload, identity, wrapped, cap)),
  unlockAccount: (snapshot: object, payload: Uint8Array) =>
    invoke(wasm => wasm.unlockAccount(utf8.encode(JSON.stringify(snapshot)), payload)),
  splitObject: (ical: Uint8Array) => invoke(wasm => wasm.splitObject(ical)),
  expandSkeleton: (skeleton: string, from: Date, to: Date, zone: string) =>
    invoke(wasm => wasm.expandSkeleton(utf8.encode(skeleton), json({ from_ms: from.getTime(), to_ms: to.getTime(), zone })))
      .then(out => JSON.parse(out) as Occurrence[]),
  sealBase: (seed: Uint8Array, scope: CalendarObjectScope, base: Uint8Array) =>
    invoke(wasm => wasm.sealBase(seed, scopeBytes(scope), base)),
  openBase: (seed: Uint8Array, scope: CalendarObjectScope, sealed: Uint8Array) =>
    invoke(wasm => wasm.openBase(seed, scopeBytes(scope), sealed)),
  identitySafetyNumber: (org: string, account: string, version: bigint, publicKey: Uint8Array) => {
    if (version < 0n || version > 0xffffffffffffffffn) throw new RangeError('Invalid identity version');
    const encoded = new Uint8Array(8);
    new DataView(encoded.buffer).setBigUint64(0, version);
    return invoke(wasm => wasm.identitySafetyNumber(utf8.encode(org), utf8.encode(account), encoded, publicKey));
  },
  newMessageID: () => invoke(wasm => wasm.newMessageID()),
  bookingAccessHash: (token: string) => invoke(wasm => wasm.bookingAccessHash(utf8.encode(token))),
};

/** The hosted booking page's sealing (EE14). `unavailable` means this release pins no KyPost key
 * for the cell, so nothing can be sealed or sent. */
export const bookingCrypto = {
  prepare: (request: object) => invoke(wasm => wasm.bookingPrepare(utf8.encode(JSON.stringify(request)))),
  remail: (request: object) => invoke(wasm => wasm.bookingRemail(utf8.encode(JSON.stringify(request)))),
};
