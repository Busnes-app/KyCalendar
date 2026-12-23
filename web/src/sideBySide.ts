/** How many shared calendars load at a time, and how many are opened at all. */
export const sharedLoads = 4;
export const sharedMost = 50;
/** How long opening one shared calendar, and reading its items, may take (ms). */
export const sharedOpenLimit = 10_000;
export const sharedReadLimit = 60_000;
/** How long a view waits for shared calendars before it shows the user's own without them (ms). */
export const sharedWait = 300;
/** How often a visible page asks which calendars are still shared with this account (ms). */
export const sharedCheck = 5 * 60_000;

/** Runs `work` for at most `limit` ms: then its signal aborts, and this rejects even when the work
 * doesn't notice. */
export async function inTime<T>(signal: AbortSignal, limit: number, work: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const late = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const over = new Promise<never>((_, reject) => {
    timer = setTimeout(() => { reject(new Error('Calendar took too long to answer.')); late.abort(); }, limit);
  });
  try {
    return await Promise.race([work(AbortSignal.any([signal, late.signal])), over]);
  } finally {
    clearTimeout(timer);
  }
}

/** Starts `work` unless `signal` has aborted, and stops waiting for it once it does. The work itself
 * goes on: others may be waiting for it too. */
export async function unless<T>(signal: AbortSignal, work: () => Promise<T>): Promise<T> {
  signal.throwIfAborted();
  let stop = () => {};
  const over = new Promise<never>((_, reject) => { stop = () => reject(signal.reason); });
  signal.addEventListener('abort', stop, { once: true });
  try {
    return await Promise.race([work(), over]);
  } finally {
    signal.removeEventListener('abort', stop);
  }
}

/** Runs `work` on every item, at most `limit` at a time. Results keep the items' order. */
export async function sideBySide<T, R>(items: readonly T[], limit: number, work: (item: T) => Promise<R>): Promise<R[]> {
  const out = new Array<R>(items.length);
  let next = 0;
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, async () => {
    while (next < items.length) {
      const i = next++;
      out[i] = await work(items[i]);
    }
  }));
  return out;
}
