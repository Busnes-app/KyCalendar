import { useMemo } from 'react';
import { CalendarDataContext } from '../calendarData';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { TasksDataContext } from '../tasksData';
import { TasksPage } from './TasksPage';

/** The hosted member's tasks: the same page as self-hosted, over sealed task lists. */
export function HostedTasksPage({ session, sidebarSlot }: { session: CalendarSession; sidebarSlot: HTMLElement | null }) {
  const data = useMemo(() => sealedCalendarDataFor(session), [session]);
  return (
    <CalendarDataContext.Provider value={data}>
      <TasksDataContext.Provider value={data.tasks}>
        <TasksPage sidebarSlot={sidebarSlot} />
      </TasksDataContext.Provider>
    </CalendarDataContext.Provider>
  );
}
