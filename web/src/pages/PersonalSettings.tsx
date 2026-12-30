import { lazy, Suspense } from 'react';
import type { CalendarSession } from '../calendarSession';
import { PageHeader } from '../components/ui';
import { Appearance } from './Appearance';
import BookingPages from './BookingPages';
import { PasswordForm } from './ChangePassword';
import { StatusSettings } from './StatusSettings';
import { names, profile, TRUST_TEXT, WRITER_TEXT } from '../brand';

const ExportCalendars = __KY_HOSTED_WEB__
  ? lazy(() => import('./ExportCalendars').then((m) => ({ default: m.ExportCalendars })))
  : () => null;

const NewKey = __KY_HOSTED_WEB__
  ? lazy(() => import('../components/StoreKeyAgain').then((m) => ({ default: m.NewKey })))
  : () => null;

const SECTIONS = [
  { id: 'account', label: 'Account' },
  { id: 'booking', label: 'Booking pages', everyday: true },
  { id: 'status', label: 'Status', everyday: true },
  { id: 'export', label: 'Export', hosted: true },
  { id: 'appearance', label: 'Appearance' },
];

/** The Settings sections this user has, in tab order. A hosted member's booking pages and status
 * are not served here; the export is theirs alone, because only their browser can open it. */
export const settingsSections = (user: any, hosted = false) => SECTIONS.filter((s) => (!s.everyday || (user.role !== 'admin' && !hosted)) && (!s.hosted || hosted));

const ROLE: Record<string, string> = { admin: 'Administrator' };

/** Settings: the page head, one tab per section, then the open section. */
export function PersonalSettings({ section, user, onPasswordChanged, hosted = false, session, issuer }: {
  section: string; user: any; onPasswordChanged: () => void; hosted?: boolean; session?: CalendarSession; issuer?: string;
}) {
  const safetyNumber = session?.identity?.safetyNumber;
  const sections = settingsSections(user, hosted);
  const open = sections.find((s) => s.id === section) ?? sections[0];
  // A local account's password is its own; an SSO account's belongs to its provider.
  const local = user.sso_provider === 'local';
  const role = ROLE[user.role] ?? (profile === 'krotri' ? null : 'Everyday account');
  // Each section opens with its own description, so the tabs stay put when switching.
  const intro = {
    account: local
      ? 'Who you are signed in as, and your password.'
      : 'Who you are signed in as. Your sign-in provider looks after your password and two-step verification.',
    booking: 'Share a link where people outside your organisation pick a free time with you. Only free times show; nothing else in your calendar does.',
    status: `What colleagues see beside your name in ${names.calendar} and ${names.mail}. It follows your calendar; ${names.chat} keeps it.`,
    export: 'Take a copy of everything you own here. It is made in this browser, because only you can open your calendars.',
    appearance: 'Pick a palette and how it handles light and dark. Match system switches with your device’s setting; Light or Dark keeps one. Your choice applies straight away and is saved in this browser only.',
  }[open.id];
  return (
    <>
      <PageHeader title="Settings" lede={sections.some((s) => s.id === 'booking') ? `Your account, your booking pages, your status, and how ${names.calendar} looks.` : `Your account, and how ${names.calendar} looks.`} />
      <nav className="ky-settings-tabs" aria-label="Settings sections">
        {sections.map((s) => (
          <a key={s.id} className="ky-nav-item" href={`#/settings/${s.id}`} aria-current={s === open ? 'page' : undefined}>{s.label}</a>
        ))}
      </nav>
      <section aria-label={open.label}>
        <p className="settings-intro">{intro}</p>
        {open.id === 'account' && (
          <>
            <div className="card">
              <h2 className="section-title">Account</h2>
              <dl className="facts">
                {/* Never the same word twice: a name that repeats the username or role is left out. */}
                {user.display_name && ![user.username, role].includes(user.display_name) && <><dt>Name</dt><dd>{user.display_name}</dd></>}
                <dt>Username</dt><dd>{user.username}</dd>
                {user.email && <><dt>Email</dt><dd>{user.email}</dd></>}
                {role && <><dt>Role</dt><dd>{role}</dd></>}
              </dl>
              {hosted && <p className="field-hint">{TRUST_TEXT}</p>}
            </div>
            {safetyNumber && (
              <div className="card">
                <h2 className="section-title">Your safety number</h2>
                <p className="safety-number">{safetyNumber}</p>
                <p className="field-hint">People you share calendars with see this number for you. Compare it with them in person or by phone to know a share reached the right person.</p>
                <p className="field-hint">{WRITER_TEXT}</p>
              </div>
            )}
            {session && <Suspense fallback={null}><NewKey issuer={issuer} /></Suspense>}
            {local && (
              <div className="card">
                <h2 className="section-title">Change password</h2>
                <PasswordForm inSettings onComplete={onPasswordChanged} />
              </div>
            )}
          </>
        )}
        {open.id === 'booking' && <BookingPages />}
        {open.id === 'status' && <StatusSettings />}
        {open.id === 'export' && session && <Suspense fallback={<p className="app-loading">Loading…</p>}><ExportCalendars session={session} /></Suspense>}
        {open.id === 'appearance' && <Appearance />}
      </section>
    </>
  );
}
