import { expect, it } from 'vitest';
import { eventTime, exportFiles, OVERVIEW, overview, safeName, type ExportedCalendar } from './calendarExport';
import type { PersonalItem } from './personalItems';

const bytes = (text: string) => new TextEncoder().encode(text);
const text = (data: Uint8Array) => new TextDecoder().decode(data);
const item = (extra: Partial<PersonalItem> = {}): PersonalItem => ({
  name: 'a.ics', etag: '"1"', partsVersion: 1, title: 'Review', notes: '', date: '20261214T090000', zone: 'Europe/Berlin',
  series_start: '2026-12-14T08:00:00Z', series_end: '2026-12-14T09:00:00Z', all_day: false, repeat: { freq: '', weekdays: [] },
  wire: { uid: 'a', component: 'VEVENT', skeleton: '', sealed: '' }, ...extra,
});
const calendar = (extra: Partial<ExportedCalendar> = {}): ExportedCalendar =>
  ({ name: 'Work', kind: 'VEVENT', ics: [], separate: [], items: [], unreadable: [], ...extra });
const none = { shared: 0, own: 0 };
const when = new Date('2026-12-23T10:00:00Z');
const page = (calendars: ExportedCalendar[], leftOut = none) => {
  const html = overview({ calendars, leftOut }, calendars.map((c) => c.name + '.ics'), 'Calendar', when);
  return { html, doc: new DOMParser().parseFromString(html, 'text/html') };
};

it('writes one file per calendar, in order, under names that are safe and never clash', () => {
  const files = exportFiles({ leftOut: none, calendars: [
    calendar({ ics: [bytes('one '), bytes('two '), bytes('end')] }),
    calendar({ name: 'work', separate: [bytes('alone')] }),
    calendar({ name: '../../etc/passwd' }),
    calendar({ name: 'Overview.html' }),
    calendar({ name: '…', kind: 'VTODO' }),
    calendar({ name: ' . ', kind: 'VTODO' }),
    calendar({ name: 'Closed', closed: true }),
  ] }, 'Calendar', when);
  expect(files.map((f) => f.path)).toEqual([OVERVIEW, 'Work.ics', 'work (2).ics', 'work (2) - separate/1.ics', '_.._etc_passwd.ics',
    'Overview.html.ics', '….ics', 'Tasks.ics']);
  expect(text(files[1].data)).toBe('one two end');
  expect(text(files[3].data)).toBe('alone');
  expect(safeName('con', 'x')).toBe('_con');
});

it('shows an event in its own time zone, a floating one in none, and an all-day one by its last day', () => {
  expect(eventTime(item())).toMatch(/9:00.*10:00.*\(Europe\/Berlin\)$/);
  const floating = eventTime(item({ zone: '' }));
  expect(floating).toMatch(/8:00.*9:00/);
  expect(floating).not.toContain('(');
  expect(eventTime(item({ zone: '', date: '2026-12-14T08:00:00Z' }))).toContain(`(${Intl.DateTimeFormat().resolvedOptions().timeZone})`);
  // A zone this browser doesn't know: the right moment, in the reader's zone, which is named.
  expect(eventTime(item({ zone: 'Customized Time Zone' }))).toContain(`(${Intl.DateTimeFormat().resolvedOptions().timeZone})`);
  const days = eventTime(item({ all_day: true, series_start: '2026-12-24', series_end: '2026-12-27' }));
  expect(days).toMatch(/24.*to.*26/);
  expect(eventTime(item({ all_day: true, series_start: '2026-12-24', series_end: '2026-12-25' }))).not.toContain(' to ');
  expect(eventTime(item({ series_start: undefined, date: '' }))).toContain('see the .ics file');
});

it('shows every text as text: nothing in a title runs or loads', () => {
  const evil = '<img src=x onerror=alert(1)><script>alert(1)</script>&amp;"\'';
  const { html, doc } = page([calendar({ name: evil, items: [item({ title: evil, notes: evil, location: evil, overrides: { [evil]: { title: evil, notes: evil, location: evil } } })] })]);
  expect(doc.querySelectorAll('script, img')).toHaveLength(0);
  expect(doc.querySelector('h2')!.textContent).toBe(evil);
  expect(doc.querySelector('h3')!.textContent).toBe(evil);
  expect(html).toContain("default-src 'none'");
});

it('sorts events by time and shows their repeats and changed days', () => {
  const { doc } = page([calendar({ items: [
    item({ title: 'Later', series_start: '2027-01-01T08:00:00Z', series_end: '2027-01-01T09:00:00Z' }),
    item({ title: '', repeat: { freq: 'weekly', weekdays: ['MO', 'WE'] }, overrides: { '20261221T080000Z': { title: 'Moved review', notes: '', location: 'Room 2' } } }),
  ] })]);
  expect([...doc.querySelectorAll('h3')].map((h) => h.textContent)).toEqual(['No title', 'Later']);
  const facts = doc.querySelector('dl')!.textContent!;
  expect(facts).toContain('Every week on Monday, Wednesday');
  expect(facts).toContain('Moved review\nRoom 2');
  expect(facts).toContain('21');
});

it('shows a task\'s own fields', () => {
  const { doc } = page([calendar({ kind: 'VTODO', items: [item({ title: 'Pay', task: {
    status: 'COMPLETED', completed_at: '2026-12-20T10:00:00Z', percent: 100, priority: 1, due: '2026-12-21', start: '', duration_min: 0,
    estimate_min: 0, tags: ['home', 'money'], parent: '', rrule: 'FREQ=MONTHLY', repeat_from_completion: false, habit: false, reminders: [], created: '', modified: '' } })] })]);
  const facts = doc.querySelector('dl')!.textContent!;
  for (const part of ['Done', 'High', 'home, money', 'Repeats']) expect(facts).toContain(part);
  expect(facts).not.toContain('When');
});

it('says first what is missing, and says nothing when nothing is', () => {
  const { doc } = page([
    calendar({ unreadable: [item({ unreadable: true, wire: { uid: 'x', component: 'VEVENT', skeleton: 'BEGIN:VEVENT\r\nDTSTART;TZID=X:20261230T090000\r\n', sealed: '' } }), item({ unreadable: true })] }),
    calendar({ name: 'Locked', closed: true }),
  ], { shared: 2, own: 1 });
  const missing = doc.querySelector('.missing')!.textContent!;
  expect(missing).toMatch(/2 events in “Work” couldn't be opened.*30.*; no date/);
  expect(missing).toContain("couldn't be opened in this browser. None of its items are here.");
  expect(missing).toContain('1 other calendar of yours');
  expect(missing).toContain('2 calendars that other people share with you');
  expect(missing).toContain('Ask their owners');
  expect(page([calendar()]).doc.querySelector('.missing')).toBeNull();
});
