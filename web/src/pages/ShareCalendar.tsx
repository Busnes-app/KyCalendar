import { useState } from 'react';
import { shareCalendar, type PersonalCalendar, type ShareOutcome } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';

export function ShareCalendar({ calendar, session }: { calendar: PersonalCalendar; session: CalendarSession }) {
  const [email, setEmail] = useState('');
  const [role, setRole] = useState<'reader' | 'editor'>('reader');
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<ShareOutcome>();
  const [error, setError] = useState<string>();

  async function submit() {
    setBusy(true);
    setOutcome(undefined);
    setError(undefined);
    try {
      setOutcome(await shareCalendar(session, calendar, email, role));
    } catch (e) {
      if (!session.lifetime.signal.aborted) setError(e instanceof Error ? e.message : 'Sharing failed.');
    } finally {
      if (!session.lifetime.signal.aborted) setBusy(false);
    }
  }

  return <form onSubmit={e => { e.preventDefault(); void submit(); }}>
    <fieldset className="card stack" disabled={busy}>
      <legend>Share “{calendar.name}”</legend>
      <label className="field">Member's email<input type="email" required maxLength={255} autoComplete="off" value={email} onChange={e => { setEmail(e.target.value); setOutcome(undefined); setError(undefined); }} /></label>
      <label className="field">Access<select value={role} onChange={e => { setRole(e.target.value === 'editor' ? 'editor' : 'reader'); setOutcome(undefined); setError(undefined); }}>
        <option value="reader">Can view</option><option value="editor">Can edit</option>
      </select></label>
      <p className="field-hint">You can share with up to 50 people across your calendars.</p>
      <button type="submit">Share</button>
      {outcome?.shared && <div role="status"><p>Shared. To check you shared with the right person, compare this safety number with theirs:</p><p className="safety-number">{outcome.safetyNumber}</p></div>}
      {outcome && !outcome.shared && <div role="alert"><p>This member's encryption key changed since you last shared with them, so nothing was shared. Their new safety number:</p><p className="safety-number">{outcome.safetyNumber}</p><p>Ask them in person or by phone whether they reset their account before you trust it.</p></div>}
      {error && <p role="alert">{error}</p>}
    </fieldset>
  </form>;
}
