import { cleanup, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it } from 'vitest';
import type { CalendarInfo } from '../calendarApi';
import { CalendarOptions } from './CalendarOptions';

afterEach(cleanup);

it("keeps another person's calendar under their address, apart from its name", () => {
  const info = (id: string, name: string, shared_by?: string): CalendarInfo => ({ id, name, color: '', description: '', kind: 'personal', role: 'editor', components: ['VEVENT'], shared_by });
  render(<select><CalendarOptions calendars={[info('t1', 'Work (shared by boss@example.test)', 'ann@example.test'), info('own', 'Work'), info('t2', 'Trips', 'bob@example.test'),
    info('t3', 'Garden', 'ann@example.test'), info('t4', 'Old', '')]} /></select>);
  expect(screen.getAllByRole('group').map((g) => [g.getAttribute('label'), within(g).getAllByRole('option').map((o) => o.textContent)])).toEqual([
    ['Shared by ann@example.test', ['Work (shared by boss@example.test)', 'Garden']], ['Shared by bob@example.test', ['Trips']], ['Shared with you', ['Old']]]);
  expect(screen.getAllByRole('option')[0].textContent).toBe('Work');
});
