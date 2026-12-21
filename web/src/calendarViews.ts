import type { CalendarOptions } from '@fullcalendar/core';

// The calendar's views, in view-switch order. Work week is Week's time grid with Saturday and
// Sunday hidden, so it shows Monday to Friday and shares every time-grid option (day headings,
// zone corner, hour height) with Week. Weeks still begin on Sunday (FullCalendar's `firstDay` is
// calendar-wide), so on a Saturday it shows the week just ended and on a Sunday the coming one.
export const VIEWS = ['dayGridMonth', 'timeGridWeek', 'timeGridWorkWeek', 'timeGridDay', 'listWeek'] as const;
export type CalendarView = (typeof VIEWS)[number];

export const WORK_WEEK: NonNullable<CalendarOptions['views']>[string] = { type: 'timeGridWeek', hiddenDays: [0, 6], buttonText: 'Work week' };

// The time grids holding a whole week, which scroll sideways in a named region on narrow screens.
export const isWeekGrid = (view: string) => view === 'timeGridWeek' || view === 'timeGridWorkWeek';

// The view a person last chose, per browser. Nothing stored (or an unknown value) leaves the
// width's default: the week list on phones, Week elsewhere.
export const VIEW_KEY = 'kycalendar.calendarView';

export function loadView(): CalendarView | null {
  try {
    const v = localStorage.getItem(VIEW_KEY);
    return (VIEWS as readonly string[]).includes(v ?? '') ? (v as CalendarView) : null;
  } catch {
    return null;
  }
}

export function saveView(view: string) {
  if (!(VIEWS as readonly string[]).includes(view)) return;
  try {
    localStorage.setItem(VIEW_KEY, view);
  } catch {
    // storage disabled or full: the view still switches for this session
  }
}
