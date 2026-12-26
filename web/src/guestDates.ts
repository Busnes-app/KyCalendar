import type { SealedInvite } from './calendarWasm';

/** Single dates of a series with guests. A date is named by its occurrence key: the start the series gives it,
 * 20261221 for whole days, 20261221T090000Z in UTC, without the Z in the reader's own time. */

/** The start in a key, in milliseconds; whole days are counted in UTC. NaN for anything else. */
export function keyTime(key: string, allDay = !key.includes('T')): number {
  const m = /^(\d{4})(\d\d)(\d\d)(?:T(\d\d)(\d\d)(\d\d)(Z?))?$/.exec(key);
  if (!m) return NaN;
  const day = `${m[1]}-${m[2]}-${m[3]}`;
  return Date.parse(allDay || !m[4] ? day : `${day}T${m[4]}:${m[5]}:${m[6]}${m[7]}`);
}

/** The day a date is on now, for somebody who reads it: `starts` is when it was moved to. */
export function dayWords(key: string, starts?: string): string {
  const day = starts || (key.includes('T') ? '' : `${key.slice(0, 4)}-${key.slice(4, 6)}-${key.slice(6, 8)}`);
  // A day without a time is that day everywhere.
  const at = /^\d{4}-\d\d-\d\d$/.test(day) ? new Date(day + 'T00:00') : new Date(starts || keyTime(key));
  return Number.isNaN(at.getTime()) ? 'One date' : at.toLocaleDateString([], { dateStyle: 'medium' });
}

export const unanswered = (answer: string | undefined) => !answer || answer === 'NEEDS-ACTION';

/** The account's own answer to one date of somebody else's event. */
export const answerOn = (invite: SealedInvite, key: string | undefined) => invite.dates?.find((d) => d.date === key)?.answer ?? invite.answer;
