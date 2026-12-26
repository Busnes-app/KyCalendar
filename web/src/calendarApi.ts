import { secureFetch } from './api';
import { names } from './brand';
import type { Origin, SealedInvite } from './calendarWasm';

// SubscriptionInfo marks a read-only calendar mirroring an ICS link; the link itself is never sent.
export interface SubscriptionInfo { host: string; refreshed_at: string | null; checked_at: string | null; error?: string }
export interface CalendarInfo {
  id: string; name: string; color: string; description: string;
  kind: 'personal' | 'group'; role: 'owner' | 'manager' | 'editor' | 'reader';
  components: Component[]; // fixed at creation
  subscription?: SubscriptionInfo;
  // Shared by another person, by address ('' while unknown); never set on the user's own calendar.
  shared_by?: string;
  // Its encryption key must be replaced before anything in it may change.
  due?: true;
}
export type Component = 'VEVENT' | 'VTODO';
// HOLDS are the component sets a calendar can be created with.
export const HOLDS = {
  events: { label: 'Events', components: ['VEVENT'] },
  tasks: { label: 'Tasks', components: ['VTODO'] },
  both: { label: 'Events and tasks', components: ['VEVENT', 'VTODO'] },
} as const satisfies Record<string, { label: string; components: readonly Component[] }>;
export type Holds = keyof typeof HOLDS;
export const holdsOf = (v: string): Holds => (v === 'tasks' || v === 'both' ? v : 'events');
export const canAddEvents = (c: CalendarInfo) => c.role !== 'reader' && !c.subscription && c.components.includes('VEVENT');
/** Where a new event goes until the user picks: a shown calendar of their own. Without one it is '',
 * which the dialog asks about: an event never lands in somebody else's calendar unasked. */
export function defaultTarget(writable: CalendarInfo[], hidden: Set<string>): string {
  const own = writable.filter((c) => c.shared_by === undefined);
  return (own.find((c) => !hidden.has(c.id)) ?? own[0])?.id ?? '';
}
/** Text somebody else may have chosen, without the invisible characters that turn the direction of
 * what follows, so a name can't rearrange the text around it. */
export const shownText = (text: string) => text.replace(/\p{Bidi_Control}/gu, '');
export type Freq = '' | 'daily' | 'weekly' | 'monthly' | 'yearly' | 'custom';
export interface RepeatInfo { freq: Freq; weekdays?: string[] }
export interface EventInfo {
  calendar_id: string; uid: string; recurrence_id?: string; etag: string; title: string;
  location?: string; description?: string; start: string; end: string; series_start: string; series_end: string;
  all_day: boolean; recurring: boolean; override?: boolean; repeat: RepeatInfo; floating?: boolean;
  unknown_zone?: boolean; partial?: boolean; zone?: string; editable: boolean;
  // A changed occurrence's series text (hosted): what an All-events edit or drag starts from.
  series_text?: { title: string; description: string; location: string };
  // The series' own all-day status (hosted), which a changed occurrence's may differ from.
  series_all_day?: boolean;
  // Hosted: a series with guests' own RRULE and when its last date ends (none without end), and the dates of a
  // series that were changed on their own: when each starts now, by occurrence key.
  rule?: string; last_end?: string; changed_dates?: Record<string, string>;
  // A changed occurrence without its series (hosted): edited and deleted as this occurrence only.
  alone?: boolean;
  // Meetings: status is the PARTSTAT; my_status is set only for an invited viewer who is not the organizer.
  organizer?: string; attendees?: Attendee[]; my_status?: string;
  // A sealed event with guests, as the browser opened it (hosted).
  invite?: SealedInvite;
  // Whose a sealed event is when it isn't all from its calendar's people (hosted).
  origin?: Origin;
  // cancelled: STATUS:CANCELLED, such as a meeting its organizer called off, or one date of it.
  cancelled?: boolean;
  // Video meetings: meeting_url is the KyMessages room (Join); meeting is the organizer's switch,
  // on with no meeting_url while the room is pending; meeting_error is KyMessages' refusal code.
  meeting_url?: string; meeting?: boolean; meeting_error?: string;
  // Meeting guests (organizer only): attendees outside the organisation; guests_error is why KyMessages took none.
  guests?: string[]; guests_error?: string;
  files?: { name: string; url: string; type?: string }[]; // KyDrive links (contract I); the description omits their File: lines
  resources?: ResourceRef[]; // rooms and equipment with KyCalendar's answer; not in attendees
}
/** A room or equipment on an event: status is KyCalendar's answer, reason and detail why it declined. */
export interface ResourceRef {
  id: string; name?: string; kind?: 'room' | 'equipment'; location?: string;
  status: 'accepted' | 'pending' | 'declined'; reason?: string; detail?: string;
}
export interface Attendee { email: string; status: string }
export type Answer = 'ACCEPTED' | 'TENTATIVE' | 'DECLINED';
export interface EventBody {
  title: string; location: string; description: string; start: string; end: string; all_day: boolean;
  zone?: string; repeat: RepeatInfo; scope?: 'all' | 'this'; recurrence_id?: string;
  attendees?: string[]; // absent keeps the list; [] removes everyone
  meeting?: boolean; // the video meeting switch; absent keeps it
  files?: { name: string; url: string; type?: string }[]; // absent keeps the file links; [] removes them
  resources?: string[]; // resource IDs; absent keeps them, [] removes them
}

