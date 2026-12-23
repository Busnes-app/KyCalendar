import { useSyncExternalStore } from 'react';

/** What a browser says that hides its time zone (LibreWolf, or Firefox with resistFingerprinting). Somebody may really be there, so they are asked once. */
const NEUTRAL = ['UTC', 'Etc/UTC', 'GMT', 'Etc/GMT', 'Atlantic/Reykjavik'];
const KEY = 'ky-page-time';

type Answer = 'right' | 'wrong' | null;
// One answer for every notice on the page. A browser that keeps nothing asks again on the next visit.
let answer: Answer = null;
try { const kept = localStorage.getItem(KEY); if (kept === 'right' || kept === 'wrong') answer = kept; } catch { /* asks */ }
const listeners = new Set<() => void>();
const subscribe = (listener: () => void) => { listeners.add(listener); return () => { listeners.delete(listener); }; };
const say = (next: Answer) => {
  answer = next;
  try { localStorage.setItem(KEY, next!); } catch { /* for this visit */ }
  for (const listener of listeners) listener();
};

/** Asks whether the page's time is right when the browser hides its zone. After a no it says how to allow it, and warns until it is. */
export function ZoneNotice() {
  const said = useSyncExternalStore(subscribe, () => answer);
  if (said === 'right' || !NEUTRAL.includes(Intl.DateTimeFormat().resolvedOptions().timeZone)) return null;
  const time = <strong>{new Date().toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' })}</strong>;
  return (
    <div className="zone-notice" role="group" aria-label="Time zone">
      {said === null ? <p>It is {time} for this page. Is that right?</p> : (
        <>
          <p><strong>Times here are wrong.</strong> Your browser hides your time zone, so events are shown and saved at the wrong time. For this page it is {time}.</p>
          <p>To allow it for this site in Firefox or LibreWolf, open <code>about:config</code>, add <code>{location.hostname}</code> to <code>privacy.resistFingerprinting.exemptedDomains</code> and reload this page.</p>
        </>
      )}
      <button type="button" className="btn-secondary btn-sm" onClick={() => say('right')}>{said === null ? 'Yes' : 'The time is right'}</button>
      {said === null && <button type="button" className="btn-secondary btn-sm" onClick={() => say('wrong')}>No</button>}
    </div>
  );
}
