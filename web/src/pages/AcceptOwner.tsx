import { useState } from 'react';
import { confirmMember } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';
import type { ChangedMember } from '../calendarWasm';

/** Someone this account has no calendar from yet shared one. It opens once the user accepts them;
 * from then on this browser notices when their key changes. */
export function AcceptOwner({ session, calendarID, owner, onAccepted }: {
  session: CalendarSession; calendarID: string; owner: ChangedMember; onAccepted: () => unknown;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  async function accept() {
    setBusy(true);
    setError(undefined);
    try {
      await confirmMember(session, owner.account, owner.head, { address: owner.email, shared: calendarID });
      if (!session.lifetime.signal.aborted) await onAccepted();
    } catch (e) {
      if (!session.lifetime.signal.aborted) setError(e instanceof Error ? e.message : 'The calendar could not be opened.');
    } finally {
      if (!session.lifetime.signal.aborted) setBusy(false);
    }
  }
  return <div className="stack">
    <p><bdi>{owner.email}</bdi> shared a calendar with you. Open it only if you know this person and expected it.</p>
    <p>To be sure it is from them, compare this safety number with the one in their Calendar settings, in person or by phone:</p>
    <p className="safety-number">{owner.safetyNumber}</p>
    <button type="button" disabled={busy} onClick={() => void accept()}>{busy ? 'Opening…' : 'Open calendar'}</button>
    {error && <p role="alert">{error}</p>}
  </div>;
}