export class ApiError extends Error {
  constructor(public status: number, public code: string, message: string) {
    super(message);
  }
}

const JSON_HEADERS = { 'Content-Type': 'application/json' };

// Resolves to null on a network error so every caller handles one failure path.
const send = (url: string, init?: RequestInit) => secureFetch(url, init).catch(() => null);

async function parse<T>(res: Response | null): Promise<T> {
  if (!res) throw new ApiError(0, 'network', 'The server could not be reached');
  if (res.ok) return (res.status === 204 ? undefined : await res.json()) as T;
  const body = await res.json().catch(() => null);
  throw new ApiError(res.status, body?.code ?? '', body?.error ?? `Request failed (${res.status})`);
}

const eventPath = (ev: Pick<EventInfo, 'calendar_id' | 'uid'>) => `/api/events/${encodeURIComponent(ev.calendar_id)}/${encodeURIComponent(ev.uid)}`;
const ifMatch = (ev: Pick<EventInfo, 'etag'>) => ({ 'If-Match': `"${ev.etag}"` });

export const listCalendars = () => send('/api/calendars').then((r) => parse<CalendarInfo[]>(r));
export const createCalendar = (b: { name: string; color?: string; components?: readonly Component[] }) =>
  send('/api/calendars', { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify(b) }).then((r) => parse<CalendarInfo>(r));
export const patchCalendar = (id: string, b: { name?: string; color?: string }) =>
  send(`/api/calendars/${encodeURIComponent(id)}`, { method: 'PATCH', headers: JSON_HEADERS, body: JSON.stringify(b) }).then((r) => parse<CalendarInfo>(r));
export const deleteCalendar = (id: string) =>
  send(`/api/calendars/${encodeURIComponent(id)}`, { method: 'DELETE' }).then((r) => parse<void>(r));
export const subscribeCalendar = (url: string, name: string, color?: string) =>
  send('/api/subscriptions', { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify({ url, name, color }) }).then((r) => parse<CalendarInfo>(r));
export const updateSubscriptionLink = (id: string, url: string) =>
  send(`/api/subscriptions/${encodeURIComponent(id)}`, { method: 'PATCH', headers: JSON_HEADERS, body: JSON.stringify({ url }) }).then((r) => parse<CalendarInfo>(r));
export const refreshSubscription = (id: string) =>
  send(`/api/calendars/${encodeURIComponent(id)}/refresh`, { method: 'POST' }).then((r) => parse<CalendarInfo>(r));

