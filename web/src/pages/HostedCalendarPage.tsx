import { useMemo } from 'react';
import { CalendarDataContext } from '../calendarData';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { CalendarPage } from './CalendarPage';
import type { Invitations } from '../components/Guests';

/** The hosted member's calendar: the same page as self-hosted, over sealed collections. */
export function HostedCalendarPage({ session, sidebarSlot, invitations, me }: { session: CalendarSession; sidebarSlot: HTMLElement | null; invitations: Invitations; me: string }) {
  const data = useMemo(() => sealedCalendarDataFor(session), [session]);
  return (
    <CalendarDataContext.Provider value={data}>
      <CalendarPage invitations={invitations} me={me} sidebarSlot={sidebarSlot} />
    </CalendarDataContext.Provider>
  );
}
