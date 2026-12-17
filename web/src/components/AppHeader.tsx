import React, { useCallback, useEffect, useState } from 'react';
import { LicenseFooter } from './LicenseFooter';
import { AppRail, type SuiteApp } from './AppRail';
import { SettingsMenu } from './SettingsMenu';
import { LogOut, Users, LayoutDashboard, Archive, CalendarDays, UsersRound, UserRound, KeyRound, Server, DoorOpen, ListChecks, Plus } from 'lucide-react';
import { names, profile } from '../brand';

interface AppHeaderProps {
  appName: string;
  /** The install is operated by busnes.app LLC (KY_OPERATED_BY_BUSNES). */
  operated?: boolean;
  activeTab: string;
  onTabChange: (tab: string) => void;
  user: any;
  onLogout: () => void;
  /** Where a page renders its own sidebar content, below the navigation. */
  sidebarSlot?: (el: HTMLDivElement | null) => void;
  /** The server's version, from `/api/settings`. */
  version?: string;
  /** Suite apps for the rail, from `/api/suite/apps`. */
  apps?: SuiteApp[];
  /** The user approves a room or equipment: Requests joins the navigation. */
  approver?: boolean;
  /** Opens the capture box (everyday users); the visible twin of the n key. */
  onCapture?: () => void;
  /** A hosted member on sealed collections: no Tasks row and only the Settings sections it serves. */
  hosted?: boolean;
}

// useScrollCue marks which ends of a scroll box hide content (`data-cue="start end"`), so CSS can
// fade those edges and show there is more to scroll to.
export function useScrollCue() {
  const [el, setEl] = useState<HTMLElement | null>(null);
  useEffect(() => {
    if (!el) return;
    const update = () => {
      const start = el.scrollTop > 1 || el.scrollLeft > 1;
      const end = el.scrollTop + el.clientHeight < el.scrollHeight - 1 || el.scrollLeft + el.clientWidth < el.scrollWidth - 1;
      el.dataset.cue = `${start ? 'start' : ''} ${end ? 'end' : ''}`.trim();
    };
    update();
    el.addEventListener('scroll', update, { passive: true });
    const resized = new ResizeObserver(update);
    resized.observe(el);
    const changed = new MutationObserver(update);
    changed.observe(el, { childList: true, subtree: true });
    return () => {
      el.removeEventListener('scroll', update);
      resized.disconnect();
      changed.disconnect();
    };
  }, [el]);
  return setEl;
}

export const AppHeader: React.FC<AppHeaderProps> = ({ appName, operated = false, activeTab, onTabChange, user, onLogout, sidebarSlot, version, apps = [], approver = false, onCapture, hosted = false }) => {
  const slotCue = useScrollCue();
  const slotRef = useCallback((el: HTMLDivElement | null) => { sidebarSlot?.(el); slotCue(el); }, [sidebarSlot, slotCue]);
  // Administrators run the instance and never see calendars; everyday users see nothing else.
  const navItems = user?.role === 'admin'
    ? [
        { id: 'dashboard', label: 'Overview', icon: LayoutDashboard },
        { id: 'people', label: 'People', icon: UserRound },
        { id: 'groups', label: 'Groups', icon: UsersRound },
        { id: 'group-calendars', label: 'Group calendars', icon: CalendarDays },
        { id: 'resources', label: 'Rooms and equipment', icon: DoorOpen },
        { id: 'signin', label: 'Sign-in', icon: KeyRound },
        { id: 'scim', label: 'Directory & SCIM', icon: Users },
        { id: 'backup', label: 'Backups', icon: Archive },
        { id: 'server-settings', label: 'Server settings', icon: Server },
      ]
    : [{ id: 'calendar', label: 'Calendar', icon: CalendarDays }, ...(hosted ? [] : [{ id: 'tasks', label: 'Tasks', icon: ListChecks }]), ...(approver ? [{ id: 'room-requests', label: 'Requests', icon: DoorOpen }] : [])];
  const role = user?.role === 'admin' ? 'Administrator' : profile === 'krotri' ? null : 'Everyday account';
  // Name over role, never the same word twice: a display name equal to the role yields to the username.
  const name = user?.display_name && user.display_name !== role ? user.display_name : user?.username;
  // Personal settings sit behind the gear, in the footer and the phone header, not in the navigation:
  // it opens a menu of the Settings sections. Each placement names its own menu.
  const section = activeTab.startsWith('settings/') ? activeTab.slice('settings/'.length) : undefined;
  const actions = (menuId: string) => (
    <>
      <SettingsMenu id={menuId} user={user} section={section} hosted={hosted} />
      <button type="button" className="ky-icon-button" aria-label="Sign out" title="Sign out" onClick={onLogout}>
        <LogOut aria-hidden="true" />
      </button>
    </>
  );

  return (
    <header className="ky-sidebar">
      <div className="ky-mobile-head">
        <div className="ky-brand">
          <img className="brand-mark" src="/app-icon.png" width={28} height={28} alt="" />
          <span>{appName || names.calendar}</span>
        </div>
        {user && <div className="ky-mobile-actions">{actions('ky-settings-menu-phone')}</div>}
      </div>
      {/* One flex row on phones: the tabs, then the page's sidebar content (the Calendars disclosure). */}
      <div className="app-nav-row">
        <nav className="ky-nav" aria-label="Primary">
          {navItems.map((item) => {
            const Icon = item.icon;
            const active = activeTab === item.id;
            return (
              <button
                key={item.id}
                type="button"
                onClick={() => onTabChange(item.id)}
                onFocus={(e) => e.currentTarget.scrollIntoView({ block: 'nearest', inline: 'nearest' })}
                className="ky-nav-item"
                aria-current={active ? 'page' : undefined}
              >
                <Icon aria-hidden="true" />
                <span>{item.label}</span>
              </button>
            );
          })}
          {onCapture && (
            <button type="button" className="ky-nav-item app-capture" onClick={onCapture} aria-keyshortcuts="n" aria-label="Add"
              onFocus={(e) => e.currentTarget.scrollIntoView({ block: 'nearest', inline: 'nearest' })} title="Add a task, Inbox item or list (n)">
              <Plus aria-hidden="true" />
              <span>Add</span>
            </button>
          )}
        </nav>
        <div className="app-sidebar-slot" ref={slotRef} />
      </div>
      <div className="ky-sidebar-foot">
        <AppRail apps={apps} />
        {user && (
          <div className="ky-user">
            <div className="ky-user-copy">
              <p className="ky-user-name">{name}</p>
              {role && <p className="ky-user-role">{role}</p>}
            </div>
            <div className="ky-user-actions">{actions('ky-settings-menu')}</div>
          </div>
        )}
        <LicenseFooter version={version} operated={operated} />
      </div>
    </header>
  );
};