// ImportResult reports a CSV import: rows added, rows already there, rows not read and why.
export interface ImportResult {
  imported: number; duplicates: number; skipped: { row: number; reason: string }[]; skipped_count: number;
  stopped?: string; // the import ended early; earlier rows stay imported
}
export type DateOrder = 'mdy' | 'dmy';
// MAX_IMPORT_BYTES is the server's request body cap.
export const MAX_IMPORT_BYTES = 1 << 20;
// The file goes up as is, so the server reads its own encoding (classic Outlook writes Windows-1252).
export const importCSV = (calendarId: string, file: Blob, tz: string, dateOrder: DateOrder) =>
  send(`/api/calendars/${encodeURIComponent(calendarId)}/import?${new URLSearchParams({ tz, date_order: dateOrder })}`, {
    method: 'POST', headers: { 'Content-Type': 'text/csv' }, body: file,
  }).then((r) => parse<ImportResult>(r));
// browserDateOrder is the order the browser's locale writes dates in; the server uses it only for
// a file whose dates could be read either way.
export function browserDateOrder(locale?: string): DateOrder {
  const parts = new Intl.DateTimeFormat(locale).formatToParts(new Date(2000, 10, 22));
  const at = (type: string) => parts.findIndex((p) => p.type === type);
  return at('day') < at('month') ? 'dmy' : 'mdy';
}

export function listEvents(start: Date, end: Date, tz: string, ids: string[]) {
  const q = new URLSearchParams({ start: start.toISOString(), end: end.toISOString(), tz });
  if (ids.length) q.set('calendar', ids.join(','));
  return send(`/api/events?${q}`).then((r) => parse<EventInfo[]>(r));
}
export const createEvent = (calendarId: string, b: EventBody) =>
  send(`/api/calendars/${encodeURIComponent(calendarId)}/events`, { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify(b) })
    .then((r) => parse<{ uid: string; etag: string }>(r));
export const updateEvent = (ev: EventInfo, b: EventBody) =>
  send(eventPath(ev), { method: 'PUT', headers: { ...JSON_HEADERS, ...ifMatch(ev) }, body: JSON.stringify(b) })
    .then((r) => parse<{ etag: string }>(r));
export function deleteEvent(ev: EventInfo, scope: 'all' | 'this') {
  const q = new URLSearchParams({ scope });
  if (scope === 'this' && ev.recurrence_id) q.set('recurrence_id', ev.recurrence_id);
  return send(`${eventPath(ev)}?${q}`, { method: 'DELETE', headers: ifMatch(ev) }).then((r) => parse<void>(r));
}
export const rsvp = (calendarId: string, uid: string, etag: string, partstat: Answer, recurrenceId?: string) =>
  send(`${eventPath({ calendar_id: calendarId, uid })}/rsvp`, {
    method: 'POST', headers: { ...JSON_HEADERS, ...ifMatch({ etag }) }, body: JSON.stringify({ partstat, recurrence_id: recurrenceId }),
  }).then((r) => parse<{ etag: string }>(r));

export const browserZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';

/** One organisation member from `GET /api/suite/people`. */
export interface Person { sub: string; name: string; email: string }
// The attendee autocomplete; [] on any failure or malformed answer, so free text still works.
export const searchPeople = (q: string): Promise<Person[]> =>
  fetch(`/api/suite/people?q=${encodeURIComponent(q)}`)
    .then((r) => (r.ok ? r.json() : null))
    .then((b) => (Array.isArray(b?.people) ? b.people.filter((p: Person) => typeof p?.email === 'string' && typeof p?.name === 'string') : []))
    .catch(() => []);

/** Busy times of people on this instance from `GET /api/freebusy`; `unknown` for anyone else. */
export interface Busy { start: string; end: string; tentative?: boolean }
export interface PersonBusy { email: string; unknown?: boolean; busy: Busy[] }
export const freeBusy = (emails: string[], start: Date, end: Date) =>
  send(`/api/freebusy?users=${encodeURIComponent(emails.join(','))}&start=${encodeURIComponent(start.toISOString())}&end=${encodeURIComponent(end.toISOString())}`)
    .then((r) => parse<{ people: PersonBusy[] }>(r))
    .then((b) => (Array.isArray(b?.people) ? b.people : []));

