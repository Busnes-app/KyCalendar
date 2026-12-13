import { useEffect, useRef, useState } from 'react';
import { LegalFooter } from '../components/LegalFooter';

export function CalendarKeyScreen({ issuer, signOut, signingAdmin, unlocked, checking }: {
  issuer?: string; signOut: () => Promise<void>; signingAdmin: boolean; unlocked: boolean; checking: boolean;
}) {
  const attempt = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  useEffect(() => () => attempt.current?.abort(), []);

  async function unlock() {
    if (attempt.current) return;
    const controller = new AbortController();
    attempt.current = controller;
    setBusy(true);
    setFailed(false);
    try {
      const { startCalendarLogin } = await import('../calendarLogin');
      await startCalendarLogin(issuer, '/', true, false, controller.signal);
    } catch {
      if (!controller.signal.aborted) setFailed(true);
    } finally {
      if (!controller.signal.aborted) setBusy(false);
      attempt.current = null;
    }
  }

  return (
    <main className="ky-auth auth-page">
      <div className="ky-auth-body">
        <div className="ky-auth-card">
          <h1>{signingAdmin ? 'Calendar approvals' : 'Unlock Calendar'}</h1>
          <p role="status">{checking ? 'Opening your Calendar key…' : unlocked ? 'Your signing key is unlocked.' :
            signingAdmin ? 'Unlock your signing key to approve changes for your organization.' : 'Sign in with your encryption key to open your calendar.'}</p>
          {failed && <p role="alert">Sign-in could not start. Try again.</p>}
          {!checking && !unlocked && <button className="ky-auth-submit" type="button" aria-disabled={busy} onClick={() => void unlock()}>
            {busy ? 'Starting sign-in…' : 'Unlock with Krotri Account'}
          </button>}
          <button className="ky-auth-link" type="button" onClick={() => {
            attempt.current?.abort();
            void signOut();
          }}>Sign out</button>
        </div>
      </div>
      <LegalFooter />
    </main>
  );
}
