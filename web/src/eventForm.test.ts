import { describe, expect, it } from 'vitest';
import { bodyFromForm, emptyForm, fixedDay, formFromEvent, localDate, localDateTime, moveStart, parseLocal, parseNewLink, startDay, validZone } from './eventForm';
import type { EventInfo } from './calendarApi';

const base: EventInfo = {
  calendar_id: 'cal_1', uid: 'u1', recurrence_id: '20261012T070000Z', etag: 'e1', title: 'Standup',
  location: 'Room 1', description: 'd', start: '2026-10-12T09:00:00+02:00', end: '2026-10-12T10:00:00+02:00',
  series_start: '2026-10-05T09:00:00+02:00', series_end: '2026-10-05T10:00:00+02:00', all_day: false,
  recurring: true, repeat: { freq: 'weekly', weekdays: ['MO'] }, zone: 'Europe/Berlin', editable: true,
};

describe('eventForm', () => {
  it('edits all occurrences from the series start, one occurrence from its own', () => {
    const all = formFromEvent(base, 'all');
    const one = formFromEvent(base, 'this');
    expect(parseLocal(all.start).getTime()).toBe(new Date('2026-10-05T07:00:00Z').getTime());
    expect(parseLocal(one.start).getTime()).toBe(new Date('2026-10-12T07:00:00Z').getTime());
    expect(all.freq).toBe('weekly');
    expect(all.weekdays).toEqual(['MO']);
  });

  it('fills a changed occurrence with its own text, and the series with the series text', () => {
    const own = { ...base, title: 'Own', description: 'own', location: 'B', series_text: { title: 'Standup', description: 'd', location: 'Room 1' } };
    expect(formFromEvent(own, 'this')).toMatchObject({ title: 'Own', description: 'own', location: 'B' });
    expect(formFromEvent(own, 'all')).toMatchObject({ title: 'Standup', description: 'd', location: 'Room 1' });
  });

  it('falls back to the occurrence times when there is no series master', () => {
    const f = formFromEvent({ ...base, series_start: '', series_end: '' }, 'all');
    expect(parseLocal(f.start).getTime()).toBe(new Date('2026-10-12T07:00:00Z').getTime());
    expect(parseLocal(f.end).getTime()).toBe(new Date('2026-10-12T08:00:00Z').getTime());
  });

  it('turns a timed form into an API body with instants and a zone', () => {
    const f = { ...emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_1'), title: 'A' };
    const b = bodyFromForm(f, 'Europe/Berlin');
    expect(typeof b).not.toBe('string');
    if (typeof b === 'string') return;
    expect(new Date(b.start).getTime()).toBe(new Date('2026-10-07T09:00:00Z').getTime());
    expect(b.zone).toBe('Europe/Berlin');
    expect(b.all_day).toBe(false);
    expect(b.repeat).toEqual({ freq: '' });
  });

  it('uses inclusive all-day end dates in the form and exclusive ones on the wire', () => {
    const f = emptyForm(new Date(2026, 9, 7), new Date(2026, 9, 9), true, 'cal_1');
    expect(f.end).toBe('2026-10-08');
    const b = bodyFromForm({ ...f, title: 'Trip' }, 'UTC');
    if (typeof b === 'string') throw new Error(b);
    expect([b.start, b.end, b.all_day, b.zone]).toEqual(['2026-10-07', '2026-10-09', true, undefined]);
  });

  it('refuses an end before the start and keeps custom rules', () => {
    const f = emptyForm(new Date('2026-10-07T10:00:00Z'), new Date('2026-10-07T09:00:00Z'), false, 'cal_1');
    expect(bodyFromForm(f, 'UTC')).toBe('End must not be before start');
    const custom = formFromEvent({ ...base, repeat: { freq: 'custom' } }, 'all');
    const b = bodyFromForm(custom, 'Europe/Berlin', 'all');
    if (typeof b === 'string') throw new Error(b);
    expect(b.repeat).toEqual({ freq: 'custom' });
    expect(b.scope).toBe('all');
  });

  it('keeps the first date among the days of a weekly series', () => {
    const late = localDateTime(new Date('2026-10-05T23:30:00Z')); // Monday in London is Tuesday in Auckland
    expect([startDay({ start: late, allDay: false }, 'UTC'), startDay({ start: late, allDay: false }, 'Pacific/Auckland')]).toEqual(['MO', 'TU']);
    expect(startDay({ start: '2026-10-05', allDay: true }, 'Pacific/Auckland')).toBe('MO');
    expect(startDay({ start: '', allDay: false }, 'UTC')).toBe('');

    const mondays = formFromEvent(base, 'all');
    expect(fixedDay(mondays, 'Europe/Berlin', mondays)).toBe('MO');
    const tuesday = { start: mondays.start.replace('-05', '-06'), allDay: false };
    expect(moveStart(mondays, tuesday, 'Europe/Berlin')).toEqual(['TU']);
    expect(moveStart(mondays, { ...tuesday, start: '' }, 'Europe/Berlin')).toEqual(['MO']);
    expect(moveStart({ ...mondays, weekdays: ['MO', 'WE'] }, tuesday, 'Europe/Berlin')).toEqual(['MO', 'WE']);
    expect(moveStart({ ...mondays, weekdays: [] }, tuesday, 'Europe/Berlin')).toEqual([]);

    // Stored otherwise: left alone until its start or its days change.
    const stored = { ...mondays, weekdays: ['TH', 'TU'] };
    expect(fixedDay({ ...stored, title: 'New', weekdays: ['TU', 'TH'] }, 'Europe/Berlin', stored)).toBe('');
    expect(fixedDay({ ...stored, weekdays: ['TU'] }, 'Europe/Berlin', stored)).toBe('MO');
    expect(fixedDay({ ...stored, ...tuesday }, 'Europe/Berlin', stored)).toBe('TU');
  });

  it('reads years 0-99 as themselves, not 19xx', () => {
    const d = parseLocal('0099-03-04T10:30');
    expect([d.getFullYear(), d.getMonth(), d.getDate(), d.getHours(), d.getMinutes()]).toEqual([99, 2, 4, 10, 30]);
    expect(parseLocal('0005-01-02').getFullYear()).toBe(5);
  });

  it('asks for a start and end when either is empty or invalid', () => {
    const timed = { ...emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_1'), start: '' };
    expect(bodyFromForm(timed, 'UTC')).toBe('Enter a start and end');
    const allDay = { ...emptyForm(new Date(2026, 9, 7), new Date(2026, 9, 9), true, 'cal_1'), end: '' };
    expect(bodyFromForm(allDay, 'UTC')).toBe('Enter a start and end');
  });

  it('accepts only IANA zones the browser knows', () => {
    expect(validZone('Europe/Berlin')).toBe(true);
    expect(validZone('Eastern Standard Time')).toBe(false);
    expect(validZone('')).toBe(false);
    expect(localDate(new Date(2026, 0, 2))).toBe('2026-01-02');
  });
});

describe('parseNewLink', () => {
  it('reads title, body and attendees as plain text', () => {
    const l = parseNewLink('?title=Plan%20%3Cb%3Eit%3C%2Fb%3E&body=Line%201%0ALine%202&attendees=ann%40example.com,%20bob%40example.com,ANN%40example.com');
    expect(l).toEqual({ title: 'Plan <b>it</b>', description: 'Line 1\nLine 2', attendees: ['ann@example.com', 'bob@example.com'] });
  });

  it('drops anything out of bounds or malformed', () => {
    const big = 'é'.repeat(128); // 256 bytes
    const many = Array.from({ length: 120 }, (_, i) => `p${i}@example.com`).join(',');
    const l = parseNewLink(`?title=${encodeURIComponent(big)}&body=${encodeURIComponent('x'.repeat(2001))}&attendees=${encodeURIComponent('not-an-address,a@b,"x"@y,' + many)}`);
    expect(l.title).toBe('');
    expect(l.description).toBe('');
    expect(l.attendees[0]).toBe('a@b');
    expect(l.attendees).toHaveLength(100);
    expect(parseNewLink('?title=a%0Ab&body=%00').title).toBe('');
    expect(parseNewLink('?body=%00')).toEqual({ title: '', description: '', attendees: [] });
    expect(parseNewLink('')).toEqual({ title: '', description: '', attendees: [] });
  });
});
