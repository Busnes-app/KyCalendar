import { shownText } from './calendarApi';
import type { Origin } from './calendarWasm';

const line = (text: string) => shownText(text).replace(/\s+/g, ' ').trim();
const nameMost = 100; // what a booking page takes

/** What an entry holds that isn't from its calendar's people, one sentence each: the same in its
 * window and on the export's page. The visitor's address got the confirmation; the name is only what
 * they typed, so it comes second and can't pose as part of the sentence. */
export function originNotes(origin?: Origin): string[] {
  if (!origin) return [];
  const name = [...line((origin.name ?? '').replace(/[“”„‟]/g, ''))].slice(0, nameMost).join(''), email = line(origin.email ?? '');
  const who = (email || 'a visitor') + (name && name !== email ? ` (name given: ${name})` : '');
  return [
    ...(origin.booked ? [`Booked on a booking page by ${who}.`] : []),
    ...(origin.room ? ['The server added the video link.'] : []),
    ...(origin.ended ? ["Saved with a key that people whose access had ended may still have. The app can't tell who wrote it."] : []),
  ];
}
