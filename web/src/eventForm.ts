import type { EventBody, EventInfo, Freq } from './calendarApi';

export const WEEKDAYS = ['MO', 'TU', 'WE', 'TH', 'FR', 'SA', 'SU'];

export interface FormState {
  title: string; location: string; description: string; allDay: boolean;
  start: string; end: string; // 'YYYY-MM-DDTHH:mm' local, or 'YYYY-MM-DD' (all-day, end inclusive)
  calendarId: string; freq: Freq; weekdays: string[];
}

const pad = (n: number) => String(n).padStart(2, '0');
export const localDate = (d: Date) => `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
export const localDateTime = (d: Date) => `${localDate(d)}T${pad(d.getHours())}:${pad(d.getMinutes())}`;

// parseLocal reads a form value in the browser's zone.
export function parseLocal(s: string): Date {
  const [date, time = '00:00'] = s.split('T');
  const [y, m, d] = date.split('-').map(Number);
  const [h, mi] = time.split(':').map(Number);
  const t = new Date(y, m - 1, d, h, mi);
  t.setFullYear(y, m - 1, d); // the constructor maps years 0-99 to 1900-1999
  return t;
}

export const addDays = (d: Date, n: number) => new Date(d.getFullYear(), d.getMonth(), d.getDate() + n);

export function validZone(zone: string | undefined): boolean {
  if (!zone) return false;
  try {
    new Intl.DateTimeFormat('en', { timeZone: zone });
    return zone.includes('/') || zone === 'UTC';
  } catch {
    return false;
  }
}

// emptyForm starts a new event; an all-day end arrives exclusive (as FullCalendar gives it).
export function emptyForm(start: Date, end: Date, allDay: boolean, calendarId: string): FormState {
  return {
    title: '', location: '', description: '', allDay, calendarId, freq: '', weekdays: [],
    start: allDay ? localDate(start) : localDateTime(start),
    end: allDay ? localDate(addDays(end, -1)) : localDateTime(end),
  };
}

export const seriesAllDay = (ev: EventInfo) => ev.series_all_day ?? ev.all_day;

// formFromEvent fills the form for one occurrence ('this') or the whole series ('all'), whose
// text is the series' own, not a changed occurrence's.
// An object with only overrides has no master, so empty series times fall back to the occurrence.
export function formFromEvent(ev: EventInfo, scope: 'this' | 'all'): FormState {
  const series = scope === 'all' && !!ev.series_start && !!ev.series_end;
  const s = series ? ev.series_start : ev.start;
  const e = series ? ev.series_end : ev.end;
  // The series' times are read as the series' own kind, which a changed occurrence's may not be.
  const allDay = series ? seriesAllDay(ev) : ev.all_day;
  const start = allDay ? parseLocal(s) : new Date(s);
  const end = allDay ? parseLocal(e) : new Date(e);
  const text = (scope === 'all' && ev.series_text) || ev;
  return {
    title: text.title, location: text.location ?? '', description: text.description ?? '', allDay,
    calendarId: ev.calendar_id, freq: ev.repeat.freq, weekdays: ev.repeat.weekdays ?? [],
    start: allDay ? localDate(start) : localDateTime(start),
    end: allDay ? localDate(addDays(end, -1)) : localDateTime(end),
  };
}

// startDay is the weekday a weekly series has by its own start: the start's date in zone, or as
// written for whole days ('' without a start).
export function startDay(f: Pick<FormState, 'start' | 'allDay'>, zone: string): string {
  const d = parseLocal(f.start);
  if (Number.isNaN(d.getTime())) return '';
  return new Intl.DateTimeFormat('en-US', { weekday: 'short', timeZone: f.allDay ? undefined : zone }).format(d).slice(0, 2).toUpperCase();
}

// fixedDay is the weekday the form can't take away: a series' first date is one of its own dates.
// '' for a stored series that has it otherwise, as long as its start and rule stay as they are: any
// change of either would drop its single changed dates.
export function fixedDay(f: FormState, zone: string, stored?: FormState): string {
  const day = startDay(f, zone);
  const same = stored && stored.start === f.start && stored.allDay === f.allDay && stored.freq === f.freq
    && [...stored.weekdays].sort().join() === [...f.weekdays].sort().join();
  return same && f.weekdays.length > 0 && !f.weekdays.includes(day) ? '' : day;
}

// moveStart is the weekdays after the start moved: the only one follows it, several stay.
export function moveStart(f: FormState, to: Pick<FormState, 'start' | 'allDay'>, zone: string): string[] {
  const day = startDay(to, zone);
  return f.weekdays.length === 1 && day ? [day] : f.weekdays;
}

// bodyFromForm builds the API body, or returns a message for the user.
export function bodyFromForm(f: FormState, zone: string, scope?: 'all' | 'this', recurrenceId?: string): EventBody | string {
  const start = parseLocal(f.start);
  const end = parseLocal(f.end);
  if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime())) return 'Enter a start and end';
  if (end < start) return 'End must not be before start';
  const repeat = f.freq === 'weekly' && f.weekdays.length ? { freq: f.freq, weekdays: f.weekdays } : { freq: f.freq };
  const body: EventBody = { title: f.title, location: f.location, description: f.description, all_day: f.allDay, repeat, start: '', end: '' };
  if (f.allDay) {
    body.start = localDate(start);
    body.end = localDate(addDays(end, 1));
  } else {
    body.start = start.toISOString();
    body.end = end.toISOString();
    body.zone = zone;
  }
  if (scope) body.scope = scope;
  if (scope === 'this' && recurrenceId) body.recurrence_id = recurrenceId;
  return body;
}

// The "New meeting" deep link (suite contract E): /new?title=&attendees=&body=. Every value is
// untrusted text; anything out of bounds or malformed is dropped without a word.
export interface NewLink { title: string; description: string; attendees: string[] }
export const NEW_LINK_KEY = 'kycalendar.newEvent';
const EMAIL = /^[^\s@,<>"]+@[^\s@,<>"]+$/;
const byteLength = (s: string) => new TextEncoder().encode(s).length;
const CONTROL = /[\u0000-\u0008\u000b-\u001f\u007f]/;

export function parseNewLink(search: string): NewLink {
  const q = new URLSearchParams(search);
  const text = (v: string | null, max: number, line: boolean) =>
    v !== null && byteLength(v) <= max && !CONTROL.test(v) && !(line && /[\n\t]/.test(v)) ? v.trim() : '';
  const attendees: string[] = [];
  for (const raw of (q.get('attendees') ?? '').split(',')) {
    const a = raw.trim();
    if (a.length <= 320 && EMAIL.test(a) && !attendees.some((x) => x.toLowerCase() === a.toLowerCase()) && attendees.length < 100) attendees.push(a);
  }
  return { title: text(q.get('title'), 255, true), description: text(q.get('body'), 2000, false), attendees };
}
