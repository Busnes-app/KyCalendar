import { useMemo } from 'react';
import { CalendarDataContext } from '../calendarData';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { CalendarPage } from './CalendarPage';

/** The hosted member's calendar: the same page as self-hosted, over sealed collections. */
export function HostedCalendarPage({ session, sidebarSlot }: { session: CalendarSession; sidebarSlot: HTMLElement | null }) {
  const data = useMemo(() => sealedCalendarDataFor(session), [session]);
  return (
    <CalendarDataContext.Provider value={data}>
      <CalendarPage sidebarSlot={sidebarSlot} />
    </CalendarDataContext.Provider>
  );
}