/** Which of these addresses are organisation people (`GET /api/suite/people?email=`); `[]` on any failure. */
export const orgEmails = (emails: string[]): Promise<string[]> =>
  emails.length === 0
    ? Promise.resolve([])
    : fetch(`/api/suite/people?${emails.map((e) => `email=${encodeURIComponent(e)}`).join('&')}`)
        .then((r) => (r.ok ? r.json() : null))
        .then((b) => (Array.isArray(b?.people) ? b.people.map((p: Person) => p?.email).filter((e: unknown): e is string => typeof e === 'string') : []))
        .catch(() => []);

/** KyMessages' link for chatting with an organisation person (`POST /api/suite/chat`); throws `ApiError`. */
export const chatLink = (email: string) =>
  send('/api/suite/chat', { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify({ email }) })
    .then((r) => parse<{ url?: unknown }>(r))
    .then((b) => {
      if (typeof b?.url !== 'string' || !b.url.startsWith('https://')) throw new ApiError(502, 'refused', `${names.chat} refused to open the chat`);
      return b.url;
    });

/** A room or equipment the user may book, from `GET /api/resources`; free over the asked time when one was given. */
export interface Bookable {
  id: string; kind: 'room' | 'equipment'; name: string; location: string; capacity: number; tags: string[];
  approval: 'auto' | 'approvers'; address: string; free?: boolean;
}
export function findResources(start: Date, end: Date, ev?: Pick<EventInfo, 'calendar_id' | 'uid'>) {
  const q = new URLSearchParams({ start: start.toISOString(), end: end.toISOString() });
  if (ev) {
    q.set('calendar', ev.calendar_id);
    q.set('uid', ev.uid);
  }
  return send(`/api/resources?${q}`).then((r) => parse<{ resources: Bookable[] }>(r)).then((b) => b.resources);
}

/** A pending booking as an approver sees it: who, which room and when; never the title. */
export interface RoomRequest {
  id: string; resource_id: string; resource_name: string; organizer: string;
  first: { start: string; end: string }; last: { start: string; end: string }; occurrences: number;
}
export const roomRequests = () => send('/api/resources/requests').then((r) => parse<{ requests: RoomRequest[] }>(r)).then((b) => b.requests);
export const decideRoomRequest = (id: string, decision: 'accept' | 'decline') =>
  send(`/api/resources/requests/${encodeURIComponent(id)}`, { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify({ decision }) }).then((r) => parse<void>(r));
/** A colleague's coarse status from KyMessages (`POST /api/presence`). */
export type PresenceState = 'available' | 'busy' | 'in_a_meeting' | 'away' | 'out_of_office' | 'unknown';
export interface Presence { email: string; state: PresenceState; until?: string }
// At most 50 addresses; organisation people only; `[]` on any failure, so rows still show.
export const presenceOf = (emails: string[]): Promise<Presence[]> =>
  emails.length === 0
    ? Promise.resolve([])
    : send('/api/presence', { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify({ emails: emails.slice(0, 50) }) })
        .then((r) => (r?.ok ? r.json() : null))
        .then((b) => (Array.isArray(b?.people) ? b.people.filter((p: Presence) => typeof p?.email === 'string' && typeof p?.state === 'string') : []))
        .catch(() => []);

/** The user's own status settings, kept by KyMessages (`/api/presence/me`); throws `ApiError`. */
export interface Manual { state: 'available' | 'busy' | 'away'; until: string }
export interface StatusSettings { share: boolean; manual: Manual | null }
export const statusSettings = () => send('/api/presence/me').then((r) => parse<StatusSettings>(r));
export const saveStatusSettings = (b: { share?: boolean; manual?: Manual | null }) =>
  send('/api/presence/me', { method: 'PUT', headers: JSON_HEADERS, body: JSON.stringify(b) }).then((r) => parse<StatusSettings>(r));
