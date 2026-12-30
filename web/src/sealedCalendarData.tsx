import { useState } from 'react';
import { createPortal } from 'react-dom';
import { KeyRound, Users } from 'lucide-react';
import { ApiError, browserZone, MAX_IMPORT_BYTES, shownText, type CalendarInfo, type Component, type EventBody, type EventInfo, type Freq,
  type ImportResult, type SubscriptionInfo } from './calendarApi';
import type { TasksData } from './tasksData';
import type { Status, Task, TaskBody } from './tasksApi';
import { filterTasks } from './taskFilter';
import type { CalendarData, Late } from './calendarData';
import { closedName, createCollection, finishAccess, listedCalendars, otherCalendars, personalCalendars, type PersonalCalendar } from './calendarAccount';
import type { CalendarSession, SignedMethod } from './calendarSession';
import { seenGrant } from './grantMarks';
import { ReloadRequired, secureFetch } from './api';
import { calendarCrypto, type ImportRow, type Occurrence, type ParsedImport, type PersonalItemView, type SealedWrite } from './calendarWasm';
import { deletePersonalObject, encodeBase64, errorCode, ItemConflict, ItemWriteFailed, keyChanged, keyChangedText, putPersonalObject, syncPersonalItems,
  type ItemSnapshot, type PersonalItem } from './personalItems';
import { wipe, type CalendarExport, type ExportedCalendar } from './calendarExport';
import { Modal } from './components/ui';
import { ShareCalendar } from './pages/ShareCalendar';
import { ConfirmKeyChange } from './pages/ConfirmKeyChange';
import { StopSharing } from './pages/SharedWith';
import { AcceptOwner } from './pages/AcceptOwner';
import { guestParts } from './components/Guests';
import { guestsData } from './guestsData';
import { keyTime } from './guestDates';
import { inTime, sharedCheck, sharedLoads, sharedMost, sharedOpenLimit, sharedReadLimit, sharedWait, sideBySide } from './sideBySide';

// The same cap the calendar routes answer with, so one range never lays out without bound.
const MAX_INSTANCES = 5000;
// What the Wasm module answers when it refuses an input (cmd/calendarwasm bounded).
const WASM_REFUSAL = 'Calendar operation failed';
const ACCESS_CHANGED = "Who has access to this calendar changed, so this wasn't saved. The calendar is being read again; then try once more.";
const EXPAND_BATCH = 32;
const COLORS_KEY = 'kycalendar.calendarColors';
export const UNREADABLE_TITLE = "Can't be opened here";

/** Calendar colours are this browser's choice: the server keeps no plaintext colour. */
export function savedColors(): Record<string, string> {
  try {
    const v = JSON.parse(localStorage.getItem(COLORS_KEY) ?? '{}');
    return v && typeof v === 'object' && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v).filter((e): e is [string, string] => typeof e[1] === 'string' && /^#[0-9a-f]{6}$/i.test(e[1])))
      : {};
  } catch {
    return {};
  }
}

/** A subscribed collection's owner manages it (name, link, refresh); its events stay read-only. A
 * calendar somebody else shares is never the user's to manage: they read it, or edit its events. */
export function toCalendarInfo(c: PersonalCalendar, colors: Record<string, string>, subscription?: SubscriptionInfo): CalendarInfo {
  return {
    id: c.id, name: c.name, color: colors[c.id] ?? '', description: '', kind: 'personal',
    role: c.shared ? (c.readOnly ? 'reader' : 'editor') : c.readOnly && !(c.subscribed && !c.due && !c.unreadable) ? 'reader' : 'owner', components: c.components,
    ...(c.shared ? { shared_by: c.shared.owner } : {}), ...(c.due ? { due: true } : {}),
    ...(c.subscribed && !c.shared ? { subscription: subscription ?? { host: '', refreshed_at: null, checked_at: null } } : {}),
  };
}

const MAX_REPORTED_SKIPS = 100;

/** For JSON.stringify: a collection as it is listed, whatever changed inside it. */
const withoutHead = (key: string, value: unknown) => (key === 'head' ? undefined : value);

/** The server's answer to a subscription route as an ApiError, keeping its own words. */
async function refusal(response: Response, fallback: string) {
  const body = await response.json().catch(() => undefined);
  const message = typeof body?.error === 'string' && body.error ? body.error : fallback;
  return new ApiError(response.status, typeof body?.code === 'string' ? body.code : 'failed', message);
}

