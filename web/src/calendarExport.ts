import type { ItemKind } from './calendarAccount';
import type { PersonalItem } from './personalItems';
import type { ZipEntry } from './zip';

/** One calendar or task list as the export holds it. Its .ics arrives in pieces, in order. */
export interface ExportedCalendar {
  name: string; kind: ItemKind;
  /** This browser can't open the calendar now: it is named in the export, without its items. */
  closed?: { id: string; why: string };
  ics: Uint8Array[];
  /** Items the .ics can't take (more time zones than one file holds): each a file of its own. */
  separate: Uint8Array[];
  items: PersonalItem[];
  /** Items this browser can't open: listed with the time their readable part gives. */
  unreadable: PersonalItem[];
  /** The contents are at least as new as this moment; not set for a closed calendar. */
  asOf?: Date;
}
/** Calendars that are not in the export: other people's, by name where one opens here (`named`) and
 * counted where not (`shared`), and the user's own that don't open here. */
export interface LeftOut { shared: number; own: number; named?: { name: string; owner: string }[] }
export interface CalendarExport { calendars: ExportedCalendar[]; leftOut: LeftOut }

/** Overwrites the unencrypted .ics bytes of calendars that are saved or given up. Titles and notes held as text can't be overwritten. */
export function wipe(calendars: ExportedCalendar[]) {
  for (const c of calendars) for (const bytes of [...c.ics, ...c.separate]) bytes.fill(0);
}

export const OVERVIEW = 'Overview.html';
const MAX_NAME = 100;
const UNSAFE = /[\u0000-\u001f\u007f-\u009f<>:"/\\|?*\p{Bidi_Control}]/gu;
const RESERVED = /^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)/i;

/** A file name that is safe on Windows, macOS and Linux and never leaves the export's folder. */
export function safeName(name: string, fallback: string): string {
  const trim = (value: string) => value.replace(/^[\s.]+|[\s.]+$/g, '');
  const cleaned = trim(Array.from(trim(name.normalize('NFC').replace(UNSAFE, '_'))).slice(0, MAX_NAME).join(''));
  if (!cleaned) return fallback;
  return RESERVED.test(cleaned) ? `_${cleaned}` : cleaned;
}

