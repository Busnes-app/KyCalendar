import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { CalendarExport } from '../calendarExport';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { ExportCalendars } from './ExportCalendars';

vi.mock('../sealedCalendarData', () => ({ sealedCalendarDataFor: vi.fn() }));
const exportAll = vi.fn();
const session = () => ({ lifetime: new AbortController() }) as unknown as CalendarSession;
let saved: string[];
beforeEach(() => {
  saved = [];
  vi.mocked(sealedCalendarDataFor).mockReturnValue({ exportAll } as never);
  URL.createObjectURL = vi.fn(() => 'blob:x');
  URL.revokeObjectURL = vi.fn();
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download); });
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); exportAll.mockReset(); });
const work = { name: 'Work', kind: 'VEVENT' as const, ics: [], separate: [], items: [], unreadable: [] };

it('warns before, saves one zip and says nothing is missing', async () => {
  exportAll.mockResolvedValue({ calendars: [work], leftOut: { shared: 0, own: 0 } } satisfies CalendarExport);
  render(<ExportCalendars session={session()} />);
  expect(screen.getByText('The file is not encrypted.')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  expect(await screen.findByText(/^Saved as .* \d{4}-\d{2}-\d{2}\.zip\.$/)).toBeTruthy();
  expect(saved).toHaveLength(1);
  expect(screen.queryByRole('alert')).toBeNull();
});

it('says what is not in the file', async () => {
  exportAll.mockResolvedValue({ calendars: [{ ...work, closed: true }, { ...work, unreadable: [{}, {}] }], leftOut: { shared: 1, own: 0 } });
  vi.spyOn(await import('../calendarExport'), 'exportFiles').mockReturnValue([]);
  render(<ExportCalendars session={session()} />);
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  const alert = await screen.findByRole('alert');
  expect(alert.textContent).toContain("1 calendar of yours, 2 items this browser couldn't open, 1 calendar shared with you");
});

it('saves nothing when the export fails, and nothing after the page is left', async () => {
  exportAll.mockRejectedValueOnce(new Error('offline'));
  const view = render(<ExportCalendars session={session()} />);
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  expect((await screen.findByRole('alert')).textContent).toContain('no file was saved');
  let page: AbortSignal | undefined;
  exportAll.mockImplementationOnce((signal: AbortSignal) => { page = signal; return new Promise(() => {}); });
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  view.unmount();
  expect(page!.aborted).toBe(true);
  expect(saved).toEqual([]);
});
