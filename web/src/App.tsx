import { LoginLoader } from './LoginLoader';
import React, { Suspense, lazy, useEffect, useState } from 'react';
import { AppHeader } from './components/AppHeader';
import { LicenseFooter } from './components/LicenseFooter';
import { LegalFooter } from './components/LegalFooter';
import { AppRail, loadSuiteApps, type SuiteApp } from './components/AppRail';
import { driveOrigin } from './drivePicker';
import { Dashboard } from './pages/Dashboard';
import { Login, WebSSO } from './pages/Login';
import { CalendarKeyScreen } from './pages/CalendarKeyScreen';
import { OrgStopped } from './pages/OrgStopped';
import { useCalendarUnlock } from './useCalendarUnlock';
import { ChangePassword } from './pages/ChangePassword';
import { Backup } from './pages/Backup';
import { SCIMAdmin } from './pages/SCIMAdmin';
import { Settings } from './pages/Settings';
import { PersonalSettings, settingsSections } from './pages/PersonalSettings';
import GroupCalendars from './pages/GroupCalendars';
import Groups from './pages/Groups';
import People from './pages/People';
import Resources from './pages/Resources';
import RoomRequests from './pages/RoomRequests';
import SignIn from './pages/SignIn';
import './styles/theme.css';
import './styles/ui.css';
import './ky-ui/tokens.css';
import './ky-ui/navigation.css';
import './ky-ui/shell.css';
import './ky-ui/appearance.css';
import './ky-ui/appearance-themes.css';
import { ORG_NOT_ACTIVE, endServerSession, orgNotActive } from './api';
import { names, profile } from './brand';

// FullCalendar is the bulk of the bundle; load it only for the calendar (same-origin chunk).
const HostedCalendarPage = __KY_HOSTED_WEB__
  ? lazy(() => import('./pages/HostedCalendarPage').then(m => ({ default: m.HostedCalendarPage })))
  : () => null;
const ExportOnly = __KY_HOSTED_WEB__
  ? lazy(() => import('./pages/ExportOnly').then(m => ({ default: m.ExportOnly })))
  : () => null;
const HostedTasksPage = __KY_HOSTED_WEB__
  ? lazy(() => import('./pages/HostedTasksPage').then(m => ({ default: m.HostedTasksPage })))
  : () => null;
const StoreKeyAgain = __KY_HOSTED_WEB__
  ? lazy(() => import('./components/StoreKeyAgain').then(m => ({ default: m.StoreKeyAgain })))
  : () => null;
const CalendarPage = lazy(() => import('./pages/CalendarPage').then((m) => ({ default: m.CalendarPage })));
const TasksPage = lazy(() => import('./pages/TasksPage').then((m) => ({ default: m.TasksPage })));
// The capture box parses and formats with the calendar's formatter: loaded on first use.
const CaptureBox = lazy(() => import('./components/CaptureBox').then((m) => ({ default: m.CaptureBox })));

const ADMIN_TABS = ['dashboard', 'people', 'groups', 'group-calendars', 'resources', 'signin', 'scim', 'backup', 'server-settings'];
// Pages that became Settings sections keep their old addresses.
const MOVED: Record<string, string> = {
  settings: 'settings/account',
  security: 'settings/account',
  appearance: 'settings/appearance',
};