const escapes: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
const esc = (text: string) => text.replace(/[&<>"']/g, (c) => escapes[c]);
const plural = (n: number, one: string, many = one + 's') => `${n} ${n === 1 ? one : many}`;
const noun = (kind: ItemKind) => (kind === 'VTODO' ? 'task' : 'event');

/** A calendar day, whatever zone the reader is in. */
const day = (date: string) => new Date(date.slice(0, 10) + 'T00:00:00Z').toLocaleDateString(undefined, { dateStyle: 'medium', timeZone: 'UTC' });

function moment(iso: string, timeZone: string) {
  return new Date(iso).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short', timeZone });
}

/** A moment of the export itself, in the reader's zone, which the overview names once. */
export const exportTime = (when: Date) => moment(when.toISOString(), localZone());

const localZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone;
function knownZone(zone: string | undefined) {
  try {
    return zone ? Intl.DateTimeFormat(undefined, { timeZone: zone }).resolvedOptions().timeZone : localZone();
  } catch {
    return localZone();
  }
}

/** When an event is, in its own time zone, which is named. A floating time has none. */
export function eventTime(item: PersonalItem): string {
  const { series_start: start, series_end: end } = item;
  if (!start || !end) return item.date || UNKNOWN_TIME;
  return span(start, end, item.all_day, item.zone, isFloating(item));
}

const UNKNOWN_TIME = 'Time not readable here; see the .ics file';
const isFloating = (item: PersonalItem) => !item.zone && !item.date.endsWith('Z');

function span(start: string, end: string, allDay = false, itsZone = '', floating = false): string {
  if (allDay) {
    const last = new Date(Date.parse(end.slice(0, 10) + 'T00:00:00Z') - 86400000).toISOString();
    return day(start) === day(last) || last < start ? day(start) : `${day(start)} to ${day(last)}`;
  }
  const zone = floating ? 'UTC' : knownZone(itsZone);
  const from = moment(start, zone), to = moment(end, zone);
  return (from === to ? from : `${from} to ${to}`) + (floating ? '' : ` (${zone})`);
}

const REPEATS: Record<string, string> = { daily: 'Every day', weekly: 'Every week', monthly: 'Every month', yearly: 'Every year' };
const WEEKDAYS: Record<string, string> = { SU: 'Sunday', MO: 'Monday', TU: 'Tuesday', WE: 'Wednesday', TH: 'Thursday', FR: 'Friday', SA: 'Saturday' };
const STATUS: Record<string, string> = { 'NEEDS-ACTION': 'Open', 'IN-PROCESS': 'In progress', COMPLETED: 'Done', CANCELLED: 'Cancelled' };

const taskTime = (value: string) => (value.length === 10 ? day(value) : `${moment(value, localZone())} (${localZone()})`);

/** An occurrence key (20261221 or 20261221T090000Z) as a date. */
const keyDay = (key: string) => (/^\d{8}/.test(key) ? day(`${key.slice(0, 4)}-${key.slice(4, 6)}-${key.slice(6, 8)}`) : key);

/** A changed occurrence: the day it was on, in the series' zone, and, once its time is another, the
 * time it had and the one it has now. */
function changed(item: PersonalItem, key: string, own: NonNullable<PersonalItem['overrides']>[string]) {
  const m = /^(\d{4})(\d\d)(\d\d)(?:T(\d\d)(\d\d)(\d\d)(Z?))?$/.exec(key);
  const now = own.start && own.end ? span(own.start, own.end, own.all_day, own.zone, own.floating) : UNKNOWN_TIME;
  if (!m) return { on: key, times: [`Now: ${now}`] };
  const date = `${m[1]}-${m[2]}-${m[3]}`, allDay = !m[4], floating = !allDay && !m[7];
  const start = allDay ? date : `${date}T${m[4]}:${m[5]}:${m[6]}Z`;
  // With changed occurrences alone, without their series, the end it had isn't known.
  const was = span(start, own.was_end ?? start, allDay, item.zone, floating);
  const on = allDay ? day(date) : new Date(start).toLocaleDateString(undefined, { dateStyle: 'medium', timeZone: floating ? 'UTC' : knownZone(item.zone) });
  return { on, times: was === now ? [] : [`Was: ${was}`, `Now: ${now}`] };
}

function facts(item: PersonalItem, kind: ItemKind): [string, string][] {
  const out: [string, string][] = [];
  const add = (label: string, value: string | undefined) => { if (value) out.push([label, value]); };
  if (kind === 'VEVENT') {
    add('When', eventTime(item));
    const freq = item.repeat?.freq;
    if (freq) {
      const days = item.repeat!.weekdays.map((d) => WEEKDAYS[d] ?? d).join(', ');
      add('Repeats', REPEATS[freq] ? REPEATS[freq] + (days ? ` on ${days}` : '') : 'With a rule of its own; see the .ics file');
    }
    add('Where', item.location);
  } else if (item.task) {
    const t = item.task;
    add('Status', (STATUS[t.status] ?? t.status) + (t.completed_at ? `, ${taskTime(t.completed_at)}` : ''));
    add('Due', t.due && taskTime(t.due));
    add('Starts', t.start && taskTime(t.start));
    add('Priority', t.priority ? (t.priority < 5 ? 'High' : t.priority === 5 ? 'Medium' : 'Low') : '');
    add('Tags', t.tags.join(', '));
    add('Repeats', t.rrule && 'Yes; see the .ics file');
  }
  add('Notes', item.notes);
  for (const [key, own] of Object.entries(item.overrides ?? {}).sort(([a], [b]) => (a < b ? -1 : 1))) {
    const { on, times } = changed(item, key, own);
    add(`Changed on ${on}`, [...times, own.title, own.location, own.notes].filter(Boolean).join('\n'));
  }
  return out;
}

/** What the readable part of an item that can't be opened says about its time. */
function skeletonDay(item: PersonalItem) {
  const m = /^(?:DTSTART|DUE)[^:\r\n]*:(\d{8})/m.exec(item.wire.skeleton);
  return m ? keyDay(m[1]) : 'no date';
}

/** An event that is only changed dates, without their series. */
const alone = (item: PersonalItem) => {
  const events = item.wire.skeleton.split('BEGIN:VEVENT').slice(1);
  return events.length > 0 && events.every((event) => /^RECURRENCE-ID[;:]/m.test(event));
};

const sortKey = (item: PersonalItem) => item.series_start ?? (item.task?.due || (item.date || '9999'));

/** The export's page for people: every calendar and item as text, and first what is missing. It
 * loads nothing and runs nothing. */
export function overview(data: CalendarExport, files: string[], app: string, when: Date): string {
  const missing: string[] = [];
  data.calendars.forEach((c) => {
    if (c.closed) missing.push(`A ${c.kind === 'VTODO' ? 'task list' : 'calendar'} of yours couldn't be opened: ${c.closed.why}. None of its items are here. Its ID is ${c.closed.id}.`);
    for (const [why, items] of [
      ["it is a changed date of a repeating event without the event itself, which can't be opened yet", c.unreadable.filter(alone)],
      ["its encrypted contents don't open with this calendar's key, or don't match the time saved beside them", c.unreadable.filter((item) => !alone(item))],
    ] as const) {
      if (items.length) missing.push(`${plural(items.length, noun(c.kind))} in “${c.name}” couldn't be opened: ${items.map(skeletonDay).join('; ')}. ${items.length === 1 ? 'The reason' : 'The reason for each'}: ${why}.`);
    }
  });
  if (data.leftOut.own) missing.push(`${plural(data.leftOut.own, 'other calendar')} of yours can't be exported here.`);
  for (const { name, owner } of data.leftOut.named ?? []) missing.push(`“${name}”, shared with you by ${owner}, isn't in this export. Ask the owner for a copy.`);
  if (data.leftOut.shared) {
    missing.push(`${plural(data.leftOut.shared, 'calendar')} that other people share with you ${data.leftOut.shared === 1 ? "isn't" : "aren't"} in this export. Ask ${data.leftOut.shared === 1 ? 'the owner' : 'their owners'} for a copy.`);
  }
  const sections = data.calendars.map((c, i) => {
    if (c.closed) return '';
    const items = [...c.items].sort((a, b) => (sortKey(a) < sortKey(b) ? -1 : sortKey(a) > sortKey(b) ? 1 : 0));
    return `<section><h2 dir="auto">${esc(c.name)}</h2><p>${plural(items.length, noun(c.kind))}, in ${esc(files[i])}${c.separate.length ? `. ${plural(c.separate.length, 'item')} did not fit in that file and ${c.separate.length === 1 ? 'is a file' : 'are files'} of ${c.separate.length === 1 ? 'its' : 'their'} own` : ''}.${c.asOf ? ` Contents as of ${esc(exportTime(c.asOf))}.` : ''}</p>
${items.map((item) => `<article><h3 dir="auto">${esc(item.title) || 'No title'}</h3><dl>${facts(item, c.kind)
    .map(([label, value]) => `<dt>${esc(label)}</dt><dd dir="auto">${esc(value)}</dd>`).join('')}</dl></article>`).join('\n')}</section>`;
  });
  return `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>${esc(app)} export</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:44rem;margin:2rem auto;padding:0 1rem}article{border-top:1px solid #ccc;padding:.75rem 0}h3{margin:0}dl{display:grid;grid-template-columns:max-content 1fr;gap:0 1rem;margin:.25rem 0 0}dt{color:#555}dd{margin:0;white-space:pre-wrap;overflow-wrap:anywhere}.missing{border:2px solid #b45309;padding:.5rem 1rem}</style>
</head><body><h1>${esc(app)} export</h1>
<p>Made on ${esc(exportTime(when))} (${esc(localZone())}). This page is for reading. The .ics files hold every detail, and other calendar apps can import them.</p>
<p>The contents of each calendar are as of the time given with it. Later changes, and calendars added while the export ran, are not in it.</p>
<p>None of these files are encrypted. Anyone who has them can read them.</p>
${missing.length ? `<div class="missing"><h2>What is not in this export</h2><ul>${missing.map((m) => `<li dir="auto">${esc(m)}</li>`).join('')}</ul></div>` : ''}
${sections.join('\n')}
</body></html>
`;
}

/** The files of the export: the overview, then one .ics per calendar. */
export function exportFiles(data: CalendarExport, app: string, when: Date): ZipEntry[] {
  const used = new Set([OVERVIEW.toLowerCase()]);
  const files = data.calendars.map((c) => {
    if (c.closed) return '';
    const stem = safeName(c.name, c.kind === 'VTODO' ? 'Tasks' : 'Calendar');
    for (let n = 1; ; n++) {
      const file = `${n === 1 ? stem : `${stem} (${n})`}.ics`;
      if (!used.has(file.toLowerCase())) {
        used.add(file.toLowerCase());
        return file;
      }
    }
  });
  const out: ZipEntry[] = [{ path: OVERVIEW, data: new TextEncoder().encode(overview(data, files, app, when)) }];
  data.calendars.forEach((c, i) => {
    if (c.closed) return;
    out.push({ path: files[i], data: joined(c.ics) });
    c.separate.forEach((bytes, n) => out.push({ path: `${files[i].slice(0, -4)} - separate/${n + 1}.ics`, data: bytes }));
  });
  return out;
}

function joined(pieces: Uint8Array[]) {
  const out = new Uint8Array(pieces.reduce((sum, p) => sum + p.length, 0));
  let at = 0;
  for (const p of pieces) {
    out.set(p, at);
    at += p.length;
  }
  return out;
}
