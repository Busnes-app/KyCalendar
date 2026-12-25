import { useCallback, useEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import type { Task } from '../tasksApi';
import { useCalendarData } from '../calendarData';
import { lengthOf } from './TaskDay';
import FullCalendar from '@fullcalendar/react';
import { ChevronDown } from 'lucide-react';
import dayGridPlugin from '@fullcalendar/daygrid';
import timeGridPlugin from '@fullcalendar/timegrid';
import listPlugin from '@fullcalendar/list';
import interactionPlugin from '@fullcalendar/interaction';
import type { DatesSetArg, DateSelectArg, EventClickArg, EventDropArg, EventInput } from '@fullcalendar/core';
import type { EventResizeDoneArg } from '@fullcalendar/interaction';
import { ApiError, browserZone, canAddEvents, defaultTarget, type CalendarInfo, type EventInfo } from '../calendarApi';
import { calendarColors, textOn } from '../calendarColors';
import { CalendarSidebar } from '../components/CalendarSidebar';
import { EventDialog } from '../components/EventDialog';
import type { Invitations } from '../components/Guests';
import { answerOn } from '../guestDates';
import { MiniMonth } from '../components/MiniMonth';
import { useScrollCue } from '../components/AppHeader';
import { ScopeDialog } from '../components/ScopeDialog';
import { useWithdrawn, withdrawnNote } from '../useWithdrawn';
import { isWeekGrid, loadView, saveView, WORK_WEEK } from '../calendarViews';
import { NEW_LINK_KEY, WEEKDAYS, addDays, bodyFromForm, emptyForm, formFromEvent, localDate, localDateTime, parseLocal, parseNewLink, seriesAllDay, validZone, type FormState } from '../eventForm';
import '../styles/calendar.css';
import { ZoneNotice } from '../components/ZoneNotice';

type MoveArg = EventDropArg | EventResizeDoneArg;
const HOUR = 3_600_000;

// shiftBy applies a FullCalendar delta: years, months and days on the local calendar, then milliseconds.
export function shiftBy(d: Date, delta: { years: number; months: number; days: number; milliseconds: number }): Date {
  return new Date(d.getFullYear() + delta.years, d.getMonth() + delta.months, d.getDate() + delta.days, d.getHours(), d.getMinutes(), d.getSeconds(), d.getMilliseconds() + delta.milliseconds);
}

// shiftRepeat is the rule for a series whose start moves `shift` weekdays (null: same date).
// The stored rule is kept ('custom') unless the date moves: weekly weekdays then rotate, a
// rule derived from DTSTART follows it, and a custom rule cannot move (null).
export function shiftRepeat(f: Pick<FormState, 'freq' | 'weekdays'>, shift: number | null): Pick<FormState, 'freq' | 'weekdays'> | null {
  if (shift === null) return { freq: 'custom', weekdays: f.weekdays };
  if (f.freq === 'custom') return null;
  if (f.freq !== 'weekly' || f.weekdays.length === 0) return { freq: 'custom', weekdays: f.weekdays };
  const n = ((shift % 7) + 7) % 7;
  return { freq: 'weekly', weekdays: f.weekdays.map((d) => WEEKDAYS[(WEEKDAYS.indexOf(d) + n) % 7]) };
}

// intlZone returns zone if Intl can resolve it (a Windows name cannot), else null.
export function intlZone(zone: string): string | null {
  try {
    new Intl.DateTimeFormat('en', { timeZone: zone });
    return zone;
  } catch {
    return null;
  }
}

// dayNumber is d's calendar date in zone (browser-local when undefined) as consecutive days.
export function dayNumber(d: Date, zone?: string): number {
  const p = Object.fromEntries(new Intl.DateTimeFormat('en-US', { timeZone: zone, year: 'numeric', month: 'numeric', day: 'numeric' }).formatToParts(d).map((x) => [x.type, x.value]));
  return Date.UTC(Number(p.year), Number(p.month) - 1, Number(p.day)) / 86_400_000;
}

export const HIDDEN_KEY = 'kycalendar.hiddenCalendars';

export function loadHidden(): Set<string> {
  try {
    const v = JSON.parse(localStorage.getItem(HIDDEN_KEY) ?? '[]');
    return new Set(Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : []);
  } catch {
    return new Set();
  }
}

export function saveHidden(s: Set<string>) {
  try {
    localStorage.setItem(HIDDEN_KEY, JSON.stringify([...s]));
  } catch {
    // storage disabled or full: visibility still toggles for this session
  }
}

const eventId = (ev: EventInfo) => `${ev.calendar_id}|${ev.uid}|${ev.recurrence_id ?? ''}`;

const declined = (ev: EventInfo) => !!ev.invite && !ev.invite.mine && answerOn(ev.invite, ev.recurrence_id) === 'DECLINED';

// toFcEvent hands FullCalendar an API instance; titles stay text (FullCalendar escapes them).
export function toFcEvent(ev: EventInfo, color: string): EventInput {
  return {
    id: eventId(ev),
    title: (ev.cancelled ? 'Cancelled: ' : declined(ev) ? 'Declined: ' : '') + (ev.title || '(no title)'),
    classNames: ev.cancelled ? ['kc-cancelled'] : declined(ev) ? ['kc-declined'] : [],
    start: ev.start,
    end: ev.end,
    allDay: ev.all_day,
    // A new time is something its guests are told: the event window asks. A series
    // that had guests is changed there too.
    editable: ev.editable && !ev.partial && !(ev.invite && (ev.recurring || ev.invite.guests.some((g) => !g.removed))),
    backgroundColor: color,
    borderColor: color,
    textColor: textOn(color),
    extendedProps: { info: ev },
  };
}

// Tasks with a time (placed in the day, else due) show as outlined, non-blocking items that open
// Tasks; they never count as busy and cannot be dragged here.
function tasksOnCalendar(tasks: Task[], start: Date, end: Date, colorOf: (id: string) => string): EventInput[] {
  const out: EventInput[] = [];
  for (const t of tasks) {
    const at = t.start && t.start.length > 10 ? t.start : t.due && t.due.length > 10 ? t.due : '';
    if (!at) continue;
    const s = new Date(at);
    const minutes = at === t.start ? lengthOf(t) : 15;
    if (s >= end || s.getTime() + minutes * 60000 <= start.getTime()) continue;
    out.push({ id: `task:${t.calendar_id}/${t.uid}`, title: `Task: ${t.title}`, start: s, end: new Date(s.getTime() + minutes * 60000),
      editable: false, classNames: ['kc-task'], borderColor: colorOf(t.calendar_id), extendedProps: { task: true } });
  }
  return out;
}

const NARROW = '(max-width: 720px)';
const narrow = () => typeof window.matchMedia === 'function' && window.matchMedia(NARROW).matches;

// useNarrow follows the phone breakpoint, where the calendar list folds into a header disclosure.
function useNarrow() {
  const [isNarrow, setNarrow] = useState(narrow);
  useEffect(() => {
    if (typeof window.matchMedia !== 'function') return;
    const m = window.matchMedia(NARROW);
    const sync = () => setNarrow(m.matches);
    m.addEventListener('change', sync);
    return () => m.removeEventListener('change', sync);
  }, []);
  return isNarrow;
}
// Day and week views fill the window below the content padding and scroll inside it, opening on
// the working day; the night hours stay a scroll away.
const TIME_GRID_HEIGHT = 'max(30rem, calc(100vh - 3.5rem))';
const SCROLL_TIME = '07:00:00';
// The time grid's corner names the zone it renders in, compactly ("CDT", "GMT-5"), as of `date`.
export function zoneAbbr(date: Date): string {
  return new Intl.DateTimeFormat(undefined, { timeZoneName: 'short' }).formatToParts(date).find((p) => p.type === 'timeZoneName')?.value ?? '';
}

// scheduling and me (the user's email) let the event dialog offer invitations, meetings a video
// meeting (KyMessages paired and in the user's suite apps). sidebarSlot is the
// app sidebar's slot: the calendar list always renders there, never as a second column. invitations
// says whether a source with guests of its own (data.guests) may invite new people.
export function CalendarPage({ scheduling = false, meetings = false, chat = false, status = false, me = '', drive = '', sidebarSlot = null, invitations = false }: { invitations?: Invitations; scheduling?: boolean; meetings?: boolean; chat?: boolean; status?: boolean; me?: string; drive?: string; sidebarSlot?: HTMLElement | null }) {
  const data = useCalendarData();
  const [calendars, setCalendars] = useState<CalendarInfo[]>([]);
  const [hidden, setHidden] = useState<Set<string>>(loadHidden);
  const [error, setError] = useState<string | null>(null);
  // Why an event on the screen closed by itself, until the next one opens.
  const [notice, setNotice] = useState('');
  const [cutShort, setCutShort] = useState(false);
  // Event fetch state, so an empty view never claims "no events" while loading or after a failure.
  const [loadingEvents, setLoadingEvents] = useState(false);
  const [eventsFailed, setEventsFailed] = useState(false);
  const [dialog, setDialog] = useState<{ key: number; event?: EventInfo; initial: FormState; people?: string[] } | null>(null);
  const [pending, setPending] = useState<MoveArg | null>(null);
  const dragError = useRef<string | null>(null);
  const opens = useRef(0);
  const ref = useRef<FullCalendar>(null);
  const calendarElement = useRef<HTMLDivElement>(null);
  // New event is a FullCalendar toolbar button, so it shares the view switch's row.
  const newEventButton = () => calendarElement.current?.querySelector<HTMLButtonElement>('.fc-newEvent-button') ?? null;
  const focusAfterReload = useRef<string | null>(null);
  const [timeGrid, setTimeGrid] = useState(() => !narrow());
  const isNarrow = useNarrow();
  const [picker, setPicker] = useState(false);
  // The main view's own period (a month, week or day), highlighted in the sidebar's mini-month.
  const [range, setRange] = useState<{ start: Date; end: Date } | null>(null);
  const summary = useRef<HTMLElement>(null);
  // The hour grid scrolls under its sticky day headings and all-day strip; faded edges say so.
  const hourCue = useScrollCue();
  // The view the page opened on: a saved choice, else the width's default. Only a switch away
  // from it is saved, so the width's default never sticks as a choice.
  const [initialView] = useState(() => loadView() ?? (narrow() ? 'listWeek' : 'timeGridWeek'));
  const shownView = useRef(initialView as string);
  const datesSet = useCallback((arg: DatesSetArg) => {
    if (arg.view.type !== shownView.current) {
      shownView.current = arg.view.type;
      saveView(arg.view.type);
    }
    setTimeGrid(arg.view.type.startsWith('timeGrid'));
    // Work week's period is its weekdays (the active range drops the hidden weekend).
    setRange(arg.view.type === 'timeGridWorkWeek' ? { start: arg.view.activeStart, end: arg.view.activeEnd } : { start: arg.view.currentStart, end: arg.view.currentEnd });
    // Day and Week reuse FullCalendar's time-grid DOM, without another viewDidMount call.
    requestAnimationFrame(() => {
      hourCue(calendarElement.current?.querySelector<HTMLElement>('.fc-timegrid .fc-scrollgrid-section-liquid .fc-scroller') ?? null);
      const grid = calendarElement.current?.querySelector<HTMLElement>('.fc-timegrid');
      if (!grid) return;
      if (isWeekGrid(arg.view.type)) {
        grid.tabIndex = 0;
        grid.setAttribute('role', 'region');
        grid.setAttribute('aria-label', arg.view.type === 'timeGridWorkWeek' ? 'Work week calendar' : 'Week calendar');
      } else {
        grid.removeAttribute('tabindex');
        grid.removeAttribute('role');
        grid.removeAttribute('aria-label');
      }
    });
  }, [hourCue]);
  // A view switched from month or list renders before its fixed height applies, so FullCalendar's
  // own scrollTime finds nothing to scroll: open on the working day once the height is in place.
  useEffect(() => {
    if (timeGrid) ref.current?.getApi().scrollToTime(SCROLL_TIME);
  }, [timeGrid]);

  const loadCalendars = useCallback(async () => {
    try {
      setCalendars(await data.listCalendars());
      setError(null);
    } catch {
      setError('Could not load your calendars. Reload the page to try again.');
    }
  }, [data]);
  useEffect(() => {
    void loadCalendars();
  }, [loadCalendars]);

  const refetch = () => ref.current?.getApi().refetchEvents();
  useEffect(() => data.onLate?.((what) => { if (what === 'calendars') void loadCalendars(); else refetch(); }), [data, loadCalendars]);
  // Refetch on every close: after a 412 the cached etag is stale and reopening would conflict again.
  const closeDialog = () => {
    focusAfterReload.current = dialog?.event ? eventId(dialog.event) : null;
    setDialog(null);
    refetch();
  };

  useWithdrawn(calendars, (gone) => {
    const c = gone.find((g) => g.id === dialog?.event?.calendar_id);
    if (!c) return;
    closeDialog();
    setNotice(withdrawnNote(c));
  });

  // Refetch replaces event nodes. Restore the same logical event after rendering, or New event
  // after deletion, instead of focusing the dialog's detached original opener.
  const restoreEventFocus = useCallback(() => {
    const id = focusAfterReload.current;
    if (id === null) return;
    requestAnimationFrame(() => {
      if (focusAfterReload.current !== id) return;
      focusAfterReload.current = null;
      const events = calendarElement.current?.querySelectorAll<HTMLElement>('[data-event-id]');
      const target = Array.from(events ?? []).find((el) => el.dataset.eventId === id);
      (target ?? newEventButton())?.focus({ preventScroll: true });
    });
  }, []);

  // A source that cannot create events offers no calendar to add them to.
  const writable = data.createEvent ? calendars.filter(canAddEvents) : [];
  // Custom toolbar buttons have no disabled option: set it on the rendered button after each render.
  useEffect(() => {
    const button = newEventButton();
    if (button) button.disabled = writable.length === 0;
  });

  // Stable identity: FullCalendar re-fetches whenever this function changes.
  const fetchEvents = useCallback(
    (info: { start: Date; end: Date }, success: (e: EventInput[]) => void, failure: (e: Error) => void) => {
      const visible = calendars.filter((c) => !hidden.has(c.id)).map((c) => c.id);
      if (visible.length === 0) {
        setCutShort(false);
        success([]);
        return;
      }
      const colors = calendarColors(calendars);
      const colorOf = (id: string) => colors.get(id) ?? 'var(--ky-accent)';
      const taskLists = calendars.filter((c) => !hidden.has(c.id) && c.components.includes('VTODO')).map((c) => c.id);
      Promise.all([data.listEvents(info.start, info.end, browserZone(), visible), taskLists.length ? data.listTasks(taskLists).catch(() => []) : []])
        .then(([evs, tasks]) => {
          setError(null);
          setEventsFailed(false);
          setCutShort(data.cutShort?.(evs) ?? false);
          success([...evs.map((ev) => toFcEvent(ev, colorOf(ev.calendar_id))), ...tasksOnCalendar(tasks, info.start, info.end, colorOf)]);
          restoreEventFocus();
        })
        .catch((e: Error) => {
          setError(e.message || 'Could not load events.');
          setEventsFailed(true);
          failure(e);
          restoreEventFocus();
        });
    },
    [calendars, hidden, restoreEventFocus, data],
  );

  function toggle(id: string) {
    const next = new Set(hidden);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    saveHidden(next);
    setHidden(next);
  }

  const openCreate = (start: Date, end: Date, allDay: boolean) => {
    if (writable.length === 0) return;
    focusAfterReload.current = null;
    setNotice('');
    setDialog({ key: ++opens.current, initial: emptyForm(start, end, allDay, defaultTarget(writable, hidden)) });
  };
  // A "New meeting" link (main.tsx kept its query): open the editor prefilled, once, as soon as
  // there is a calendar to save to. Nothing is saved until the user saves.
  useEffect(() => {
    const search = sessionStorage.getItem(NEW_LINK_KEY);
    if (search === null || writable.length === 0) return;
    sessionStorage.removeItem(NEW_LINK_KEY);
    const link = parseNewLink(search);
    const s = new Date();
    s.setMinutes(0, 0, 0);
    s.setHours(s.getHours() + 1);
    const initial = { ...emptyForm(s, new Date(s.getTime() + 3600_000), false, defaultTarget(writable, hidden)), title: link.title, description: link.description };
    setDialog({ key: ++opens.current, initial, people: link.attendees });
  });
  const openEvent = (ev: EventInfo) => {
    focusAfterReload.current = null;
    setNotice('');
    setDialog({ key: ++opens.current, event: ev, initial: formFromEvent(ev, 'this') });
  };

  async function saveMove(arg: MoveArg, scope: 'this' | 'all') {
    const ev = arg.event.extendedProps.info as EventInfo;
    const zone = validZone(ev.zone) ? ev.zone! : browserZone();
    const allDay = arg.event.allDay;
    const fail = (msg: string) => {
      arg.revert();
      dragError.current = msg;
      setError(msg);
    };
    // The series moves by the drop only when it, the occurrence and the drop are all the same kind.
    if (scope === 'all' && ev.recurring && (allDay !== ev.all_day || seriesAllDay(ev) !== ev.all_day)) {
      fail('Change all-day for a repeating event in the event form.');
      return;
    }
    // Ends here are exclusive. FullCalendar nulls end for all-day and zero-length events; an all-day event made timed gets an hour.
    const newStart = arg.event.start!;
    const newEnd = arg.event.end ?? (allDay ? addDays(newStart, 1) : arg.oldEvent.allDay ? new Date(newStart.getTime() + HOUR) : newStart);
    const base = formFromEvent(ev, scope);
    let start = newStart;
    let end = newEnd;
    let repeat = { freq: base.freq, weekdays: base.weekdays };
    if (scope === 'all' && allDay === ev.all_day) {
      // Apply FullCalendar's calendar deltas to the series' wall-clock times (DST-safe).
      const [ds, de] = 'delta' in arg ? [arg.delta, arg.delta] : [arg.startDelta, arg.endDelta];
      const seriesStart = parseLocal(base.start);
      const seriesEnd = allDay ? addDays(parseLocal(base.end), 1) : parseLocal(base.end);
      start = shiftBy(seriesStart, ds);
      end = shiftBy(seriesEnd, de);
      const z = !allDay && ev.recurring && ev.zone ? intlZone(ev.zone) : null;
      if (z) {
        // shiftBy keeps the browser's clock; the series keeps its zone's. Where the two zones
        // change the clock on different dates, the dragged occurrence would not land where it
        // was dropped: the drop must move its start and end by what the series' start and end
        // move, on that zone's clock.
        const clock = (d: Date) => {
          const [h, m] = new Intl.DateTimeFormat('en-GB', { timeZone: z, hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).format(d).split(':').map(Number);
          return dayNumber(d, z) * 1440 + h * 60 + m;
        };
        const oldEnd = arg.oldEvent.end ?? arg.oldEvent.start!;
        if (clock(newStart) - clock(arg.oldEvent.start!) !== clock(start) - clock(seriesStart) || clock(newEnd) - clock(oldEnd) !== clock(end) - clock(seriesEnd)) {
          fail('Move this repeating event in the event form: its time zone changes the clock on another date than yours.');
          return;
        }
      }
      if (ev.recurring) {
        // The server reads DTSTART and BYDAY in the series' zone; all-day dates are local. Without
        // a TZID the series is UTC or floating (browser-local) and the API can't say which, so
        // both readings must agree.
        const zones: (string | null | undefined)[] = allDay ? [undefined] : ev.zone ? [intlZone(ev.zone)] : ['UTC', undefined];
        const unknown = zones.includes(null) && start.getTime() !== seriesStart.getTime();
        const shifts = zones.map((z) => (z === null ? 0 : dayNumber(start, z) - dayNumber(seriesStart, z)));
        const r = unknown || shifts.some((s) => s !== shifts[0]) ? null : shiftRepeat(base, shifts[0] || null);
        if (!r) {
          fail('Change the days of a repeating event in the event form.');
          return;
        }
        repeat = r;
      }
    }
    const form = {
      ...base,
      ...repeat,
      allDay,
      start: allDay ? localDate(start) : localDateTime(start),
      end: allDay ? localDate(addDays(end, -1)) : localDateTime(end),
    };
    const body = bodyFromForm(form, zone, ev.recurring || ev.alone ? scope : 'all', ev.recurrence_id);
    if (typeof body === 'string') {
      fail(body);
      return;
    }
    try {
      await data.updateEvent!(ev, body);
      const mine = dragError.current;
      dragError.current = null;
      if (mine) setError((cur) => (cur === mine ? null : cur));
      refetch();
    } catch (e) {
      fail(e instanceof ApiError && e.status === 412 ? 'This event changed elsewhere; the calendar has been reloaded.' : (e as Error).message || 'Could not move the event');
      refetch();
    }
  }

  const onMove = (arg: MoveArg) => {
    const ev = arg.event.extendedProps.info as EventInfo;
    if (ev.recurring) setPending(arg);
    else void saveMove(arg, ev.alone ? 'this' : 'all');
  };

  // One portal target at every width, so crossing the breakpoint never remounts the list and its
  // half-filled forms. Wide screens force the disclosure open and hide its summary.
  // The mini-month is for pointer-sized screens; phones keep their Calendars disclosure alone.
  const sidebar = (
    <>
      {!isNarrow && <MiniMonth range={range} onPick={(d) => ref.current?.getApi().gotoDate(d)} />}
      <details
        className="kc-picker"
        open={!isNarrow || picker}
        // Escape inside a dialog the list opened closes only that dialog (React events bubble out of portals).
        onKeyDown={(e) => { if (e.key === 'Escape' && isNarrow && picker && !(e.target as Element).closest('dialog, [popover]')) { setPicker(false); summary.current?.focus(); } }}
      >
        <summary ref={summary} onClick={(e) => { e.preventDefault(); setPicker(!picker); }}>
          Calendars
          <ChevronDown size={16} aria-hidden="true" />
        </summary>
        {/* Using the list keeps it open when the screen narrows. */}
        <div className="kc-picker-panel" onFocus={() => setPicker(true)}>
          <CalendarSidebar calendars={calendars} hidden={hidden} onToggle={toggle} onChanged={loadCalendars} />
        </div>
      </details>
    </>
  );

  return (
    <section className="kc-layout">
      <div className="kc-calendar" ref={calendarElement}>
        <ZoneNotice />
        {error && <p role="alert">{error}</p>}
        {notice && <p role="alert">{notice}</p>}
        {cutShort && <p className="kc-hint" role="status">Not everything is shown: there are too many invitations in these dates. Your own events are all here. Choose a shorter range to see more.</p>}
        {data.guests && <data.guests.Invitations ready={calendars.length > 0} onOpen={openEvent} />}
        {/* No visible head: the active nav row names the page and the grid's corner names the zone. */}
        <h1 className="sr-only">Calendar</h1>
        <p className="sr-only">Times shown in {browserZone()}<span role="status">{loadingEvents ? ' · Loading events…' : ''}</span></p>
        <p className="kc-week-hint">Scroll across the week to see other days.</p>
        <FullCalendar
          ref={ref}
          plugins={[dayGridPlugin, timeGridPlugin, listPlugin, interactionPlugin]}
          initialView={initialView}
          headerToolbar={{ left: 'prev,next today', center: 'title', right: 'dayGridMonth,timeGridWeek,timeGridWorkWeek,timeGridDay,listWeek newEvent' }}
          customButtons={{ newEvent: { text: 'New event', click: () => { const s = new Date(); s.setMinutes(0, 0, 0); s.setHours(s.getHours() + 1); openCreate(s, new Date(s.getTime() + 3600_000), false); } } }}
          timeZone="local"
          height={timeGrid ? TIME_GRID_HEIGHT : 'auto'}
          scrollTime={SCROLL_TIME}
          // Compact ranges ("9 – 9:20"): the hour axis already says am or pm.
          views={{ timeGrid: { dayHeaderFormat: { weekday: 'short' }, dayHeaderContent: (arg) => <span className="kc-day-head">{arg.text}<b>{arg.date.getDate()}</b></span>, eventMinHeight: 20, eventTimeFormat: { hour: 'numeric', minute: '2-digit', omitZeroMinute: true, meridiem: false },
            // The corner above the hour gutter (FullCalendar's week-number cell) shows the zone instead.
            weekNumbers: true, weekNumberContent: (arg) => <span className="kc-zone" title={browserZone()}>{zoneAbbr(arg.date)}</span> },
            timeGridWorkWeek: WORK_WEEK }}
          defaultRangeSeparator=" – "
          datesSet={datesSet}
          loading={setLoadingEvents}
          // Grid events are focusable anchors without href; as buttons their whole text (time and
          // title, including visually clipped content) is their accessible name.
          eventDidMount={(arg) => {
            if (arg.el.tagName === 'A') arg.el.setAttribute('role', 'button');
            const target = arg.el.querySelector<HTMLElement>('a, [tabindex]') ?? arg.el;
            target.dataset.eventId = arg.event.id;
          }}
          noEventsContent={loadingEvents ? 'Loading events…' : eventsFailed ? 'Events could not be loaded.' : 'No events to display'}
          nowIndicator
          editable
          eventInteractive
          selectable={writable.length > 0}
          selectMirror
          events={fetchEvents}
          select={(arg: DateSelectArg) => openCreate(arg.start, arg.end, arg.allDay)}
          eventClick={(arg: EventClickArg) => { if (arg.event.extendedProps.task) location.hash = '/tasks'; else openEvent(arg.event.extendedProps.info as EventInfo); }}
          eventDrop={onMove}
          eventResize={onMove}
        />
        {pending && (
          <ScopeDialog onChoose={(s) => { const p = pending; setPending(null); if (s) void saveMove(p, s); else p.revert(); }} />
        )}
        {dialog && (
          <EventDialog
            key={dialog.key}
            calendars={calendars}
            event={dialog.event}
            initial={dialog.initial}
            initialPeople={dialog.people}
            onClose={closeDialog}
            onDone={closeDialog}
            onCopy={(initial, people) => setDialog({ key: ++opens.current, initial, people })}
            invitations={invitations}
            scheduling={scheduling}
            meetings={meetings}
            chat={chat}
            status={status}
            me={me}
            drive={drive}
          />
        )}
      </div>
      {sidebarSlot && createPortal(sidebar, sidebarSlot)}
    </section>
  );
}