// Each page is a hash URL (#/calendar, #/settings/booking), so links and Back work.
function hashTab(): string | null {
  const id = location.hash.replace(/^#\/?/, '');
  if (MOVED[id]) history.replaceState(null, '', `#/${MOVED[id]}`);
  return MOVED[id] ?? (id || null);
}

export const App: React.FC = () => {
  const [user, setUser] = useState<any>(null);
  const [notice, setNotice] = useState('');
  // After signing out, the next SSO sign-in is a step-up: the provider checks the credentials again.
  const [signedOut, setSignedOut] = useState(false);
  const [loading, setLoading] = useState<boolean>(true);
  // null until a page is chosen: the landing page follows the role, so there is no flash.
  const [chosenTab, setChosenTab] = useState<string | null>(hashTab);
  const [settings, setSettings] = useState<any>(null);
  const [sidebarSlot, setSidebarSlot] = useState<HTMLDivElement | null>(null);
  const [apps, setApps] = useState<SuiteApp[]>([]);
  const [capturing, setCapturing] = useState(false);

  useEffect(() => {
    const sync = () => setChosenTab(hashTab());
    window.addEventListener('hashchange', sync);
    return () => window.removeEventListener('hashchange', sync);
  }, []);

  // A failed session lookup (503, or no answer) is not a sign-out: the sign-in form is only
  // for a real "authenticated: false".
  const [unavailable, setUnavailable] = useState(false);
  // A retry keeps the unavailable view until it is answered. The busy button is aria-disabled,
  // not disabled: disabling the focused button would drop keyboard focus to the page.
  const [retrying, setRetrying] = useState(false);
  // This browser's sign-in is from before the organisation stopped: said so, not shown as a sign-out.
  const [stopped, setStopped] = useState(false);
  useEffect(() => {
    const stop = () => { setUser(null); setStopped(true); };
    window.addEventListener(ORG_NOT_ACTIVE, stop);
    return () => window.removeEventListener(ORG_NOT_ACTIVE, stop);
  }, []);
  const checkAuth = async (retry = false) => {
    if (retry) setRetrying(true);
    else setLoading(true);
    let down = false;
    try {
      // The sign-in may have ended while no page was open to hear it. Whoever opens this browser next must not find
      // the key it kept, so that goes before the sign-in page shows: the one that is here before the server is asked.
      const kept = __KY_HOSTED_WEB__ ? await (await import('./calendarSession')).keptKey() : undefined;
      const [authResp, setResp] = await Promise.all([fetch('/api/auth/me'), fetch('/api/settings').catch(() => null)]);
      const s = setResp?.ok ? await setResp.json() : null;
      if (s) setSettings(s);
      // The server answers 503 when it cannot reach its database; a proxy may answer 502/504
      // or 429. Anything else (a 401 or 404 from a proxy) is not an outage: sign in.
      // The hosted build only runs on sealed calendars: settings that say otherwise are refused.
      if ((__KY_HOSTED_WEB__ && s?.sso_required !== true) || authResp.status >= 500 || authResp.status === 429) {
        down = true;
        return;
      }
      if (await orgNotActive(authResp)) {
        setStopped(true);
        return;
      }
      const a = authResp.ok ? await authResp.json() : { authenticated: false };
      // Only the server's own word ends it. A 403 org_not_active or a proxy's refusal says nothing about the sign-in.
      if (__KY_HOSTED_WEB__ && kept && authResp.status === 200 && a.authenticated === false) await (await import('./calendarSession')).dropEndedKey(kept);
      if (a.authenticated) {
        setUser(a.exportOnly === true ? { ...a.user, exportOnly: true, orgLeaving: a.orgLeaving === true } : a.user);
      } else if (!setResp?.ok) {
        // Without install settings we don't know whether this browser may show a password form.
        down = true;
      }
    } catch (err) {
      console.error('Initialization error:', err);
      down = true;
    } finally {
      setUnavailable(down);
      setRetrying(false);
      setLoading(false);
    }
  };

  useEffect(() => {
    void checkAuth();
  }, []);

  // The app rail: once per signed-in user, never for a pending password change.
  const railUser = user && !user.must_change_password && !user.exportOnly ? user.id : null;
  useEffect(() => {
    setApps([]);
    if (!railUser) return;
    let current = true;
    void loadSuiteApps().then((list) => { if (current) setApps(list); });
    return () => { current = false; };
  }, [railUser]);

  // The capture box is one key away on every everyday screen: n, outside fields and dialogs.
  // The build, not the server's answer, decides that members read sealed calendars.
  const keyringUser = __KY_HOSTED_WEB__ && user && user.role !== 'admin' && !user.must_change_password ? user : null;
  const keyring = useCalendarUnlock(keyringUser, settings?.keyring_issuer);
  const everyday = !keyringUser && !!user && user.role !== 'admin' && !user.must_change_password;
  useEffect(() => {
    if (!everyday) return;
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement;
      if (e.key !== 'n' || e.metaKey || e.ctrlKey || e.altKey || el.closest('input, textarea, select, dialog, [contenteditable], [popover]') || document.querySelector('dialog[open]')) return;
      e.preventDefault();
      setCapturing(true);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [everyday]);

  // /api/settings returns more fields once authenticated, so re-read it after login.
  const loadSettings = async () => {
    const resp = await fetch('/api/settings');
    if (resp.ok) {
      const s = await resp.json();
      if (__KY_HOSTED_WEB__ && s?.sso_required !== true) return;
      setSettings(s);
    }
  };

  // A sign-out the server did not finish: the keys are already gone, but the session still works,
  // so the page says so and offers the same step again instead of showing the signed-out screen.
  const [unfinished, setUnfinished] = useState(false);
  const handleLogout = async () => {
    setUnfinished(false);
    await keyring.signOut(); // keys first: someone leaving a shared computer loses them at once
    if (!(await endServerSession())) {
      setUnfinished(true);
      return;
    }
    setSignedOut(true);
    setUser(null);
    history.replaceState(null, '', location.pathname);
    setChosenTab(null);
  };

  const shown = (screen: React.ReactNode) => (
    <>
      {screen}
      {unfinished && (
        <div className="alert alert-error sign-out-unfinished" role="alert">
          Not signed out yet: {names.calendar} can’t be reached right now.{' '}
          <button type="button" onClick={() => void handleLogout()}>Try again</button>
        </div>
      )}
    </>
  );

  if (loading) {
    if (profile !== 'ky') return <LoginLoader />;
    return (
      <div className="app-loading" role="status">
        Loading {names.calendar}…
      </div>
    );
  }

  if (unavailable) {
    return (
      <main className="ky-auth auth-page">
        <div className="ky-auth-body">
          <div className="ky-auth-brand">
            <img className="brand-mark" src="/app-icon.png" width={56} height={56} alt="" />
            <h1>{names.calendar}</h1>
          </div>
          <div className="ky-auth-card" role="alert">
            <p>{names.calendar} is temporarily unavailable. You have not been signed out; try again in a moment.</p>
            <button type="button" className="ky-auth-submit" onClick={() => { if (!retrying) void checkAuth(true); }} aria-disabled={retrying}>
              {retrying ? 'Trying…' : 'Try again'}
            </button>
          </div>
        </div>
        <LegalFooter />
      </main>
    );
  }

  if (stopped) return <OrgStopped signIn={() => setStopped(false)} />;

  if (!user) {
    const hosted = settings?.sso_required === true;
    const failedSSO = location.pathname === '/login' && new URLSearchParams(location.search).get('sso_error') !== null;
    if (hosted || failedSSO) return <WebSSO hosted={hosted} stepUp={signedOut} issuer={settings?.keyring_issuer} />;
    return (
      <Login
        appName={names.calendar}
        signinName={typeof settings?.signin_name === 'string' ? settings.signin_name : undefined}
        emailFirst={settings?.signin_email_first !== false}
        stepUp={signedOut}
        notice={notice}
        onSuccess={(u) => {
          setNotice('');
          setUser(u);
          void loadSettings();
        }}
      />
    );
  }

  const passwordChanged = () => {
    setUser(null);
    setNotice('Password changed. Sign in with your new password.');
  };
  if (user.must_change_password) {
    return shown(<ChangePassword onLogout={handleLogout} onComplete={passwordChanged} />);
  }

  // A sign-in while the organisation waits for its deletion or its plan is paused: the export, and nothing else.
  if (keyringUser?.exportOnly && (keyring.state === 'unused' || keyring.session.current && keyring.state === 'open')) {
    return shown(<Suspense fallback={<p className="app-loading">Loading…</p>}>
      <ExportOnly leaving={keyringUser.orgLeaving === true} session={keyring.state === 'open' ? keyring.session.current ?? undefined : undefined} signOut={handleLogout} />
    </Suspense>);
  }

  if (keyringUser && keyring.state !== 'open') {
    return shown(<CalendarKeyScreen issuer={settings?.keyring_issuer} signOut={handleLogout}
      checking={keyring.state === 'checking'} exporting={keyringUser.exportOnly === true} ended={keyring.state === 'ended'} unaddressed={keyring.state === 'unaddressed'} mismatch={keyring.state === 'mismatch'} />);
  }

  // An unlocked hosted member gets the same calendar over sealed collections; Tasks, booking
  // pages and status read routes the hosted build does not serve.
  const sealed = keyringUser ? keyring.session.current : undefined;
  if (keyringUser && !sealed) return shown(<p role="status">Opening calendars…</p>);

  const isAdmin = user.role === 'admin';
  const everydayTabs = sealed ? ['calendar', 'tasks'] : ['calendar', 'tasks', ...(settings?.resource_approver === true ? ['room-requests'] : [])];
  const tabs = [...(isAdmin ? ADMIN_TABS : everydayTabs), ...settingsSections(user, !!sealed).map((s) => `settings/${s.id}`)];
  // An unknown address lands on the role's first page, or Settings' first section.
  const fallback = chosenTab?.startsWith('settings/') ? 'settings/account' : tabs[0];
  const activeTab = chosenTab && tabs.includes(chosenTab) ? chosenTab : fallback;
  const go = (tab: string) => { location.hash = `/${tab}`; };

  return shown(
    <div className="ky-app">
      <AppHeader
        appName={names.calendar}
        operated={settings?.operated_by_busnes === true}
        activeTab={activeTab}
        onTabChange={go}
        user={user}
        onLogout={handleLogout}
        sidebarSlot={setSidebarSlot}
        version={settings?.version}
        apps={apps}
        approver={settings?.resource_approver === true}
        hosted={!!sealed}
        onCapture={isAdmin || sealed ? undefined : () => setCapturing(true)}
      />

      <main className="ky-content">
        {sealed?.fresh && <Suspense fallback={null}><StoreKeyAgain session={sealed} issuer={settings?.keyring_issuer} /></Suspense>}
        {activeTab === 'calendar' && sealed && <Suspense fallback={<p className="app-loading">Loading calendar…</p>}><HostedCalendarPage session={sealed} sidebarSlot={sidebarSlot} invitations={settings?.invitations === true && (settings.invitations_outside !== true || 'outside')} me={user.email ?? ''} mailCell={typeof settings?.mail_cell === 'string' ? settings.mail_cell : undefined} sharing={settings?.sharing === true} /></Suspense>}
        {activeTab === 'calendar' && !__KY_HOSTED_WEB__ && <Suspense fallback={<p className="app-loading">Loading calendar…</p>}><CalendarPage scheduling={settings?.scheduling === true} meetings={settings?.meetings === true && apps.some((a) => a.id === 'kymessage')} chat={settings?.meetings === true && apps.some((a) => a.id === 'kymessage-chat')} status={settings?.meetings === true} me={user.email ?? ''} drive={driveOrigin(apps)} sidebarSlot={sidebarSlot} /></Suspense>}
        {activeTab === 'tasks' && sealed && <Suspense fallback={<p className="app-loading">Loading tasks…</p>}><HostedTasksPage session={sealed} sidebarSlot={sidebarSlot} /></Suspense>}
        {activeTab === 'tasks' && !__KY_HOSTED_WEB__ && <Suspense fallback={<p className="app-loading">Loading tasks…</p>}><TasksPage drive={driveOrigin(apps)} sidebarSlot={sidebarSlot} /></Suspense>}
        {capturing && !__KY_HOSTED_WEB__ && <Suspense fallback={null}><CaptureBox onClose={() => setCapturing(false)} /></Suspense>}
        {activeTab.startsWith('settings/') && (
          <PersonalSettings section={activeTab.slice('settings/'.length)} user={user} onPasswordChanged={passwordChanged} hosted={!!sealed} session={sealed ?? undefined} issuer={settings?.keyring_issuer} />
        )}
        {activeTab === 'dashboard' && <Dashboard settings={settings} user={user} onNavigate={go} />}
        {activeTab === 'people' && <People me={user.id} />}
        {activeTab === 'groups' && <Groups />}
        {activeTab === 'group-calendars' && <GroupCalendars />}
        {activeTab === 'resources' && <Resources />}
        {activeTab === 'room-requests' && <RoomRequests />}
        {activeTab === 'signin' && <SignIn />}
        {activeTab === 'scim' && <SCIMAdmin />}
        {activeTab === 'backup' && <Backup />}
        {activeTab === 'server-settings' && <Settings settings={settings} />}
        <LicenseFooter className="ky-content-foot" version={settings?.version} operated={settings?.operated_by_busnes === true}>
          <AppRail apps={apps} />
        </LicenseFooter>
        <LegalFooter />
      </main>
    </div>
  );
};
