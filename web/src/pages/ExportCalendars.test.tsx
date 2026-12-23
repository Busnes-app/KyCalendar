import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { CalendarExport } from '../calendarExport';
import type { CalendarSession } from '../calendarSession';
import { sealedCalendarDataFor } from '../sealedCalendarData';
import { ExportCalendars } from './ExportCalendars';

vi.mock('../sealedCalendarData', () => ({ sealedCalendarDataFor: vi.fn() }));
const exportAll = vi.fn();
const guard = vi.fn(async (_force?: boolean) => {});
const session = () => ({ lifetime: new AbortController(), guard }) as unknown as CalendarSession;
let saved: string[];
beforeEach(() => {
  saved = [];
  vi.mocked(sealedCalendarDataFor).mockReturnValue({ exportAll } as never);
  URL.createObjectURL = vi.fn(() => 'blob:x');
  URL.revokeObjectURL = vi.fn();
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { saved.push(this.download); });
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); exportAll.mockReset(); guard.mockReset(); });
const work = { name: 'Work', kind: 'VEVENT' as const, ics: [], separate: [], items: [], unreadable: [] };

it('warns before, saves one zip and says nothing is missing', async () => {
  exportAll.mockResolvedValue({ calendars: [{ ...work, asOf: new Date('2026-12-23T09:47:00Z') }, { ...work, asOf: new Date('2026-12-23T09:15:00Z') }],
    leftOut: { shared: 0, own: 0 } } satisfies CalendarExport);
  render(<ExportCalendars session={session()} />);
  expect(screen.getByText('The file is not encrypted.')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  expect(await screen.findByText(/^Your browser is now saving .* \d{4}-\d{2}-\d{2}\.zip\. Check that it’s in your downloads before you delete anything\. Contents as of .*:15.*; later changes may be missing\.$/)).toBeTruthy();
  expect(saved).toHaveLength(1);
  expect(screen.queryByRole('alert')).toBeNull();
});

it('overwrites the unencrypted bytes once the zip has its own copy', async () => {
  const ics = new TextEncoder().encode('SECRET-A'), separate = new TextEncoder().encode('SECRET-B');
  exportAll.mockResolvedValue({ calendars: [{ ...work, ics: [ics], separate: [separate] }], leftOut: { shared: 0, own: 0 } });
  const packing = vi.spyOn(await import('../calendarExport'), 'exportFiles');
  render(<ExportCalendars session={session()} />);
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  await screen.findByText(/^Your browser is now saving/);
  const zipped = await (vi.mocked(URL.createObjectURL).mock.calls[0][0] as Blob).text();
  expect(zipped).toContain('SECRET-A');
  expect(zipped).toContain('SECRET-B');
  for (const bytes of [ics, separate, ...packing.mock.results[0].value.map((f: { data: Uint8Array }) => f.data)]) expect(new Set(bytes)).toEqual(new Set([0]));
});

it('says what is not in the file', async () => {
  exportAll.mockResolvedValue({ calendars: [{ ...work, closed: true }, { ...work, unreadable: [{}, {}] }], leftOut: { shared: 1, own: 0, named: [{ name: 'Garden', owner: 'ann@example.test' }] } });
  vi.spyOn(await import('../calendarExport'), 'exportFiles').mockReturnValue([]);
  render(<ExportCalendars session={session()} />);
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  const alert = await screen.findByRole('alert');
  expect(alert.textContent).toContain("1 calendar of yours, 2 items this browser couldn't open, 2 calendars shared with you");
});

it.each(['left', 'locked'])('saves nothing when the page is %s just before the export finishes', async (how) => {
  let finish!: (data: CalendarExport) => void;
  exportAll.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
  const s = session();
  const view = render(<ExportCalendars session={s} />);
  fireEvent.click(screen.getByRole('button', { name: 'Export' }));
  if (how === 'left') view.unmount();
  else s.lifetime.abort();
  const ics = new TextEncoder().encode('SECRET');
  await act(async () => { finish({ calendars: [{ ...work, ics: [ics] }], leftOut: { shared: 0, own: 0 } }); });
  expect(new Set(ics)).toEqual(new Set([0]));
  expect(saved).toEqual([]);
  expect(URL.createObjectURL).not.toHaveBeenCalled();
});

it.each(['signed in as someone else', 'left'])('checks the session freshly after packing: nothing is saved when it was %s', async (how) => {
  const packing = vi.spyOn(await import('../calendarExport'), 'exportFiles');
  exportAll.mockResolvedValue({ calendars: [work], leftOut: { shared: 0, own: 0 } });
  const view = render(<ExportCalendars session={session()} />);
  guard.mockImplementationOnce(async () => {
    expect(packing).toHaveBeenCalledTimes(1);
    if (how !== 'left') throw new Error('Calendar locked.');
    view.unmount();
  });
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Export' })); });
  expect(guard).toHaveBeenCalledExactlyOnceWith(true);
  expect(saved).toEqual([]);
  if (how !== 'left') expect((await screen.findByRole('alert')).textContent).toContain('no file was saved');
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
