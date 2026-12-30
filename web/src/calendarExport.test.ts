import { expect, it } from 'vitest';
import { eventTime, exportFiles, OVERVIEW, overview, safeName, type ExportedCalendar, type LeftOut } from './calendarExport';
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
const page = (calendars: ExportedCalendar[], leftOut: LeftOut = none) => {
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
    calendar({ name: 'Closed', closed: { id: 'c', why: '' } }),
  ] }, 'Calendar', when);
  expect(files.map((f) => f.path)).toEqual([OVERVIEW, 'Work.ics', 'work (2).ics', 'work (2) - separate/1.ics', '_.._etc_passwd.ics',
    'Overview.html.ics', '….ics', 'Tasks.ics']);
  expect(text(files[1].data)).toBe('one two end');
  expect(text(files[3].data)).toBe('alone');
  expect(safeName('con', 'x')).toBe('_con');
  // Every character that turns the reading direction, so a name reads as what it is.
  for (const c of '\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069') expect(safeName(`a${c}b`, 'x')).toBe('a_b');
});

it('shows an event in its own time zone, a floating one in none, and an all-day one by its last day', () => {
  expect(eventTime(item())).toMatch(/9:00.*10:00.*\(Europe\/Berlin\)$/);
  // A floating time was read in this browser's zone, so it shows as the time it was written as.
  const wall = (time: string) => new Date(time).toISOString();
  const floating = eventTime(item({ zone: '', series_start: wall('2026-12-14T08:00:00'), series_end: wall('2026-12-14T09:00:00') }));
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

it('says what comes from a visitor, from the server or from somebody without access, and turns no text around', () => {
  const booked = { booked: true, room: true, ended: false, name: 'Eve\u202e\n<b>', email: 'eve@example.test' };
  const { html, doc } = page([calendar({ items: [item({ title: 'A\u202eB', origin: booked }), item({ title: 'Plain' })] }),
    calendar({ kind: 'VTODO', items: [item({ origin: { booked: false, room: false, ended: true } })] })]);
  const from = [...doc.querySelectorAll('article')].map((a) => [...a.querySelectorAll('dt')].filter((d) => d.textContent === 'From').map((d) => d.nextElementSibling!.textContent));
  expect(from).toEqual([['Booked on a booking page by eve@example.test (name given: Eve <b>).\nThe server added the video link.'], [], ["Saved with a key that people whose access had ended may still have. The app can't tell who wrote it."]]);
  expect(html).not.toMatch(/\p{Bidi_Control}/u);
  expect(doc.querySelector('h3')!.textContent).toBe('AB');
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

it('shows a moved occurrence with the time it had and the one it has', () => {
  const weekly = { repeat: { freq: 'weekly', weekdays: ['MO'] } };
  const own = { title: 'Own', notes: '', location: '' };
  const lines = (extra: Partial<PersonalItem>) => {
    const { doc } = page([calendar({ items: [item({ ...weekly, ...extra })] })]);
    const at = [...doc.querySelectorAll('dt')].find((d) => d.textContent!.startsWith('Changed on'))!;
    return [at.textContent!, ...at.nextElementSibling!.textContent!.split('\n')];
  };
  const timed = (start: string, end: string, was_end: string, zone = 'Europe/Berlin') => ({ ...own, start, end, was_end, all_day: false, zone, floating: false });
  // 23:30 UTC is the next day in Berlin.
  const late = lines({ series_start: '2026-12-13T23:30:00Z', series_end: '2026-12-14T00:30:00Z',
    overrides: { '20261220T233000Z': timed('2026-12-22T10:00:00Z', '2026-12-22T11:00:00Z', '2026-12-21T00:30:00Z') } });
  expect(late[0]).toMatch(/21/);
  expect(late[1]).toMatch(/^Was: .*21.*12:30.* to .*1:30.*\(Europe\/Berlin\)$/);
  expect(late[2]).toMatch(/^Now: .*22.*11:00.* to .*12:00.*\(Europe\/Berlin\)$/);
  expect(late[3]).toBe('Own');
  // Only the text changed: no times. Only the end changed: both.
  expect(lines({ overrides: { '20261221T080000Z': timed('2026-12-21T08:00:00Z', '2026-12-21T09:00:00Z', '2026-12-21T09:00:00Z') } })).toHaveLength(2);
  expect(lines({ overrides: { '20261221T080000Z': timed('2026-12-21T08:00:00Z', '2026-12-21T09:30:00Z', '2026-12-21T09:00:00Z') } })[2]).toMatch(/^Now: .*10:30/);
  // An occurrence of another length than the series: the end it had, or only its start when that isn't known.
  const moved = timed('2026-12-22T08:00:00Z', '2026-12-22T11:00:00Z', '2026-12-21T11:00:00Z');
  expect(lines({ overrides: { '20261221T080000Z': moved } })[1]).toMatch(/^Was: .*21.*9:00.* to .*12:00/);
  expect(lines({ overrides: { '20261221T080000Z': { ...moved, was_end: undefined } } })[1]).not.toContain(' to ');
  const day = { all_day: true, series_start: '2026-12-14', series_end: '2026-12-15', zone: '', date: '2026-12-14' };
  expect(lines({ ...day, overrides: { '20261221': { ...own, start: '2026-12-23', end: '2026-12-25', was_end: '2026-12-22', all_day: true } } }).slice(1, 3))
    .toEqual([expect.stringMatching(/^Was: .*21, 2026$/), expect.stringMatching(/^Now: .*23, 2026 to .*24, 2026$/)]);
  const wall = (time: string) => new Date(time).toISOString();
  const floating = lines({ zone: '', overrides: { '20261221T080000': { ...timed(wall('2026-12-21T12:00:00'), wall('2026-12-21T13:00:00'), wall('2026-12-21T09:00:00'), ''), floating: true } } });
  expect(floating[1]).toMatch(/21.*8:00.* to .*9:00/);
  expect(floating[2]).toMatch(/12:00.* to .*1:00/);
  expect(floating.join()).not.toContain('(');
  const off = page([calendar({ items: [item({ ...weekly, overrides: { '20261221T080000Z': { ...own, cancelled: true } } })] })]).doc;
  expect([...off.querySelectorAll('dt')].some((d) => d.textContent!.startsWith('Cancelled on'))).toBe(true);
  // A time that doesn't read is not passed off as the old one.
  expect(lines({ overrides: { '20261221T080000Z': own } })[2]).toBe('Now: Time not readable here; see the .ics file');
});

it('says as of when each calendar is', () => {
  const { doc } = page([calendar({ asOf: new Date('2026-12-23T09:15:00Z') }), calendar({ name: 'B', asOf: new Date('2026-12-23T09:47:00Z') })]);
  const [a, b] = [...doc.querySelectorAll('section > p')].map((p) => p.textContent!);
  expect(a).toMatch(/Contents as of .*:15/);
  expect(b).toMatch(/Contents as of .*:47/);
  expect(doc.body.textContent).toContain('Later changes, and calendars added while the export ran, are not in it.');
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
    calendar({ name: 'Locked', closed: { id: 'cal-7', why: "its key or its name doesn't open with your key" } }),
  ], { shared: 2, own: 1, named: [{ name: '<b>Garden', owner: 'ann@example.test' }] });
  const missing = doc.querySelector('.missing')!.textContent!;
  expect(missing).toMatch(/2 events in “Work” couldn't be opened.*30.*; no date\. Their encrypted contents don't open/);
  expect(missing).toContain("couldn't be opened: its key or its name doesn't open with your key. None of its items are here. Its ID is cal-7.");
  expect(missing).toContain('1 other calendar of yours');
  expect(missing).toContain('2 calendars that other people share with you');
  expect(missing).toContain('Ask their owners');
  expect(missing).toContain("“<b>Garden”, shared with you by ann@example.test, isn't in this export. Ask the owner for a copy.");
  expect(page([calendar()]).doc.querySelector('.missing')).toBeNull();
});
