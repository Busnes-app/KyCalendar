import { useEffect, useState } from 'react';
import { calendarMembers, changeAccess, shareCalendar, type PersonalCalendar } from '../calendarAccount';
import { shownText } from '../calendarApi';
import type { CalendarSession } from '../calendarSession';
import type { CalendarMember } from '../calendarWasm';

const unconfirmed = 'Calendar could not confirm the change. Try again.';

/** Ends one person's access to a calendar of the user's own, after asking. */
export function StopSharing({ calendar, session, account, who, disabled, onBusy, onDone }: {
  calendar: PersonalCalendar; session: CalendarSession; account: string; who: string; disabled?: boolean;
  onBusy?: (busy: boolean) => void; onDone: (error?: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  async function stop() {
    const name = calendar.named ? `The calendar keeps the name “${calendar.name}”.` : 'You may have to name the calendar again afterwards.';
    if (!window.confirm(`Stop sharing “${calendar.name}” with ${who}? They lose access right away and see nothing new. They may still have what they opened before. ${name}`)) return;
    const working = (now: boolean) => { setBusy(now); onBusy?.(now); };
    working(true);
    let failed: string | undefined;
    try { await changeAccess(session, calendar, account, '', calendar.named ? calendar.name : ''); }
    catch (e) { failed = e instanceof Error ? e.message : unconfirmed; }
    if (session.lifetime.signal.aborted) return;
    working(false);
    onDone(failed);
  }
  return <button type="button" className="btn-danger btn-sm" disabled={busy || disabled} aria-label={`Stop sharing with ${who}`} onClick={() => void stop()}>
    {busy ? 'Stopping…' : 'Stop sharing'}
  </button>;
}

/** Whom the user shares a calendar with: change what they may do, or stop. Without `canShare` nobody's
 * access can be raised, and an empty list says so, since nothing else is on the page. */
export function SharedWith({ calendar, session, canShare, onChanged }: {
  calendar: PersonalCalendar; session: CalendarSession; canShare: boolean; onChanged: () => void;
}) {
  const [members, setMembers] = useState<CalendarMember[]>();
  const [unread, setUnread] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  // Read again whenever the calendar was.
  useEffect(() => {
    let current = true;
    const is = () => current && !session.lifetime.signal.aborted;
    calendarMembers(session, calendar).then(
      (found) => { if (is()) { setMembers(found); setUnread(false); } },
      () => { if (is()) setUnread(true); },
    );
    return () => { current = false; };
  }, [session, calendar]);

  // onChanged reads the calendar again, and with it this list.
  function done(failed?: string) {
    setError(failed);
    onChanged();
  }
  async function allow(m: CalendarMember, role: 'reader' | 'editor') {
    setBusy(true);
    let failed: string | undefined;
    try {
      if (role === 'reader' && m.role !== 'reader') await changeAccess(session, calendar, m.account, role);
      else if (!(await shareCalendar(session, calendar, m.email, role)).shared) {
        failed = `${shownText(m.email)}'s encryption key changed. Close this and review the change first.`;
      }
    } catch (e) {
      failed = e instanceof Error ? e.message : unconfirmed;
    }
    if (session.lifetime.signal.aborted) return;
    setBusy(false);
    done(failed);
  }

  const none = !canShare && !unread && members?.length === 0;
  if (!error && !unread && !none && !members?.length) return null;
  return <section className="card stack" aria-label="Shared with">
    <h3>Shared with</h3>
    {!!members?.length && <ul className="kc-members">
      {members.map((m) => {
        const who = shownText(m.email || m.account);
        const role = m.role === 'reader' ? 'reader' : 'editor';
        return <li key={m.account}>
          <span><bdi>{who}</bdi>{m.waiting && <small> · can't open all of it yet</small>}</span>
          {m.waiting && m.email && <button type="button" className="btn-secondary btn-sm" disabled={busy} aria-label={`Finish sharing with ${who}`} onClick={() => void allow(m, role)}>Finish</button>}
          <select aria-label={`Access for ${who}`} value={role} disabled={busy || (role === 'reader' && (!canShare || m.waiting || !m.email))}
            onChange={(e) => void allow(m, e.target.value === 'editor' ? 'editor' : 'reader')}>
            <option value="reader">Can view</option><option value="editor">Can edit</option>
          </select>
          <StopSharing calendar={calendar} session={session} account={m.account} who={who} disabled={busy} onBusy={setBusy} onDone={done} />
        </li>;
      })}
    </ul>}
    {none && <p>Not shared with any one person right now.</p>}
    {unread && <p role="alert">Calendar could not read who this is shared with. Close this and try again.</p>}
    {error && <p role="alert">{error}</p>}
  </section>;
}
