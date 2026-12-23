import { useState } from 'react';
import { confirmMember } from '../calendarAccount';
import { shownText } from '../calendarApi';
import type { CalendarSession } from '../calendarSession';

/** A member's key changed. The owner compares the new safety number with them in person or by
 * phone, then confirms it; until then nothing is shared with them and shared calendars stay closed. */
export function ConfirmKeyChange({ session, member, head, name, newAddress, safetyNumber, onConfirmed, onBusy }: {
  session: CalendarSession; member: string; head: string; name: string; newAddress?: string; safetyNumber: string;
  onConfirmed: () => unknown; onBusy?: (busy: boolean) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  async function confirm() {
    setBusy(true);
    onBusy?.(true);
    setError(undefined);
    try {
      await confirmMember(session, member, head, { address: newAddress });
      if (!session.lifetime.signal.aborted) await onConfirmed();
    } catch (e) {
      if (!session.lifetime.signal.aborted) setError(e instanceof Error ? e.message : 'The confirmation failed.');
    } finally {
      if (!session.lifetime.signal.aborted) { setBusy(false); onBusy?.(false); }
    }
  }
  return <div role="alert" className="stack">
    <p><bdi>{name}</bdi>'s encryption key changed. Their new safety number:</p>
    <p className="safety-number">{safetyNumber}</p>
    {newAddress && <p>Their address is now <bdi>{shownText(newAddress)}</bdi>.</p>}
    <p>Ask them in person or by phone whether they reset their account, and compare this number with theirs. Confirm only if it matches.</p>
    <button type="button" disabled={busy} onClick={() => void confirm()}>The numbers match, confirm their new key</button>
    {error && <p>{error}</p>}
  </div>;
}
