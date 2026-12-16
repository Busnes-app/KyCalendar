import { useState } from 'react';
import { shareCalendar, type PersonalCalendar, type ShareOutcome } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';
import { ConfirmKeyChange } from './ConfirmKeyChange';

export function ShareCalendar({ calendar, session, onMembersChanged }: {
  calendar: PersonalCalendar; session: CalendarSession; onMembersChanged?: () => void;
}) {
  const [email, setEmail] = useState('');
  const [role, setRole] = useState<'reader' | 'editor'>('reader');
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<ShareOutcome>();
  const [error, setError] = useState<string>();

  // A confirmation keeps the whole form disabled until the retried share is done, so what it
  // shares is what the form shows.
  const [confirming, setConfirming] = useState(false);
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
    <fieldset className="card stack" disabled={busy || confirming}>
      <legend>Share “{calendar.name}”</legend>
      <label className="field">Member's email<input type="email" required maxLength={255} autoComplete="off" value={email} onChange={e => { setEmail(e.target.value); setOutcome(undefined); setError(undefined); }} /></label>
      <label className="field">Access<select value={role} onChange={e => { setRole(e.target.value === 'editor' ? 'editor' : 'reader'); setOutcome(undefined); setError(undefined); }}>
        <option value="reader">Can view</option><option value="editor">Can edit</option>
      </select></label>
      <p className="field-hint">You can share with up to 50 people across your calendars.</p>
      <button type="submit">Share</button>
      {outcome?.shared && <div role="status"><p>Shared. To check you shared with the right person, compare this safety number with theirs:</p><p className="safety-number">{outcome.safetyNumber}</p></div>}
      {outcome && !outcome.shared && <>
        <p role="status">Nothing was shared.</p>
        <ConfirmKeyChange session={session} member={outcome.member} head={outcome.head} name={email} safetyNumber={outcome.safetyNumber} onBusy={setConfirming}
          onConfirmed={async () => { onMembersChanged?.(); await submit(); }} />
      </>}
      {error && <p role="alert">{error}</p>}
    </fieldset>
  </form>;
}
