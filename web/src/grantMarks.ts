/** The newest grant record this browser saw of each shared calendar. A server could serve a calendar's grants
 * as they were before somebody's access ended, and every signature in them would hold: Wasm refuses grants
 * without the record remembered here. It stays after a sign-out, like the record itself.
 * Each record has an item of its own, its sequence in the name: this store can't compare and write in one
 * step, so with one item for all, a tab with an older record could write over what another tab just saw. */
export interface GrantMark { sequence: number; hash: string }

const seen = new Map<string, GrantMark>();
const prefix = (calendar: string) => `ky-calendar-grant:${calendar}:`;
let kept = true;

/** With false nothing more is written to this browser's store, only remembered while the page is open. */
export function keepGrantMarks(keep: boolean) { kept = keep; }

/** The records this browser's store holds of a calendar. */
function stored(calendar: string): GrantMark[] {
  try {
    const start = prefix(calendar);
    return Object.keys(localStorage).filter((k) => k.startsWith(start) && /^\d{1,15}$/.test(k.slice(start.length)))
      .map((k) => ({ sequence: Number(k.slice(start.length)), hash: localStorage.getItem(k) ?? '' }))
      .filter(({ hash }) => /^[A-Za-z0-9+/]{43}=$/.test(hash));
  } catch { return []; } // no store in this browser
}

function newest(calendar: string) {
  const here = seen.get(calendar), there = stored(calendar).sort((a, b) => b.sequence - a.sequence)[0];
  return here && there ? (there.sequence > here.sequence ? there : here) : here ?? there;
}

/** The hash of the newest grant record seen of a calendar, '' without one. */
export const seenGrant = (calendar: string) => newest(calendar)?.hash ?? '';

/** Remember a grant record that was verified here, or signed here and stored by the server. */
export function sawGrant(calendar: string, { sequence, hash }: GrantMark) {
  if (sequence <= (newest(calendar)?.sequence ?? 0)) return;
  seen.set(calendar, { sequence, hash });
  if (!kept) return;
  try {
    localStorage.setItem(prefix(calendar) + sequence, hash);
    // Only what is older than a record that is stored goes, whichever tab wrote it.
    for (const older of stored(calendar)) if (older.sequence < sequence) localStorage.removeItem(prefix(calendar) + older.sequence);
  } catch { /* while the page is open */ }
}
