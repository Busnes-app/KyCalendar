import { names } from '../brand';
import { LegalFooter } from '../components/LegalFooter';

/** Signed out, but the calendar key could not be deleted from this browser. */
export function KeyLeft({ retrying, retry, signIn }: { retrying: boolean; retry: () => void; signIn: () => void }) {
  return (
    <main className="ky-auth auth-page">
      <div className="ky-auth-body">
        <div className="ky-auth-card">
          <h1>Your calendar key may still be here</h1>
          <div role="alert">
            <p>You’re signed out, but {names.calendar} couldn’t delete your calendar key from this browser.</p>
            <p>If other people use this computer, clear this site’s data in your browser’s settings before you leave it.</p>
          </div>
          <button type="button" className="ky-auth-submit" onClick={() => { if (!retrying) retry(); }} aria-disabled={retrying}>
            {retrying ? 'Trying…' : 'Try to delete it again'}
          </button>
          <button type="button" className="ky-auth-link" onClick={signIn}>Sign in</button>
        </div>
      </div>
      <LegalFooter />
    </main>
  );
}
