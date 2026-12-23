import { useEffect, useRef } from 'react';
import type { CalendarInfo } from './calendarApi';

/** Calls `left` with the calendars of other people that the newest list no longer has. */
export function useWithdrawn(calendars: CalendarInfo[], left: (gone: CalendarInfo[]) => void) {
  const before = useRef(calendars);
  const tell = useRef(left);
  tell.current = left;
  useEffect(() => {
    const gone = before.current.filter((c) => c.shared_by !== undefined && !calendars.some((now) => now.id === c.id));
    before.current = calendars;
    if (gone.length > 0) tell.current(gone);
  }, [calendars]);
}

export const withdrawnNote = (c: CalendarInfo) => `“${c.name}” is no longer shared with you.`;
