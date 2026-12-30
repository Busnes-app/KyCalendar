import { names } from '../brand';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { LegalFooter } from '../components/LegalFooter';

export function CalendarKeyScreen({ notice, issuer, signOut, checking, exporting = false, ended = false, unaddressed = false, mismatch = false }: {
  /** Something to know before leaving this page. */
  notice?: ReactNode;
  issuer?: string; signOut: () => Promise<void>; checking: boolean;
  /** An export-only sign-in, which can't open the keyring settings. */
  exporting?: boolean;
  /** It was in use and is over: what the next sign-in opens isn’t known here. */
  ended?: boolean;
  /** The member has no mailbox address yet, and their keys are made for one. */
  unaddressed?: boolean;
  /** The key this sign-in brought doesn't open the account's calendars, and this browser has no other. */
  mismatch?: boolean;
}) {
  const settingsURL = issuer && URL.canParse(issuer) ? new URL(issuer) : undefined;
  const keyringSettings = settingsURL?.protocol === 'https:' ? settingsURL.origin + '/#/settings/keyring' : undefined;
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
          {notice}
          <h1>{ended ? 'Your session ended' : unaddressed ? 'Your address isn’t ready yet' : mismatch ? 'Your calendar can’t be opened here' : 'Unlock Calendar'}</h1>
          <p role="status">{unaddressed ? `Calendar needs your ${names.mail} address before it can be set up. Ask your administrator to add it, then sign in again.` : ended ? 'Sign in again to go on.' : mismatch ? 'Your encryption key was replaced, and it doesn’t open your calendar yet. Nothing in your calendar was changed. If it still opens in another browser, don’t sign out there. Go to Settings, then Account, in that browser and choose Get my new key. After that, sign in here again.' : checking ? 'Opening your Calendar key…' : `Sign in with your encryption key to ${exporting ? 'export your calendars' : 'open your calendar'}.`}</p>
          {!checking && !ended && !unaddressed && !mismatch && <p>If you lose your Emergency Kit and access to every trusted browser, you’ll permanently lose access to your encrypted calendar.</p>}
          {!checking && !exporting && keyringSettings && <a href={keyringSettings} referrerPolicy="no-referrer">Suite keyring settings</a>}
          {failed && <p role="alert">Sign-in could not start. Try again.</p>}
          {!checking && <button className="ky-auth-submit" type="button" aria-disabled={busy} onClick={() => void unlock()}>
            {busy ? 'Starting sign-in…' : ended || unaddressed || mismatch ? 'Sign in again' : 'Unlock with ' + names.account}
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
