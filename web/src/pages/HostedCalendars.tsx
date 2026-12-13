import { useEffect, useState } from 'react';
import { personalCalendars } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';
import { LegalFooter } from '../components/LegalFooter';

export function HostedCalendars({ session, signOut }: { session: CalendarSession; signOut: () => Promise<void> }) {
  const [collections, setCollections] = useState<{id:string; name:string}[]>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    const signal = AbortSignal.any([session.lifetime.signal, controller.signal]);
    void personalCalendars(signal, () => session.guard()).then(rows => {
      if (!signal.aborted) setCollections(rows);
    }).catch(() => { if (!signal.aborted) setFailed(true); });
    return () => controller.abort();
  }, [session]);
  return <main className="ky-app">
    <header><h1>My calendars</h1><button type="button" onClick={() => void signOut()}>Sign out</button></header>
    {failed ? <p role="alert">Your calendar collections could not be opened.</p> :
      !collections ? <p role="status">Opening calendars…</p> :
      <ul>{collections.map(c => <li key={c.id}>{c.name}{c.id === session.identity?.defaultCalendarID && <small> (default)</small>}</li>)}</ul>}
    <details><summary>My safety number</summary><p>{session.identity?.safetyNumber}</p></details>
    <LegalFooter />
  </main>;
}
