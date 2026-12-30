/** The newest grant record this browser saw of each shared calendar. A server could serve a calendar's grants
 * as they were before somebody's access ended, and every signature in them would hold: Wasm refuses grants
 * without the record remembered here. It stays after a sign-out, like the record itself. */
export interface GrantMark { sequence: number; hash: string }

const seen = new Map<string, GrantMark>();
const key = (calendar: string) => 'ky-calendar-grant:' + calendar;
let kept = true;

/** With false nothing more is written to this browser's store, only remembered while the page is open. */
export function keepGrantMarks(keep: boolean) { kept = keep; }

function stored(calendar: string): GrantMark | undefined {
  try {
    const [, sequence, hash] = /^(\d{1,15}):([A-Za-z0-9+/]{43}=)$/.exec(localStorage.getItem(key(calendar)) ?? '') ?? [];
    return hash ? { sequence: Number(sequence), hash } : undefined;
  } catch { return undefined; } // no store in this browser
}

function newest(calendar: string) {
  const here = seen.get(calendar), there = stored(calendar);
  return here && there ? (there.sequence > here.sequence ? there : here) : here ?? there;
}

/** The hash of the newest grant record seen of a calendar, '' without one. Read it before the grants are
 * fetched: another page may see a newer record while they are on their way. */
export const seenGrant = (calendar: string) => newest(calendar)?.hash ?? '';

/** Remember a grant record that was verified here, or signed here and stored by the server. */
export function sawGrant(calendar: string, { sequence, hash }: GrantMark) {
  if (sequence <= (newest(calendar)?.sequence ?? 0)) return;
  seen.set(calendar, { sequence, hash });
  if (!kept) return;
  try { localStorage.setItem(key(calendar), `${sequence}:${hash}`); } catch { /* while the page is open */ }
}
