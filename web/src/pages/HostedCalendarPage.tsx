import { useMemo } from 'react';
import { CalendarDataContext } from '../calendarData';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { CalendarPage } from './CalendarPage';
import type { Invitations } from '../components/Guests';

/** The hosted member's calendar: the same page as self-hosted, over sealed collections. */
export function HostedCalendarPage({ session, sidebarSlot, invitations, me, mailCell, sharing }: { session: CalendarSession; sidebarSlot: HTMLElement | null; invitations: Invitations; me: string; mailCell?: string; sharing: boolean }) {
  const data = useMemo(() => sealedCalendarDataFor(session, mailCell, sharing), [session, mailCell, sharing]);
  return (
    <CalendarDataContext.Provider value={data}>
      <CalendarPage invitations={invitations} me={me} sidebarSlot={sidebarSlot} />
    </CalendarDataContext.Provider>
  );
}
