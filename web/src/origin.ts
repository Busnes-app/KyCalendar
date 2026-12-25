import { shownText } from './calendarApi';
import type { Origin } from './calendarWasm';

const line = (text: string) => shownText(text).replace(/\s+/g, ' ').trim();

/** What an entry holds that isn't from its calendar's people, one sentence each: the same in its
 * window and on the export's page. The visitor's name is what they typed, so their address, which
 * got the confirmation, always stands beside it. */
export function originNotes(origin?: Origin): string[] {
  if (!origin) return [];
  const [name, email] = [line(origin.name ?? ''), line(origin.email ?? '')];
  const who = name && email && name !== email ? `“${name}” (${email})` : email || (name && `“${name}”`) || 'a visitor';
  return [
    ...(origin.booked ? [`Booked on a booking page by ${who}.`] : []),
    ...(origin.room ? ['The server added the video link.'] : []),
    ...(origin.ended ? ['Written by somebody whose access had ended.'] : []),
  ];
}
