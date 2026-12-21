import { cleanup, render } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import FullCalendar from '@fullcalendar/react';
import timeGridPlugin from '@fullcalendar/timegrid';
import { loadView, saveView, VIEW_KEY, VIEWS, WORK_WEEK } from './calendarViews';

beforeEach(() => localStorage.clear());
afterEach(cleanup);

describe('work week', () => {
  // FullCalendar itself, not a mock: the view lays out Monday to Friday of the week holding the
  // date. Weeks begin on Sunday, so a Saturday shows the week just ended and a Sunday the coming one.
  for (const [day, monday] of [['2026-12-21', '2026-12-21'], ['2026-12-23', '2026-12-21'], ['2026-12-25', '2026-12-21'], ['2026-12-26', '2026-12-21'], ['2026-12-27', '2026-12-28'], ['2026-12-31', '2026-12-28']]) {
    it(`shows the five weekday columns for ${day}`, () => {
      const { container } = render(
        <FullCalendar plugins={[timeGridPlugin]} initialView="timeGridWorkWeek" initialDate={day} timeZone="local" views={{ timeGridWorkWeek: WORK_WEEK }} />,
      );
      const heads = [...container.querySelectorAll<HTMLElement>('.fc-col-header-cell')];
      const days = heads.map((h) => h.dataset.date);
      const start = new Date(`${monday}T12:00:00`);
      expect(days).toEqual([0, 1, 2, 3, 4].map((n) => {
        const d = new Date(start);
        d.setDate(d.getDate() + n);
        return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
      }));
      expect(heads.map((h) => h.classList.contains('fc-day-mon') || h.classList.contains('fc-day-tue') || h.classList.contains('fc-day-wed') || h.classList.contains('fc-day-thu') || h.classList.contains('fc-day-fri'))).toEqual([true, true, true, true, true]);
      expect(container.querySelectorAll('.fc-timegrid-col.fc-day-sat, .fc-timegrid-col.fc-day-sun')).toHaveLength(0);
      expect(container.querySelectorAll('.fc-timegrid-col[data-date]')).toHaveLength(5);
    });
  }
});

describe('saved view', () => {
  it('round-trips every view and ignores anything else', () => {
    expect(loadView()).toBeNull();
    for (const v of VIEWS) {
      saveView(v);
      expect(loadView()).toBe(v);
    }
    saveView('resourceTimeline');
    expect(localStorage.getItem(VIEW_KEY)).toBe('listWeek');
    localStorage.setItem(VIEW_KEY, '"timeGridWeek"');
    expect(loadView()).toBeNull();
  });
});
