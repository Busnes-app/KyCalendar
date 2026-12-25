import { names } from '../brand';
import type { CalendarSession } from '../calendarSession';
import { LegalFooter } from '../components/LegalFooter';
import { ExportCalendars } from './ExportCalendars';

/** All that a sign-in shows while its organisation waits for its deletion or its plan is paused. `session` is missing for
 * somebody who never set up an encrypted calendar. */
export function ExportOnly({ leaving, session, signOut }: { leaving: boolean; session?: CalendarSession; signOut: () => Promise<void> }) {
  return (
    <main className="ky-content export-only">
      <h1>{names.calendar}</h1>
      {leaving
        ? <p>Your organisation’s {names.calendar} is due to be deleted. Until then you can sign in here to take your calendars and tasks with you. Nothing can be changed.</p>
        : <p>Your organisation’s plan is paused, so {names.calendar} is too. Until it is active again you can sign in here to take your calendars and tasks with you. Nothing can be changed.</p>}
      {session ? <ExportCalendars session={session} /> : <p>You never set up an encrypted calendar with this account, so there is nothing to export.</p>}
      <div className="form-actions"><button type="button" className="btn-secondary" onClick={() => void signOut()}>Sign out</button></div>
      <LegalFooter />
    </main>
  );
}
