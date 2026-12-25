import { names } from '../brand';
import { LegalFooter } from '../components/LegalFooter';

/** A browser signed in from before the organisation stopped (403 `org_not_active`). A new sign-in is
 * what opens the export while the organisation is due for deletion or its plan is unpaid. */
export function OrgStopped({ signIn }: { signIn: () => void }) {
  return (
    <main className="ky-auth auth-page">
      <div className="ky-auth-body">
        <div className="ky-auth-card">
          <h1>{names.calendar} isn’t available</h1>
          <p role="status">Your organisation isn’t active in {names.calendar}, or has turned it off for you.</p>
          <p>If its plan ended or isn’t paid, you may still be able to sign in again to export your calendars.</p>
          <button type="button" className="ky-auth-submit" onClick={signIn}>Sign in again</button>
        </div>
      </div>
      <LegalFooter />
    </main>
  );
}