export function saveColor(id: string, color: string | undefined) {
  if (color === undefined || !/^#[0-9a-f]{6}$/i.test(color)) return;
  try {
    localStorage.setItem(COLORS_KEY, JSON.stringify({ ...savedColors(), [id]: color }));
  } catch {
    // A browser without storage keeps the default colour.
  }
}

const FREQS: readonly string[] = ['', 'daily', 'weekly', 'monthly', 'yearly', 'custom'];

/** One instance as the views show it. A placeholder keeps its time (the skeleton is readable)
 * but never its content. An event is editable only in a writable calendar and only when this
 * browser wrote all of it (an object another app added parts to stays as it is). */
export function toEventInfo(calendarID: string, item: Omit<PersonalItem, 'partsVersion'>, o: Occurrence, writable = false): EventInfo {
  const start = o.all_day ? o.first_date! : new Date(o.start_ms!).toISOString();
  const end = o.all_day ? o.end_date! : new Date(o.end_ms!).toISOString();
  const freq = (FREQS.includes(item.repeat?.freq ?? '') ? item.repeat?.freq ?? '' : 'custom') as Freq;
  // A changed occurrence shows, and so an edit of it keeps, its own text.
  const invite = item.unreadable ? undefined : item.meeting;
  const own = o.recurrence_id && item.overrides ? item.overrides[o.recurrence_id] : undefined;
  const text = own ?? { title: item.title, notes: item.notes, location: item.location ?? '' };
  return {
    calendar_id: calendarID, uid: item.wire.uid || item.name, recurrence_id: o.recurrence_id, etag: item.etag,
    title: item.unreadable ? UNREADABLE_TITLE : text.title,
    description: item.unreadable ? 'This event can\'t be opened in this browser. It may have been added by another app; it stays as it is.' : text.notes,
    location: item.unreadable ? '' : text.location,
    start, end, series_start: item.series_start ?? start, series_end: item.series_end ?? end, all_day: o.all_day,
    series_all_day: item.series_start ? item.all_day === true : o.all_day,
    recurring: !!o.recurrence_id && !item.alone, repeat: { freq, weekdays: item.repeat?.weekdays ?? [] }, zone: item.zone || undefined,
    floating: o.floating, unknown_zone: o.unknown_zone, partial: o.partial, alone: item.alone || undefined,
    // Somebody else's event is theirs to change, and a cancelled one is over.
    editable: writable && !item.unreadable && item.editable === true && !(invite && (!invite.mine || invite.ended)),
    ...(item.rule ? { rule: item.rule } : {}), ...(item.last_end ? { last_end: item.last_end } : {}),
    ...(!item.unreadable && item.overrides && Object.keys(item.overrides).length > 0
      ? { changed_dates: Object.fromEntries(Object.entries(item.overrides).map(([key, d]) => [key, d.start ?? ''])) } : {}),
    ...(invite ? { invite, cancelled: invite.ended || own?.cancelled === true } : {}),
    ...(item.origin && !item.unreadable ? { origin: item.origin } : {}),
    ...(own && !item.unreadable && !item.alone ? { series_text: { title: item.title, description: item.notes, location: item.location ?? '' } } : {}),
  };
}

/** An event as the event window shows it, without a place among its dates, or one date of it by its occurrence
 * key. Its times come from whoever sent it, and may be none that a browser can show: then there is no view. */
export function eventView(calendarID: string, item: Omit<PersonalItem, 'partsVersion'>, date?: string): EventInfo | undefined {
  const own = date === undefined ? undefined : item.overrides?.[date];
  const allDay = (own ?? item).all_day === true;
  let [start, end] = own ? [Date.parse(own.start ?? ''), Date.parse(own.end ?? '')] : [Date.parse(item.series_start ?? ''), Date.parse(item.series_end ?? '')];
  if (date !== undefined && !own) [start, end] = [keyTime(date, allDay), keyTime(date, allDay) + end - start];
  if (!Number.isFinite(start) || !Number.isFinite(end)) return undefined;
  const day = (ms: number) => new Date(ms).toISOString().slice(0, 10);
  return toEventInfo(calendarID, item, { uid: item.wire.uid, all_day: allDay, recurrence_id: date,
    floating: own ? own.floating : !allDay && !item.zone && !item.date.endsWith('Z') || undefined, unknown_zone: item.unknown_zone,
    ...(allDay ? { first_date: day(start), end_date: day(end) } : { start_ms: start, end_ms: end }) });
}

/** The event form's body as the client core takes it: the fields every event has and nothing a
 * hosted calendar cannot keep (meetings, people, rooms and files need the server to read them). */
export function eventFields(b: EventBody) {
  if ((b.attendees && b.attendees.length) || b.meeting || (b.files && b.files.length) || (b.resources && b.resources.length)) {
    throw new ApiError(422, 'hosted_fields', 'Invitations, meetings, rooms and files are not available in this calendar.');
  }
  return {
    title: b.title, location: b.location, description: b.description, start: b.start, end: b.end, all_day: b.all_day,
    zone: b.zone ?? '', repeat: { freq: b.repeat.freq, ...(b.repeat.weekdays?.length ? { weekdays: b.repeat.weekdays } : {}) },
  };
}

/** How parseImport keys an item already in the calendar, never sent anywhere: an event by all it
 * reads as (a CSV row), an imported item by its sealed import key (an .ics item). */
export function importKeys(item: PersonalItemView) {
  const keys: string[] = [];
  if (item.series_start) {
    keys.push(['csv', item.title, item.location ?? '', item.notes, String(item.all_day ?? false), item.series_start, item.series_end ?? ''].join('\0'));
  }
  if (item.import_key) keys.push('ics\0' + item.import_key);
  return keys;
}

/** One task as the Tasks page shows it. A placeholder keeps what its readable skeleton says
 * (status and due date) and none of its content. */
export function toTask(calendarID: string, item: PersonalItem, writable = false): Task {
  const t = item.task;
  const uid = item.wire.uid || item.name;
  if (item.unreadable || !t) {
    const status = /^STATUS:(.*)$/m.exec(item.wire.skeleton)?.[1]?.trim() as Status | undefined;
    const due = /^DUE;VALUE=DATE:(\d{4})(\d{2})(\d{2})\r?$/m.exec(item.wire.skeleton);
    return { calendar_id: calendarID, uid, etag: item.etag, title: UNREADABLE_TITLE, editable: false,
      status: status && ['NEEDS-ACTION', 'IN-PROCESS', 'COMPLETED', 'CANCELLED'].includes(status) ? status : 'NEEDS-ACTION',
      due: due ? `${due[1]}-${due[2]}-${due[3]}` : undefined };
  }
  const opt = (v: string) => v || undefined;
  return {
    calendar_id: calendarID, uid, etag: item.etag, title: item.title, notes: item.notes, status: t.status as Status,
    completed_at: opt(t.completed_at), percent: t.percent || undefined, priority: t.priority || undefined, due: opt(t.due), start: opt(t.start),
    duration_min: t.duration_min || undefined, estimate_min: t.estimate_min || undefined, tags: t.tags.length ? t.tags : undefined,
    parent: opt(t.parent), rrule: opt(t.rrule), repeat_from_completion: t.repeat_from_completion || undefined, habit: t.habit || undefined,
    reminders: t.reminders.length ? t.reminders : undefined, created: opt(t.created), modified: opt(t.modified),
    editable: writable && item.editable === true, ...(item.origin ? { origin: item.origin } : {}),
  };
}

/** A task change as the client core takes it: nothing a hosted list cannot keep (file links and
 * images live on the server; subtasks need the server's checks across a list). */
export function taskBody(b: TaskBody) {
  const { files, image, parent, ...rest } = b;
  if ((files && files.length) || image || parent !== undefined) {
    throw new ApiError(422, 'hosted_fields', 'Subtasks, files and images are not available in this list.');
  }
  return rest;
}

const conflict = () => new ApiError(412, 'conflict', 'This event changed elsewhere. Close and reopen it to see the latest version.');

/** The hosted calendar and its tasks, over one item cache. */
export type SealedData = CalendarData & {
  tasks: TasksData;
  /** Every calendar and task list this account owns, and nobody else's, opened in this browser for a file. */
  exportAll(page: AbortSignal, onCalendar: (name: string) => void): Promise<CalendarExport>;
};

// One source per session, so the cache outlives the page's remounts (another tab, Settings).
const sources = new WeakMap<CalendarSession, SealedData>();

/** The session's hosted calendar source, made once. What the settings say, `mailCell` and `sharing`, may come later. */
export function sealedCalendarDataFor(session: CalendarSession, mailCell?: string, sharing = false): SealedData {
  if (mailCell) session.mailCell = mailCell;
  if (sharing) session.sharing = true;
  let data = sources.get(session);
  if (!data) sources.set(session, (data = sealedCalendarData(session)));
  return data;
}

/** The hosted calendar: sealed personal collections opened in this browser. Items are cached per
 * collection and brought up to date through its change list, so paging a view fetches only what
 * changed. Once the session is locked or has ended, nothing that was read stays. */
export function sealedCalendarData(session: CalendarSession): SealedData {
  const signal = session.lifetime.signal;
  let collections: PersonalCalendar[] = [];
  // Calendars of others left unopened: more than `sharedMost` are shared with this account.
  let unopened = 0;
  // Set by the first listing: a page opened straight onto Tasks lists the collections itself.
  let listed: Promise<unknown> | undefined;
  // The newest sync per collection (queued one after another) and the last one that succeeded.
  const syncs = new Map<string, Promise<unknown>>();
  const good = new Map<string, ItemSnapshot>();
  const find = (id: string) => collections.find((c) => c.id === id);
  // Calendars of others whose items could not be read last time, are being read for the first time,
  // or hold too much for the range shown; the user's own still show.
  const cut = new WeakSet<EventInfo[]>(); // answers of listEvents that leave out invitations
  const missing = new Set<string>(), reading = new Set<string>(), crowded = new Set<string>();
  // Calendars with an entry that doesn't open, whose keys nobody could be asked for again.
  const unchecked = new Set<string>();
  // The user's own whose unfinished key change was tried since it was last seen done.
  const tried = new Set<string>();
  // The last name each of the user's own calendars showed. A key change nobody was asked about leaves a
  // calendar that was shared without a name, since a member could have sealed it; its row then offers this
  // one, or asks for one when this page never showed it.
  const names = new Map<string, string>();

  const listeners = new Set<(what: Late) => void>();
  const telling = new Set<Late>();
  // Several calendars that arrive together are told once.
  function tell(what: Late) {
    if (telling.has(what)) return;
    telling.add(what);
    setTimeout(() => {
      telling.delete(what);
      if (!signal.aborted) for (const listener of listeners) listener(what);
    }, sharedWait);
  }

  /** Waits a moment for `work` on the calendars of others, so they usually show with the user's own.
   * Slower work goes on, and what it changes after that is told. */
  async function briefly(what: Late, work: (changed: () => void) => Promise<unknown>) {
    let late = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const done = work(() => { if (late) tell(what); });
    done.catch(() => undefined);
    try {
      await Promise.race([done, new Promise((go) => { timer = setTimeout(go, sharedWait); })]);
    } finally {
      clearTimeout(timer);
      late = true;
    }
  }

  // One sync per collection at a time, each from the last good snapshot, so a failed sync costs
  // only itself: the next one still applies a delta. One that still waits its turn serves everybody
  // who asks meanwhile, so a calendar that doesn't answer gathers no queue.
  const waiting = new Map<string, Promise<ItemSnapshot>>();
  // The record each snapshot was opened with.
  const openedWith = new WeakMap<ItemSnapshot, PersonalCalendar>();
  // The newest key each calendar opened with since the page was loaded. One that comes back with an older
  // key stays closed, whatever is or was listed meanwhile.
  const newest = new Map<string, number>();
  const older = (c: PersonalCalendar) => !c.unreadable && (c.keyVersion ?? 0) < (newest.get(c.id) ?? 0);
  function accepted(c: PersonalCalendar): PersonalCalendar {
    if (older(c)) {
      const { due: _due, named: _named, ...row } = c;
      return { ...row, name: closedName(!!c.shared), readOnly: true, unreadable: true };
    }
    if (!c.unreadable && c.keyVersion !== undefined) newest.set(c.id, c.keyVersion);
    if (c.named && !c.shared) names.set(c.id, c.name);
    return c;
  }
  const sameKeys = (a: PersonalCalendar, b: PersonalCalendar) => JSON.stringify(a.snapshot) === JSON.stringify(b.snapshot);
  /** Whether a newer grant record of `c` was seen since it was opened. */
  const overtaken = (c: PersonalCalendar) => (c.mark ?? '') !== seenGrant(c.id);
  /** `c`, or as it is now when who has access to it changed since it was opened. Nothing is sealed in one
   * that can't be read again. */
  async function current(c: PersonalCalendar): Promise<PersonalCalendar> {
    if (!overtaken(c)) return c;
    await reopen(c.id);
    const now = find(c.id);
    if (now && !now.unreadable && !overtaken(now)) return now;
    readAgain();
    throw new ApiError(409, 'access_changed', ACCESS_CHANGED);
  }
  function sync(calendar: PersonalCalendar): Promise<ItemSnapshot> {
    const same = waiting.get(calendar.id);
    if (same) return same;
    const queued = syncs.get(calendar.id)?.catch(() => undefined) ?? Promise.resolve();
    // Nothing is asked or kept of a calendar whose owner stopped sharing it meanwhile.
    const stillShared = () => { if (calendar.shared && !find(calendar.id)) throw new ApiError(404, 'not_found', 'This calendar is no longer shared with you.'); };
    const next = queued.then(async () => {
      waiting.delete(calendar.id);
      const read = async (c: PersonalCalendar, prior?: ItemSnapshot) => {
        stillShared();
        const work = (signal: AbortSignal) => syncPersonalItems(c, session, signal, prior);
        const snapshot = await (c.shared ? inTime(signal, sharedReadLimit, work) : work(signal));
        signal.throwIfAborted();
        stillShared();
        openedWith.set(snapshot, c);
        return snapshot;
      };
      const known = find(calendar.id), prior = good.get(calendar.id), used = known && !known.unreadable ? known : calendar;
      if (used.unreadable || older(used)) throw new ApiError(0, 'closed', "This calendar can't be opened right now.");
      let snapshot = await read(used, prior);
      // The calendar's key may have been replaced since it was listed: then its entries are read again
      // under the keys it has now, before one counts as closed.
      if (unchecked.has(calendar.id) || newlyClosed(snapshot, prior)) {
        if (await reopen(calendar.id)) unchecked.delete(calendar.id);
        else unchecked.add(calendar.id);
        const now = find(calendar.id);
        if (now && !now.unreadable && !sameKeys(now, used)) snapshot = await read(now, snapshot);
      }
      signal.throwIfAborted();
      stillShared();
      good.set(calendar.id, snapshot);
      return snapshot;
    });
    waiting.set(calendar.id, next);
    syncs.set(calendar.id, next);
    return next;
  }

  /** Whether an entry doesn't open that did, or that `prior` didn't try with these keys. */
  function newlyClosed(snapshot: ItemSnapshot, prior?: ItemSnapshot) {
    return [...snapshot.items.values()].some((item) => {
      const was = prior?.items.get(item.name);
      return item.unreadable && !(prior?.keys === snapshot.keys && was?.unreadable && was.seen?.sealed === item.seen?.sealed);
    });
  }

  /** Reads one calendar's keys and chain once more and keeps them, unless a newer listing has. False when
   * they couldn't be asked for; a calendar that doesn't open with them stays as it was, unless a newer grant
   * record was seen since; then, or when it comes back with an older key, it is closed. */
  async function reopen(id: string): Promise<boolean> {
    const n = ++listings, half = find(id)?.shared ? 'theirs' : 'own';
    const work = (signal: AbortSignal) => personalCalendars(signal, () => session.guard(), undefined, id);
    let again: PersonalCalendar | undefined;
    try {
      again = (await (half === 'theirs' ? inTime(signal, sharedOpenLimit, work) : work(signal))).find((c) => c.id === id);
    } catch {
      signal.throwIfAborted();
      return false;
    }
    signal.throwIfAborted();
    if (again?.unanswered) return false;
    const known = find(id);
    const behind = !!known && !known.unreadable && overtaken(known);
    if (known && again && n >= arranged[half] && (again.unreadable ? behind : older(again) ? !known.unreadable : known.unreadable || behind || !sameKeys(known, again))) {
      const row = accepted(again);
      collections = collections.map((c) => (c === known ? row : c));
      tell('calendars');
    }
    return true;
  }

  // Calendars found withdrawn, each with the listing count then: an older listing never brings one back.
  const withdrawn = new Map<string, number>();
  function forget(id: string) {
    for (const kept of [good, syncs, waiting, missing, reading, crowded, unchecked]) kept.delete(id);
  }

  // Asks which calendars are still shared with this account, and takes the others off the screen with
  // all that was read of them. Only the server's own list decides: without one, everything stays.
  let checking = false;
  async function checkShared() {
    // A row without a usable ID has a key of this browser's own, which no list carries.
    const had = collections.filter((c) => c.shared && !c.id.includes('/')).map((c) => c.id);
    if (checking || had.length === 0) return;
    checking = true;
    try {
      await session.guard();
      const listed = await inTime(signal, sharedOpenLimit, listedCalendars);
      await session.guard();
      const gone = had.filter((id) => !listed.has(id));
      if (gone.length === 0) return;
      const n = ++listings;
      for (const id of gone) { withdrawn.set(id, n); forget(id); }
      collections = collections.filter((c) => !gone.includes(c.id));
      tell('calendars');
      tell('items');
    } catch {
      // Asked again on the next focus or in a few minutes.
    } finally {
      checking = false;
    }
  }
  const whenVisible = () => { if (document.visibilityState === 'visible') void checkShared(); };
  window.addEventListener('focus', whenVisible, { signal });
  document.addEventListener('visibilitychange', whenVisible, { signal });
  const checks = setInterval(whenVisible, sharedCheck);
  signal.addEventListener('abort', () => {
    clearInterval(checks);
    for (const kept of [good, syncs, waiting, missing, reading, crowded, unchecked, newest, tried, names]) kept.clear();
    collections = [];
    unopened = 0;
    listed = othersListed = pendingCreate = pendingSubscribe = undefined;
  }, { once: true });

  function RowActions({ calendar, onChanged }: { calendar: CalendarInfo; onChanged: () => void }) {
    const [open, setOpen] = useState(false);
    const c = find(calendar.id);
    if (!c || c.unreadable || c.shared) return null;
    // Whom it is shared with already can be seen and ended whether or not it can be shared with more people.
    const canShare = session.sharing && !c.readOnly;
    if (!canShare && c.snapshot.Grants.length === 0) return null;
    const title = canShare ? `Share ${calendar.name}` : `Sharing of ${calendar.name}`;
    return (
      <>
        <button type="button" className="btn-ghost kc-icon" aria-label={title} title={canShare ? 'Share' : 'Shared with'} onClick={() => setOpen(true)}>
          <Users size={14} aria-hidden="true" />
        </button>
        {open && createPortal(
          <Modal title={title} closable onClose={() => setOpen(false)}>
            <ShareCalendar calendar={c} session={session} canShare={canShare} onMembersChanged={onChanged} />
          </Modal>,
          document.body,
        )}
      </>
    );
  }

  function LostName({ id, was, onChanged }: { id: string; was?: string; onChanged: () => void }) {
    const [busy, setBusy] = useState(false);
    const [error, setError] = useState<string>();
    async function keep(name: string) {
      setBusy(true);
      let failed: string | undefined;
      try { await calendar.patchCalendar!(id, { name }); }
      catch (e) { failed = e instanceof Error ? e.message : 'Could not save the calendar'; }
      if (signal.aborted) return;
      setBusy(false);
      setError(failed);
      if (!failed) onChanged();
    }
    return (
      <div className="kc-sub">
        <span role="status">Its key was replaced and it needs its name again.{was && <> It was “<bdi>{was}</bdi>”.</>}</span>
        {was ? (
          <div className="kc-actions">
            <button type="button" className="btn-secondary btn-sm" disabled={busy} onClick={() => void keep(was)}>Keep this name</button>
          </div>
        ) : (
          <form className="kc-form" onSubmit={(e) => { e.preventDefault(); void keep(String(new FormData(e.currentTarget).get('name')).trim()); }}>
            <label htmlFor={`lost-${id}`}>Name</label>
            <input id={`lost-${id}`} name="name" maxLength={255} required pattern=".*\S.*" />
            <div className="kc-actions"><button type="submit" className="btn-secondary btn-sm" disabled={busy}>Save name</button></div>
          </form>
        )}
        {error && <span role="alert">{error}</span>}
      </div>
    );
  }

  // A collection this browser can't open says so; one kept closed by a member's unconfirmed key
  // change offers the confirmation (the user compares the new safety number first). A calendar from
  // someone new stays closed until the user accepts them.
  function RowNote({ calendar, onChanged }: { calendar: CalendarInfo; onChanged: () => void }) {
    const [open, setOpen] = useState(false);
    const [stopped, setStopped] = useState<string>();
    const c = find(calendar.id);
    if (c?.shared && !c.unreadable && reading.has(c.id) && !good.has(c.id)) return <div className="kc-sub"><span role="status">Still loading…</span></div>;
    if (c?.shared && crowded.has(c.id)) return <div className="kc-sub"><span role="status">Holds too much to show here. Choose a shorter range.</span></div>;
    if (c?.shared && missing.has(c.id)) return <div className="kc-sub"><span role="status">Can't be read right now.{good.has(c.id) ? ' This is how it was last read.' : ''}</span></div>;
    if (c && !c.named && !c.unreadable && !c.shared && !c.due) return <LostName id={c.id} was={names.get(c.id)} onChanged={onChanged} />;
    if (!c?.unreadable) return c?.shared ? <div className="kc-sub"><span>From <bdi>{c.shared.owner}</bdi>{c.due ? ' · view only until its encryption key is replaced' : c.readOnly ? ' · view only' : ''}</span></div>
      : c?.due ? <div className="kc-sub"><span role="status">View only until its new key is saved. Reload the page to try again.</span></div> : null;
    if (c.newOwner) {
      const owner = c.newOwner;
      return (
        <div className="kc-sub">
          <span role="status"><bdi>{owner.email}</bdi> shared this with you.</span>
          <div className="kc-actions">
            <button type="button" className="btn-secondary btn-sm" onClick={() => setOpen(true)}>
              <KeyRound size={12} aria-hidden="true" />
              Review and open
            </button>
          </div>
          {open && createPortal(
            <Modal title="Open a shared calendar" closable onClose={() => setOpen(false)}>
              <AcceptOwner session={session} calendarID={c.id} owner={owner} onAccepted={() => { setOpen(false); onChanged(); }} />
            </Modal>,
            document.body,
          )}
        </div>
      );
    }
    if (c.ownerMoved) return <div className="kc-sub"><span role="status">Can't be opened: its owner set up Calendar with an address that isn't theirs now.</span></div>;
    const changed = c.changedMembers ?? [];
    if (changed.length === 0) return <div className="kc-sub"><span role="status">Can't be opened here right now. Nothing in it was changed.</span></div>;
    return (
      <div className="kc-sub">
        <span role="status">{c.shared ? "Closed until you confirm its owner's new key." : "Closed until you confirm a member's new key."}</span>
        <div className="kc-actions">
          <button type="button" className="btn-secondary btn-sm" onClick={() => setOpen(true)}>
            <KeyRound size={12} aria-hidden="true" />
            Review key change
          </button>
        </div>
        {open && createPortal(
          <Modal title={c.shared ? "The owner's key changed" : "A member's key changed"} closable onClose={() => setOpen(false)}>
            {changed.map((m) => (
              <div key={m.account} className="stack">
                <ConfirmKeyChange session={session} member={m.account} head={m.head} name={shownText(m.email || m.account)}
                  newAddress={m.newEmail} safetyNumber={m.safetyNumber} onConfirmed={() => { setOpen(false); onChanged(); }} />
                {!c.shared && <div><p>Or stop sharing this calendar with them:</p>
                  <StopSharing calendar={c} session={session} account={m.account} who={shownText(m.email || m.account)}
                    onDone={(error) => { setStopped(error); if (!error) setOpen(false); onChanged(); }} /></div>}
              </div>
            ))}
            {stopped && <p role="alert">{stopped}</p>}
          </Modal>,
          document.body,
        )}
      </div>
    );
  }

  function SharedNote() {
    return unopened > 0 ? <p className="kc-hint" role="status">Only {sharedMost} calendars shared with you are opened here; {unopened} more {unopened === 1 ? "isn't" : "aren't"}.</p> : null;
  }

  // Reads the calendars of others side by side and adds what each holds to `out`, in their order. One
  // that can't be read shows as last read, one that `lay` refuses is left out, and its row says so; the
  // rest, and the user's own, still show. One that doesn't answer in a moment shows as last read too,
  // and is told when it has changed. After a failed read the server is asked whether it is still shared.
  async function others<T>(shared: PersonalCalendar[], out: T[], max: number, lay: (c: PersonalCalendar, items: ItemSnapshot['items'], out: T[]) => Promise<void>) {
    if (shared.length === 0) return;
    const seen = (c: PersonalCalendar) => missing.has(c.id) + ' ' + (good.get(c.id)?.token ?? '') + ' ' + (good.get(c.id)?.keys ?? '');
    await briefly('items', (changed) => sideBySide(shared, sharedLoads, async (c) => {
      const before = seen(c);
      reading.add(c.id);
      try {
        await sync(c);
        missing.delete(c.id);
      } catch (error) {
        if (signal.aborted) throw error;
        if (find(c.id)) missing.add(c.id);
        void checkShared();
      } finally {
        reading.delete(c.id);
      }
      if (seen(c) !== before) changed();
    }));
    signal.throwIfAborted();
    for (const c of shared) {
      const snapshot = good.get(c.id);
      if (!snapshot) continue;
      const theirs: T[] = [];
      const fits = await lay(c, snapshot.items, theirs).then(() => out.length + theirs.length <= max, (error) => {
        if (signal.aborted) throw error;
        return false;
      });
      if (!fits) { crowded.add(c.id); continue; }
      crowded.delete(c.id);
      if (!find(c.id)) continue;
      for (const v of theirs) out.push(v);
    }
  }

  // The item an event view came from, as last read; a view older than it is a conflict. For `guests` it may
  // be somebody else's event, or a cancelled one, which no ordinary write changes; to `remove`, one that holds
  // text of others, as long as it has no guests, who are asked about first.
  async function itemOf(ev: Pick<EventInfo, 'calendar_id' | 'uid' | 'etag'>, to: 'change' | 'guests' | 'remove' = 'change') {
    let c = find(ev.calendar_id);
    if (c && !c.unreadable) c = await current(c);
    if (c) await syncs.get(c.id)?.catch(() => undefined);
    const snapshot = c && good.get(c.id);
    const item = snapshot && [...snapshot.items.values()].find((i) => (i.wire.uid || i.name) === ev.uid);
    if (!c || !item) throw new ApiError(404, 'not_found', 'This event is no longer here.');
    const may = item.editable === true || (to === 'guests' ? !!item.meeting : to === 'remove' && !!item.origin && !item.meeting);
    if (item.etag !== ev.etag || item.unreadable || !may || c.readOnly || c.unreadable) throw conflict();
    return { c, item };
  }

  async function write(c: PersonalCalendar, name: string, out: SealedWrite, prior?: PersonalItem) {
    try {
      if (out.delete) await deletePersonalObject(c, session, signal, prior!);
      else await putPersonalObject(c, session, signal, name, out, prior);
    } catch (error) {
      if (error instanceof ItemWriteFailed && error.code === keyChanged) readAgain();
      throw error instanceof ItemConflict ? conflict() : error;
    }
  }

  // A key this page didn't know was refused: the page lists the calendars again, with their keys.
  function readAgain() {
    tell('calendars');
    tell('items');
  }

  /** Finishes what an interrupted stop or share left open in the user's own calendars, once each. Refused, one
   * stays as it is: another tab may have finished it, which the next listing shows. */
  async function finishOpen() {
    for (const c of collections) if (!c.shared && !c.unreadable && !c.unfinished) tried.delete(c.id);
    const open = collections.filter((c) => c.unfinished && !c.unreadable && !tried.has(c.id));
    for (const c of open) tried.add(c.id);
    for (const c of open) await finishAccess(session, c).catch(() => signal.throwIfAborted());
    if (open.length > 0) readAgain();
  }

  // A create whose answer was lost, or was a server or proxy error (5xx), may have been stored. The same entry
  // is then sent again under the same UID, so a retry never adds it twice. "Exists" means it was saved only when
  // the object there opens and is, byte for byte, one of those sent: every field the person entered is in them.
  type Sent = { skeleton: string; sealed: string };
  let pendingCreate: { key: string; uid: string; sent: Sent[] } | undefined;
  async function landed(c: PersonalCalendar, uid: string, sent: Sent[]) {
    const item = (await sync(c)).items.get(uid + '.ics');
    return !!item && !item.unreadable && item.wire.uid === uid
      && sent.some((s) => s.skeleton === item.wire.skeleton && s.sealed === item.wire.sealed);
  }

  // Creates an object under a fresh UID, or under the one of an earlier try that may have been stored.
  async function create(c: PersonalCalendar, kind: Component, fields: object, seal: (uid: string) => Promise<SealedWrite>) {
    const key = JSON.stringify([c.id, kind, fields]);
    const earlier = pendingCreate?.key === key ? pendingCreate : undefined;
    const uid = earlier?.uid ?? crypto.randomUUID();
    await session.guard(true);
    const out = await seal(uid);
    if (out.delete) throw new Error('Calendar operation failed');
    const pending = { key, uid, sent: [...earlier?.sent ?? [], { skeleton: out.skeleton, sealed: encodeBase64(out.sealed) }] };
    pendingCreate = undefined;
    try {
      await write(c, uid + '.ics', out);
    } catch (error) {
      if (signal.aborted) throw error; // nothing of it is kept past the lock
      const status = error instanceof ApiError || error instanceof ItemWriteFailed ? error.status : 0;
      if (earlier && status === 412) {
        // Checking can fail too; until it answers, the next try still names this object.
        pendingCreate = pending;
        const there = await landed(c, uid, pending.sent);
        signal.throwIfAborted();
        pendingCreate = undefined;
        if (there) return uid;
      } else if (earlier || status === 0 || status >= 500) {
        // A refusal says that this try wasn't stored, and nothing about an earlier one.
        pendingCreate = pending;
      }
      throw error;
    }
    return uid;
  }

  async function writable(id: string, kind: Component) {
    // A calendar made since the list was read (an import's new calendar) is read in first.
    if (!find(id)) await calendar.listCalendars();
    let c = find(id);
    if (c && !c.readOnly && !c.unreadable) c = await current(c);
    if (!c || c.readOnly || c.unreadable || !c.components.includes(kind)) throw new ApiError(403, 'forbidden', 'This calendar is read-only.');
    return c;
  }

  let pendingSubscribe: { id: string; name: string } | undefined;

  async function subscriptionRoute(path: string, method: SignedMethod, content?: object) {
    const body = content && JSON.stringify(content);
    const proof = await session.writeProof(method, decodeURIComponent(path), { body });
    return secureFetch(path, {
      method, signal, mode: 'same-origin', redirect: 'error', cache: 'no-store',
      headers: { 'X-Ky-Device-Proof': proof, ...(body ? { 'Content-Type': 'application/json' } : {}) }, body,
    });
  }

  function subscribedCollection(id: string) {
    const c = find(id);
    if (!c || !c.subscribed || c.unreadable) throw new ApiError(404, 'not_found', 'No such subscription');
    return c;
  }

  // The server's view carries the link's host and refresh times; the name stays this browser's.
  function subscribed(id: string, name: string, view: unknown, color?: string): CalendarInfo {
    const sub = (view as { subscription?: SubscriptionInfo } | null)?.subscription;
    const colors = savedColors();
    return {
      id, name, color: color ?? colors[id] ?? '', description: '', kind: 'personal', role: 'owner', components: ['VEVENT'],
      subscription: sub && typeof sub.host === 'string' ? sub : { host: '', refreshed_at: null, checked_at: null },
    };
  }

  // Each subscribed collection's link host, refresh times and last error, as the server lists them.
  async function subscriptions() {
    const out = new Map<string, SubscriptionInfo>();
    try {
      await session.guard();
      const response = await secureFetch('/api/calendars', { signal, mode: 'same-origin', redirect: 'error', cache: 'no-store' });
      const list: unknown = response.ok ? await response.json() : [];
      for (const v of Array.isArray(list) ? list : []) {
        const sub = v?.subscription;
        if (typeof v?.id === 'string' && sub && typeof sub.host === 'string') out.set(v.id, sub);
      }
    } catch (error) {
      if (signal.aborted) throw error;
      // The calendars still show; only the link's status is missing.
    }
    return out;
  }

  const parses = new WeakMap<Blob, { key: string; result: Promise<ParsedImport & { refused?: undefined }> }>();
  function parsed(file: Blob, zone: string, order: string) {
    const key = zone + ' ' + order;
    let entry = parses.get(file);
    if (!entry || entry.key !== key) {
      entry = { key, result: (async () => {
        if (file.size > MAX_IMPORT_BYTES) throw new ApiError(413, 'too_large', 'The file is too large; the limit is 1 MiB');
        const out = await calendarCrypto.parseImport(new Uint8Array(await file.arrayBuffer()), zone, order);
        if (out.refused === 'too_many_rows') throw new ApiError(422, 'too_many_rows', 'The file has more than 5000 rows');
        if (out.refused === 'too_large') throw new ApiError(413, 'too_large', 'The file makes too many large items to import here');
        if (out.refused === 'too_complex') throw new ApiError(422, 'too_complex', 'The file has too many repeating events to check here; import it in smaller parts');
        if (out.refused) {
          throw new ApiError(422, 'not_calendar', 'This is not a calendar file: it needs to be an .ics file, or an Outlook or Google Calendar CSV with Subject and Start Date columns, with at least one event');
        }
        return out;
      })() };
      parses.set(file, entry);
      entry.result.catch(() => parses.delete(file));
    }
    return entry.result;
  }

  // One item of an import: added, already there (the same UID, or for a CSV row an event that
  // reads the same: its key, kept in this browser), or skipped with a reason. A full store or a
  // failed save stops the import, and what was added stays.
  async function importRow(c: PersonalCalendar, row: ImportRow, out: ImportResult, skips: { row: number; reason: string }[], seals: { ok: number; refused: number }, have: Set<string>) {
    if (row.key !== undefined && have.has(row.key)) {
      out.duplicates++;
      return '';
    }
    if (!c.components.includes(row.component)) {
      skips.push({ row: row.row, reason: row.component === 'VTODO' ? 'it is a task; this calendar holds events' : 'this calendar holds tasks' });
      return '';
    }
    let sealedRow: SealedWrite;
    try {
      const item = { uid: row.uid, component: row.component };
      sealedRow = row.fields ? await calendarCrypto.newPersonalEvent(c.snapshot, item, row.fields)
        : await calendarCrypto.sealImportedObject(c.snapshot, item, row.ics ?? '');
    } catch (error) {
      // The module refuses one row with its opaque answer; anything else (the module, the
      // session, an abort) is not this row's fault and stops the import.
      if (signal.aborted) throw error;
      if (!(error instanceof Error) || error.message !== WASM_REFUSAL) return 'this browser could not seal it. Reload the page and import the file again';
      // Then every row is refused, whatever it holds.
      if (overtaken(c)) {
        readAgain();
        return 'who has access to this calendar changed. Import the file again to finish; rows already imported are not duplicated';
      }
      seals.refused++;
      skips.push({ row: row.row, reason: 'it could not be read as an event' });
      return '';
    }
    if (sealedRow.delete) return 'the item could not be sealed';
    seals.ok++;
    try {
      await putPersonalObject(c, session, signal, row.name, sealedRow);
      out.imported++;
      if (row.key !== undefined) have.add(row.key);
    } catch (error) {
      // The same name already there (412), or the same UID under another name (409).
      if (error instanceof ItemConflict || (error instanceof ItemWriteFailed && error.code === 'uid_conflict')) {
        out.duplicates++;
        if (row.key !== undefined) have.add(row.key);
        return '';
      }
      if (error instanceof ItemWriteFailed && (error.status === 413 || error.status === 422)) {
        skips.push({ row: row.row, reason: error.status === 413 ? 'it is too large' : 'the calendar refused it' });
        return '';
      }
      if (signal.aborted) throw error;
      if (error instanceof ReloadRequired) return 'Calendar was updated. Reload this page and import the file again to finish; rows already imported are not duplicated';
      if (error instanceof ItemWriteFailed && error.code === keyChanged) readAgain();
      if (error instanceof ItemWriteFailed && error.status === 507) return 'your storage is full. Rows already imported stay';
      return 'Calendar could not confirm the save. Import the file again to finish; rows already imported are not duplicated';
    }
    return '';
  }

  // Listings can overtake each other: each half of the list is the newest listing's that has it.
  let listings = 0;
  let othersListed: Promise<unknown> | undefined;
  const arranged = { own: 0, theirs: 0 };
  function arrange(half: 'own' | 'theirs', listing: number, rows: PersonalCalendar[]) {
    if (signal.aborted || listing < arranged[half]) return;
    arranged[half] = listing;
    if (half === 'theirs') {
      rows = rows.filter((c) => listing > (withdrawn.get(c.id) ?? 0));
      for (const c of collections) if (c.shared && !rows.some((r) => r.id === c.id)) forget(c.id);
    }
    rows = rows.map(accepted);
    // The default calendar lists first, so it shows the accent like a self-hosted default. Calendars of
    // others come last.
    const first = session.identity?.defaultCalendarID;
    const rank = (c: PersonalCalendar) => (c.id === first ? 0 : c.shared ? 2 : 1);
    collections = [...collections.filter((c) => !!c.shared === (half === 'own')), ...rows].sort((a, b) => rank(a) - rank(b));
  }

  const calendar: CalendarData = {
    async listCalendars() {
      const n = ++listings;
      let ownListed = () => {};
      const own = new Promise<void>((go) => { ownListed = go; });
      const all = othersListed = personalCalendars(signal, () => session.guard(), (rows, over) => {
        arrange('own', n, rows);
        if (n >= arranged.theirs) unopened = over;
        ownListed();
      });
      // The user's own calendars never wait for one of somebody else's.
      await (listed = Promise.race([own, all]).then(() => briefly('calendars', async (changed) => {
        const rows = await all;
        const before = JSON.stringify(collections, withoutHead);
        arrange('own', n, rows.filter((c) => !c.shared));
        arrange('theirs', n, rows.filter((c) => c.shared));
        if (JSON.stringify(collections, withoutHead) !== before) changed();
      })));
      void finishOpen().catch(() => undefined); // only the end of the session throws
      const colors = savedColors();
      const subs = collections.some((c) => c.subscribed && !c.shared) ? await subscriptions() : new Map<string, SubscriptionInfo>();
      return collections.map((c) => toCalendarInfo(c, colors, subs.get(c.id)));
    },
    cutShort: (events) => cut.has(events),
    async listEvents(start, end, tz, ids) {
      signal.throwIfAborted();
      const out: EventInfo[] = [];
      let laidOut = 0, failed = 0;
      // Lays out `events` until they are done, or until the next one's dates don't fit beside `kept`.
      const layItems = async (c: PersonalCalendar, events: PersonalItem[], out: EventInfo[], kept = 0) => {
        // Each Wasm call waits on the browser's service-worker check, so a batch overlaps those
        // waits; results still land in item order.
        for (let i = 0; i < events.length; i += EXPAND_BATCH) {
          const batch = events.slice(i, i + EXPAND_BATCH);
          // A skeleton that doesn't lay out (a damaged record) has no time to show it at.
          const expanded = await Promise.all(batch.map((item) => calendarCrypto.expandSkeleton(item.wire.skeleton, start, end, tz)
            .then((o) => { laidOut++; return o; }, () => { failed++; return []; })));
          for (const [k, item] of batch.entries()) {
            if (kept + out.length + expanded[k].length > MAX_INSTANCES) return false;
            for (const o of expanded[k]) out.push(toEventInfo(c.id, item, o, !c.readOnly));
          }
        }
        return true;
      };
      const eventsOf = (items: ItemSnapshot['items']) => [...items.values()].filter((item) => item.wire.component === 'VEVENT' && item.wire.skeleton && !item.meeting?.mark);
      const tooMany = () => new ApiError(422, 'too_many_instances', 'Too many events in this range; choose a shorter range');
      const lay = async (c: PersonalCalendar, items: ItemSnapshot['items'], out: EventInfo[]) => {
        if (!await layItems(c, eventsOf(items), out)) throw tooMany();
      };
      const shown = ids.map(find).filter((c) => c && !c.unreadable && c.components.includes('VEVENT')) as PersonalCalendar[];
      // The user's own events come first and must all fit. What they answered follows, then the calendars
      // shared with them, and last what others invited them to, as far as there is room: nobody can fill
      // the calendar by inviting.
      const invited: [PersonalCalendar, PersonalItem][] = [];
      for (const c of shown.filter((c) => !c.shared)) {
        const own: PersonalItem[] = [];
        for (const item of eventsOf((await sync(c)).items)) {
          if (item.meeting && !item.meeting.mine) invited.push([c, item]);
          else own.push(item);
        }
        if (!await layItems(c, own, out)) throw tooMany();
      }
      const answered = ([, item]: [PersonalCalendar, PersonalItem]) => ['ACCEPTED', 'TENTATIVE'].includes(item.meeting?.answer ?? '');
      let all = true;
      const layInvited = async (some: typeof invited) => {
        for (const c of new Set(some.map(([c]) => c))) {
          const events: EventInfo[] = [];
          all = all && await layItems(c, some.filter(([of]) => of === c).map(([, item]) => item), events, out.length);
          out.push(...events);
        }
      };
      await layInvited(invited.filter(answered));
      const mine = [failed, laidOut]; // what somebody else's calendar holds says nothing about the fault below
      await others(shown.filter((c) => c.shared), out, MAX_INSTANCES, lay);
      [failed, laidOut] = mine;
      await layInvited(invited.filter((i) => !answered(i)));
      if (!all) cut.add(out);
      const damaged = failed > 0 && laidOut === 0;
      // When nothing lays out the fault is not one record's (the zone, the engine): say so rather
      // than show an empty calendar.
      if (damaged) throw new ApiError(0, 'layout_failed', "Events couldn't be shown in this browser. Reload the page to try again.");
      await session.guard();
      return out;
    },
    async createEvent(calendarID, body) {
      const c = await writable(calendarID, 'VEVENT');
      const fields = eventFields(body);
      const uid = await create(c, 'VEVENT', fields, (uid) => calendarCrypto.newPersonalEvent(c.snapshot, { uid, component: 'VEVENT' }, fields));
      return { uid, etag: '' };
    },
    async updateEvent(ev, body) {
      const { c, item } = await itemOf(ev);
      const edit = { fields: eventFields(body), scope: body.scope ?? 'all', ...(body.scope === 'this' && body.recurrence_id ? { recurrence_id: body.recurrence_id } : {}) };
      await session.guard(true);
      await write(c, item.name, await calendarCrypto.editPersonalEvent(c.snapshot, item.wire, edit), item);
      return { etag: '' };
    },
    async deleteEvent(ev, scope) {
      const occurrence = scope === 'this' && ev.recurrence_id;
      const { c, item } = await itemOf(ev, occurrence ? 'change' : 'remove');
      await session.guard(true);
      const out: SealedWrite = occurrence
        ? await calendarCrypto.deletePersonalOccurrence(c.snapshot, item.wire, occurrence)
        : { delete: true };
      await write(c, item.name, out, item);
    },
    async createCalendar(b) {
      const kinds = b.components ?? ['VEVENT'];
      if (kinds.length !== 1) throw new ApiError(422, 'one_component', 'A calendar here holds events or tasks, not both.');
      const id = crypto.randomUUID();
      await createCollection(session, id, b.name, kinds[0]);
      saveColor(id, b.color);
      return { id, name: b.name, color: b.color ?? '', description: '', kind: 'personal', role: 'owner', components: [kinds[0]] };
    },
    async patchCalendar(id, b) {
      let c = find(id);
      if (!c || c.unreadable) throw new ApiError(404, 'not_found', 'This calendar is no longer here.');
      if (b.name !== undefined && b.name !== c.name) {
        // Only its owner names a calendar, whatever somebody else may do in it.
        const fixed = (x: PersonalCalendar) => x.shared || x.due || (x.readOnly && !x.subscribed);
        if (!fixed(c)) c = await current(c);
        if (fixed(c)) throw new ApiError(403, 'forbidden', 'This calendar is read-only.');
        await session.guard(true);
        const meta = await calendarCrypto.sealPersonalMetadata(c.snapshot, b.name);
        const body = JSON.stringify({ sealed_metadata: encodeBase64(meta) });
        const proof = await session.writeProof('PUT', '/api/e2ee/v1/calendars/' + id + '/metadata', { body });
        const response = await secureFetch('/api/e2ee/v1/calendars/' + encodeURIComponent(id) + '/metadata', {
          method: 'PUT', signal, mode: 'same-origin', redirect: 'error', cache: 'no-store',
          headers: { 'Content-Type': 'application/json', 'X-Ky-Device-Proof': proof }, body,
        });
        if (!response.ok && await errorCode(response) === keyChanged) {
          readAgain();
          throw new ApiError(409, keyChanged, keyChangedText);
        }
        if (!response.ok) throw new ApiError(response.status, 'rename_failed', 'Calendar could not confirm the new name. Reopen the calendar to check it.');
      }
      saveColor(id, b.color);
      return toCalendarInfo({ ...c, name: b.name ?? c.name }, savedColors());
    },
    // An outside calendar is an owner-signed collection with a sealed name; the server is then
    // given only its ID and the link (hosted P6). A link that fails to load leaves the new
    // calendar empty: trying again with the same name reuses it.
    async subscribeCalendar(url, name, color) {
      // Reused whether or not a listing has picked it up since, unless it has become a subscription.
      let id = pendingSubscribe?.name === name && !find(pendingSubscribe.id)?.subscribed ? pendingSubscribe.id : undefined;
      if (!id) {
        id = crypto.randomUUID();
        await createCollection(session, id, name, 'VEVENT', true);
        signal.throwIfAborted();
        pendingSubscribe = { id, name };
      }
      saveColor(id, color);
      const response = await subscriptionRoute('/api/subscriptions', 'POST', { calendar_id: id, url });
      if (!response.ok) {
        const error = await refusal(response, 'Could not load the link');
        throw new ApiError(error.status, error.code, `${error.message.replace(/\.$/, '')}. The calendar “${name}” was created and stays empty until a link loads.`);
      }
      pendingSubscribe = undefined;
      return subscribed(id, name, await response.json(), color);
    },
    async updateSubscriptionLink(id, url) {
      const c = subscribedCollection(id);
      const response = await subscriptionRoute('/api/subscriptions/' + encodeURIComponent(id), 'PATCH', { url });
      if (!response.ok) throw await refusal(response, 'Could not load the link');
      return subscribed(id, c.name, await response.json());
    },
    async unsubscribeCalendar(id) {
      const c = find(id);
      if (!c?.subscribed || c.shared) throw new ApiError(404, 'not_found', 'No such subscription');
      const response = await subscriptionRoute('/api/subscriptions/' + encodeURIComponent(id), 'DELETE');
      // Gone already: another tab removed it.
      if (!response.ok && response.status !== 404) throw await refusal(response, 'Could not unsubscribe');
    },
    async refreshSubscription(id) {
      const c = subscribedCollection(id);
      const response = await subscriptionRoute('/api/calendars/' + encodeURIComponent(id) + '/refresh', 'POST');
      if (!response.ok) throw await refusal(response, 'Could not refresh the calendar');
      return subscribed(id, c.name, await response.json());
    },
    // The file is read here and each item created through the sealed path: nothing in it reaches
    // the server unsealed. checkImport reads it before a new calendar is made for it.
    async checkImport(file, zone, order) {
      // A file with nothing to add makes no calendar: a hosted calendar can't be deleted here. The
      // new calendar holds events, so a file of tasks only has nothing for it either.
      const { rows } = await parsed(file, zone, order);
      if (!rows.some((r) => r.component === 'VEVENT')) throw new ApiError(422, 'nothing_to_import', 'Nothing in this file can be imported; no calendar was made');
    },
    async importCSV(id, file, zone, order) {
      const c = await writable(id, 'VEVENT');
      const { rows, skipped } = await parsed(file, zone, order);
      const out: ImportResult = { imported: 0, duplicates: 0, skipped: [], skipped_count: 0 };
      const skips = [...skipped];
      const seals = { ok: 0, refused: 0 };
      const have = new Set<string>();
      for (const item of (await sync(c)).items.values()) {
        if (!item.unreadable) for (const k of importKeys(item)) have.add(k);
      }
      await session.guard(true);
      for (const row of rows) {
        const stop = await importRow(c, row, out, skips, seals, have);
        if (stop) {
          out.stopped = `Stopped at row ${row.row}: ${stop}`;
          break;
        }
      }
      // Every row refused is this browser's failure (a locked key), not the file's.
      if (!out.stopped && seals.ok === 0 && seals.refused > 0) {
        out.stopped = 'Nothing could be sealed in this browser. Reload the page and import the file again';
      }
      skips.sort((a, b) => a.row - b.row);
      out.skipped_count = skips.length;
      out.skipped = skips.slice(0, MAX_REPORTED_SKIPS);
      return out;
    },
    importsICS: true,
    subscriptionHint: 'Anyone with the link can read this calendar. The server fetches the link to refresh it, so it sees the link and its events while it does, and stores each version encrypted for you. Events are read-only here.',
    // Tasks with a time show on the calendar, as self-hosted.
    listTasks: (lists) => tasks.listTasks({ lists }),
    tasksPage: true,
    // A sealed collection holds one kind, and rooms are booked by a server that reads the event.
    holds: ['events', 'tasks'],
    rooms: false,
    RowActions,
    RowNote,
    SharedNote,
    onLate(listener) {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
  };

  const tasks: TasksData = {
    listLists: () => calendar.listCalendars(),
    SharedNote,
    onLate: calendar.onLate,
    async listTasks(f) {
      const all: Task[] = [];
      signal.throwIfAborted();
      if (!listed) await calendar.listCalendars();
      else await listed.catch(() => undefined);
      const lay = async (c: PersonalCalendar, items: ItemSnapshot['items'], out: Task[]) => {
        for (const item of items.values()) if (item.wire.component === 'VTODO') out.push(toTask(c.id, item, !c.readOnly));
      };
      const lists = collections.filter((c) => !c.unreadable && c.components.includes('VTODO') && (!f.lists?.length || f.lists.includes(c.id)));
      for (const c of lists.filter((c) => !c.shared)) await lay(c, (await sync(c)).items, all);
      await others(lists.filter((c) => c.shared), all, Infinity, lay);
      await session.guard();
      return filterTasks(all, f);
    },
    async createTask(calendarID, b) {
      const c = await writable(calendarID, 'VTODO');
      const body = taskBody(b);
      return create(c, 'VTODO', body, (uid) => calendarCrypto.newPersonalTask(c.snapshot, { uid, component: 'VTODO' }, { zone: browserZone(), ...body }));
    },
    async patchTask(t, b) {
      const { c, item } = await itemOf(t);
      const edit = { body: taskBody(b), zone: browserZone() };
      await session.guard(true);
      await write(c, item.name, await calendarCrypto.editPersonalTask(c.snapshot, item.wire, edit), item);
    },
    async deleteTask(t) {
      const { c, item } = await itemOf(t);
      await session.guard(true);
      await write(c, item.name, { delete: true }, item);
    },
    createList: (name) => calendar.createCalendar!({ name, components: ['VTODO'] }),
    renameList: (id, name) => calendar.patchCalendar!(id, { name }),
    flagged: false,
    review: false,
    extras: false,
  };

  // Reads one collection for the export. An item that doesn't open is listed, never dropped; any
  // other failure ends the export, so a saved file is never quietly short.
  async function exportCollection(c: PersonalCalendar, items: ItemSnapshot['items'], asOf: Date, page: AbortSignal): Promise<ExportedCalendar> {
    const out: ExportedCalendar = { name: c.name, kind: c.components[0], ics: [], separate: [], items: [], unreadable: [], asOf };
    await calendarCrypto.exportBegin();
    try {
      for (const item of items.values()) {
        page.throwIfAborted();
        signal.throwIfAborted();
        if (item.meeting?.mark) continue; // only that something ended: nothing of it is left to hand over
        if (item.unreadable) {
          out.unreadable.push(item);
          continue;
        }
        try {
          const { ics, merged } = await calendarCrypto.exportItem(c.snapshot, item.wire);
          (merged ? out.ics : out.separate).push(ics);
          out.items.push(item);
        } catch (error) {
          if (signal.aborted || !(error instanceof Error) || error.message !== WASM_REFUSAL) throw error;
          out.unreadable.push(item);
        }
      }
      out.ics.push(await calendarCrypto.exportEnd());
    } catch (error) {
      wipe([out]);
      await calendarCrypto.exportEnd().catch(() => undefined); // the module keeps nothing of a file given up
      throw error;
    }
    return out;
  }

  let exporting = false;
  async function exportAll(page: AbortSignal, onCalendar: (name: string) => void): Promise<CalendarExport> {
    // The module writes one file at a time.
    if (exporting) throw new Error('An export is already running.');
    exporting = true;
    const calendars: ExportedCalendar[] = [], marks: string[] = [];
    try {
      await calendar.listCalendars();
      const own = collections.filter((c) => !c.shared);
      const leftOut = await otherCalendars(signal, own);
      const unanswered = () => new ApiError(0, 'unanswered', 'A calendar could not be read. Try again.');
      const read = async (id: string, i: number, again: boolean) => {
        page.throwIfAborted();
        const now = () => find(id) ?? own[i];
        if (!again) onCalendar(now().name);
        // Its key may have been replaced while the list was read.
        else if (now().unreadable && !(await reopen(id))) throw unanswered();
        const c = now();
        // Without an answer it may well open: the export stops, and never leaves the calendar out.
        if (c.unanswered) throw unanswered();
        if (c.unreadable) {
          if (calendars[i]) return; // as it was read before, or closed then too
          const why = c.changedMembers?.length ? "the key of somebody you share it with changed, and you haven't confirmed the new one"
            : "its key or its name doesn't open with your key";
          calendars[i] = { name: c.name, kind: c.components[0], closed: { id: c.id, why }, ics: [], separate: [], items: [], unreadable: [] };
          return;
        }
        // An entry that opened and still can't be exported may be under a key replaced since: the keys
        // are asked for once more, and only new ones make the calendar be read again.
        for (const last of [false, true]) {
          const asOf = new Date(), snapshot = await sync(now());
          if (unchecked.has(id)) throw unanswered();
          const mark = JSON.stringify([snapshot.token, snapshot.keys]);
          if (mark === marks[i]) {
            calendars[i].asOf = asOf;
            return;
          }
          if (again) onCalendar(c.name);
          if (calendars[i]) wipe([calendars[i]]);
          marks[i] = mark;
          const used = openedWith.get(snapshot)!;
          calendars[i] = await exportCollection(used, snapshot.items, asOf, page);
          if (last || calendars[i].unreadable.every((item) => item.unreadable)) return;
          if (!(await reopen(id))) throw unanswered();
          if (now().unreadable || sameKeys(now(), used)) return;
        }
      };
      // A calendar may change while the others are read. Each is looked at once more, and read again
      // if it did; what comes later is after the time the export names, so a busy one still ends.
      for (const again of [false, true]) for (const [i, c] of own.entries()) await read(c.id, i, again);
      await othersListed; // it has its own time limits
      page.throwIfAborted();
      await session.guard();
      const named = collections.flatMap((c) => (c.shared && !c.unreadable ? [{ name: c.name, owner: c.shared.owner }] : []));
      return { calendars, leftOut: { ...leftOut, shared: Math.max(0, leftOut.shared - named.length), named } };
    } catch (error) {
      wipe(calendars);
      throw error;
    } finally {
      exporting = false;
    }
  }

  const guests = guestsData(session, {
    own: () => collections.filter((c) => !c.shared && !c.unreadable && !c.subscribed && c.components.includes('VEVENT')),
    sync,
    item: (ev) => itemOf(ev, 'guests'),
    current,
    fields: eventFields,
    view: eventView,
    conflict,
    readAgain,
    changed: () => tell('items'),
  });

  return Object.assign(calendar, { tasks, exportAll, guests: guestParts(guests) });
}
