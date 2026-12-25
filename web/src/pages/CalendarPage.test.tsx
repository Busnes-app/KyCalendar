import { act, cleanup, render, screen, waitFor, fireEvent } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const fcProps: Record<string, unknown>[] = [];
vi.mock('@fullcalendar/react', () => ({
  default: (props: Record<string, unknown>) => {
    fcProps.push(props);
    // Render the custom toolbar buttons (New event) as FullCalendar does: a button per entry.
    const custom = (props.customButtons ?? {}) as Record<string, { text: string; click: () => void }>;
    return <div data-testid="fullcalendar">{Object.entries(custom).map(([name, b]) => <button key={name} type="button" className={`fc-${name}-button`} onClick={b.click}>{b.text}</button>)}</div>;
  },
}));

import { CalendarPage, HIDDEN_KEY, loadHidden, toFcEvent, zoneAbbr } from './CalendarPage';
import type { CalendarInfo, EventInfo } from '../calendarApi';
import { CalendarDataContext, type CalendarData } from '../calendarData';
import { VIEW_KEY, WORK_WEEK } from '../calendarViews';

const calendars = [
  { id: 'cal_p', name: 'Mine', color: '#00aa11', description: '', kind: 'personal', role: 'owner', components: ['VEVENT'] },
  { id: 'cal_g', name: 'Team', color: '', description: '', kind: 'group', role: 'reader', components: ['VEVENT'] },
];
const ev: EventInfo = {
  calendar_id: 'cal_g', uid: 'u1', etag: 'e', title: '<b>x</b>', start: '2026-10-07T09:00:00+02:00', end: '2026-10-07T10:00:00+02:00',
  series_start: '2026-10-07T09:00:00+02:00', series_end: '2026-10-07T10:00:00+02:00', all_day: false, recurring: false,
  repeat: { freq: '' }, editable: false,
};

function mockFetch(handlers: Record<string, () => unknown>) {
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
    const path = String(input).split('?')[0];
    const handler = handlers[path];
    if (!handler) throw new Error(`unexpected ${path}`);
    return new Response(JSON.stringify(handler()), { status: 200 });
  });
}

// The app shell's sidebar slot, which the calendar list always renders into.
function renderPage() {
  const slot = document.body.appendChild(document.createElement('div'));
  return { slot, ...render(<CalendarPage sidebarSlot={slot} />) };
}

// A controllable (max-width: 720px) media query.
function stubNarrow(matches: boolean) {
  const listeners = new Set<() => void>();
  const m = { matches, addEventListener: (_: string, f: () => void) => listeners.add(f), removeEventListener: (_: string, f: () => void) => listeners.delete(f) };
  vi.stubGlobal('matchMedia', () => m);
  return (next: boolean) => act(() => { m.matches = next; listeners.forEach((f) => f()); });
}

beforeEach(() => {
  fcProps.length = 0;
  localStorage.clear();
});
afterEach(() => {
  cleanup();
  document.body.replaceChildren();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('CalendarPage', () => {
  it('maps API events to FullCalendar events, read-only for readers', () => {
    const fc = toFcEvent(ev, '#123456');
    expect(fc).toMatchObject({ title: '<b>x</b>', allDay: false, editable: false, backgroundColor: '#123456' });
    expect(toFcEvent({ ...ev, title: '' }, '#123456').title).toBe('(no title)');
    expect(toFcEvent({ ...ev, editable: true, partial: true }, '#1').editable).toBe(false);
    expect(toFcEvent({ ...ev, cancelled: true }, '#1')).toMatchObject({ title: 'Cancelled: <b>x</b>', classNames: ['kc-cancelled'] });
  });

  it('puts the calendar list only in the app sidebar slot', async () => {
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [ev] });
    const { slot, container } = renderPage();
    await waitFor(() => expect(slot.querySelector('aside[aria-label="Calendars"]')).not.toBeNull());
    expect(container.querySelector('aside')).toBeNull();
  });

  it('keeps the same calendar list and its drafts across the phone breakpoint', async () => {
    const narrow = stubNarrow(false);
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [ev] });
    const { slot } = renderPage();
    const aside = await screen.findByRole('complementary', { name: 'Calendars' });
    const details = slot.querySelector('details')!;
    fireEvent.click(screen.getByRole('button', { name: 'Edit Mine' }));
    const rename = screen.getByLabelText('Name');
    fireEvent.change(rename, { target: { value: 'Draft' } });
    expect(details.open).toBe(true);

    // Focus in the list keeps the disclosure open when the screen narrows; Escape closes it.
    rename.focus();
    narrow(true);
    expect(details.open).toBe(true);
    fireEvent.keyDown(rename, { key: 'Escape' });
    expect(details.open).toBe(false);
    expect(document.activeElement).toBe(slot.querySelector('summary'));
    fireEvent.click(slot.querySelector('summary')!);
    expect(details.open).toBe(true);

    // The subscribe dialog keeps its draft across the breakpoint, and Escape in it leaves the list open.
    fireEvent.click(screen.getByRole('button', { name: 'Add a calendar' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Subscribe to a calendar' }));
    const link = screen.getByLabelText('Link');
    fireEvent.change(link, { target: { value: 'https://example.test/a.ics' } });
    narrow(false);
    narrow(true);
    expect(details.open).toBe(true);
    expect(link).toHaveProperty('value', 'https://example.test/a.ics');
    fireEvent.keyDown(link, { key: 'Escape' });
    expect(details.open).toBe(true);

    narrow(false);
    expect(screen.getByRole('complementary', { name: 'Calendars' })).toBe(aside);
    expect(slot.contains(aside)).toBe(true);
    expect(aside.contains(rename)).toBe(true);
    expect(rename).toHaveProperty('value', 'Draft');
  });

  it('loads calendars, offers the five views and fetches only visible calendars', async () => {
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [ev] });
    renderPage();
    await screen.findByLabelText('Show Team');
    const props = fcProps.at(-1)!;
    expect(String((props.headerToolbar as { right: string }).right)).toBe('dayGridMonth,timeGridWeek,timeGridWorkWeek,timeGridDay,listWeek newEvent');
    // Work week is the week's time grid from Monday without the weekend.
    expect((props.views as Record<string, unknown>).timeGridWorkWeek).toBe(WORK_WEEK);
    expect(WORK_WEEK).toEqual({ type: 'timeGridWeek', hiddenDays: [0, 6], buttonText: 'Work week' });
    // The time grid's corner names the zone; Month and List have no corner.
    expect((props.views as { timeGrid: { weekNumbers: boolean } }).timeGrid.weekNumbers).toBe(true);
    expect(zoneAbbr(new Date('2026-07-01T12:00:00Z'))).not.toBe('');
    expect(screen.getByRole('heading', { level: 1, name: 'Calendar' })).toBeTruthy();
    expect(props.timeZone).toBe('local');
    expect(props.eventInteractive).toBe(true);

    fireEvent.click(screen.getByLabelText('Show Team'));
    expect(JSON.parse(localStorage.getItem(HIDDEN_KEY)!)).toEqual(['cal_g']);
    const success = vi.fn();
    const fetchEvents = fcProps.at(-1)!.events as (info: { start: Date; end: Date }, ok: (e: unknown[]) => void, fail: (e: Error) => void) => void;
    fetchEvents({ start: new Date('2026-10-05T00:00:00Z'), end: new Date('2026-10-12T00:00:00Z') }, success, vi.fn());
    await waitFor(() => expect(success).toHaveBeenCalled());
    const eventsCall = (globalThis.fetch as ReturnType<typeof vi.fn>).mock.calls.map((c) => String(c[0])).find((u) => u.startsWith('/api/events'))!;
    expect(new URL(eventsCall, 'http://x').searchParams.get('calendar')).toBe('cal_p');
  });

  it('opens day and week views on the working day in a scrolling grid, month and list at full height', async () => {
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [] });
    renderPage();
    await screen.findByLabelText('Show Team');
    expect(fcProps.at(-1)!.scrollTime).toBe('07:00:00');
    const datesSet = fcProps.at(-1)!.datesSet as (arg: { view: { type: string; currentStart: Date; currentEnd: Date } }) => void;
    act(() => datesSet({ view: { type: 'dayGridMonth', currentStart: new Date(2026, 9, 1), currentEnd: new Date(2026, 10, 1) } }));
    expect(fcProps.at(-1)!.height).toBe('auto');
    act(() => datesSet({ view: { type: 'timeGridWeek', currentStart: new Date(2026, 9, 25), currentEnd: new Date(2026, 10, 1) } }));
    expect(fcProps.at(-1)!.height).not.toBe('auto');
  });

  it('opens on the view last chosen, never saving the width default', async () => {
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [] });
    // The week of Sunday 20 December 2026; its active range is the weekdays only in Work week.
    const view = (type: string) => ({ view: { type, currentStart: new Date(2026, 11, 20), currentEnd: new Date(2026, 11, 27),
      activeStart: new Date(2026, 11, type === 'timeGridWorkWeek' ? 21 : 20), activeEnd: new Date(2026, 11, type === 'timeGridWorkWeek' ? 26 : 27) } });
    const selected = () => [...document.querySelectorAll('.kc-mini [role=gridcell][aria-selected=true]')].length;
    const first = renderPage();
    await screen.findByLabelText('Show Team');
    expect(fcProps.at(-1)!.initialView).toBe('timeGridWeek');
    let datesSet = fcProps.at(-1)!.datesSet as (arg: ReturnType<typeof view>) => void;
    act(() => datesSet(view('timeGridWeek')));
    expect(localStorage.getItem(VIEW_KEY)).toBeNull();
    expect(selected()).toBe(7);
    act(() => datesSet(view('timeGridWorkWeek')));
    expect(localStorage.getItem(VIEW_KEY)).toBe('timeGridWorkWeek');
    // The mini-month marks the five weekdays Work week shows.
    expect(selected()).toBe(5);
    first.unmount();

    fcProps.length = 0;
    renderPage();
    await screen.findByLabelText('Show Team');
    expect(fcProps.at(-1)!.initialView).toBe('timeGridWorkWeek');
    datesSet = fcProps.at(-1)!.datesSet as (arg: ReturnType<typeof view>) => void;
    act(() => datesSet(view('dayGridMonth')));
    expect(localStorage.getItem(VIEW_KEY)).toBe('dayGridMonth');
  });

  it('ignores a stored view it does not know, keeping the phone default', async () => {
    stubNarrow(true);
    localStorage.setItem(VIEW_KEY, 'resourceTimeline');
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [] });
    renderPage();
    await screen.findByLabelText('Show Team');
    expect(fcProps.at(-1)!.initialView).toBe('listWeek');
  });

  it('colours each calendar distinctly, with readable event text', async () => {
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [ev, { ...ev, uid: 'u2', calendar_id: 'cal_p' }] });
    renderPage();
    await screen.findByLabelText('Show Team');
    const success = vi.fn();
    const fetchEvents = fcProps.at(-1)!.events as (info: { start: Date; end: Date }, ok: (e: unknown[]) => void, fail: (e: Error) => void) => void;
    fetchEvents({ start: new Date('2026-10-05T00:00:00Z'), end: new Date('2026-10-12T00:00:00Z') }, success, vi.fn());
    await waitFor(() => expect(success).toHaveBeenCalled());
    const [team, mine] = success.mock.calls[0][0] as { backgroundColor: string; textColor?: string }[];
    expect(mine.backgroundColor).toBe('#00aa11');
    expect(mine.textColor).toBe('#182326');
    // The first calendar without a colour takes the theme accent, whose text is the theme's button text.
    expect(team.backgroundColor).toBe('var(--accent)');
    expect(team.textColor).toBeUndefined();
  });

  it('shows an alert when calendars cannot load', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response('{}', { status: 500 }));
    renderPage();
    expect((await screen.findByRole('alert')).textContent).toMatch(/could not load/i);
  });

  it('does not request events when there are no calendars', async () => {
    mockFetch({ '/api/calendars': () => [] });
    renderPage();
    await waitFor(() => expect(fcProps.length).toBeGreaterThan(0));
    const success = vi.fn();
    const fetchEvents = fcProps.at(-1)!.events as (info: { start: Date; end: Date }, ok: (e: unknown[]) => void, fail: (e: Error) => void) => void;
    fetchEvents({ start: new Date(), end: new Date() }, success, vi.fn());
    expect(success).toHaveBeenCalledWith([]);
    const urls = (globalThis.fetch as ReturnType<typeof vi.fn>).mock.calls.map((c) => String(c[0]));
    expect(urls.some((u) => u.startsWith('/api/events'))).toBe(false);
  });

  it('keeps the same events function across unrelated renders', async () => {
    mockFetch({ '/api/calendars': () => calendars, '/api/events': () => [] });
    renderPage();
    await screen.findByLabelText('Show Team');
    const first = fcProps.at(-1)!.events;
    fireEvent.click(screen.getByLabelText('Show Team'));
    expect(fcProps.at(-1)!.events).not.toBe(first);
    const second = fcProps.at(-1)!.events;
    fireEvent.click(screen.getByRole('button', { name: 'New event' }));
    expect(fcProps.at(-1)!.events).toBe(second);
  });

  it('offers no subscribed or read-only calendar for a new event', async () => {
    const sub = { id: 'cal_s', name: 'Work', color: '', description: '', kind: 'personal', role: 'owner', components: ['VEVENT'], subscription: { host: 'outlook.office365.com', refreshed_at: null, checked_at: null } };
    mockFetch({ '/api/calendars': () => [sub, ...calendars], '/api/events': () => [] });
    renderPage();
    await screen.findByLabelText('Show Work');
    fireEvent.click(screen.getByRole('button', { name: 'New event' }));
    const select = screen.getByLabelText('Calendar') as HTMLSelectElement;
    expect([...select.options].map((o) => o.value)).toEqual(['cal_p']);
    expect(select.value).toBe('cal_p');
  });

  it('asks where a new event goes when only calendars of others take one', async () => {
    const theirs = { ...calendars[0], id: 'cal_a', name: 'Garden', role: 'editor', shared_by: 'ann@example.test' };
    const posted: string[] = [];
    mockFetch({ '/api/calendars': () => [theirs], '/api/events': () => [], '/api/calendars/cal_a/events': () => { posted.push('cal_a'); return { uid: 'n', etag: 'e' }; } });
    renderPage();
    await screen.findByLabelText('Show Garden');
    fireEvent.click(screen.getByRole('button', { name: 'New event' }));
    const select = screen.getByLabelText('Calendar') as HTMLSelectElement;
    expect([select.value, select.selectedOptions[0].textContent, select.required]).toEqual(['', 'Choose a calendar', true]);
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    fireEvent.submit(select.form!); // past the browser's own check
    expect(screen.getByRole('alert').textContent).toBe('Choose a calendar.');
    expect(posted).toEqual([]);
    fireEvent.change(select, { target: { value: 'cal_a' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(posted).toEqual(['cal_a']));
  });

  it('shows what arrives from others after the user\'s own', async () => {
    let tell!: (what: 'calendars' | 'items') => void;
    const ended = vi.fn();
    const rows = [calendars[0]] as CalendarInfo[];
    const listCalendars = vi.fn(async () => [...rows]);
    const data = { listCalendars, listEvents: vi.fn(async () => []), listTasks: vi.fn(async () => []), tasksPage: true, holds: ['events'], rooms: false,
      SharedNote: () => <p>3 more</p>, onLate: (f: typeof tell) => { tell = f; return ended; } } as unknown as CalendarData;
    const slot = document.body.appendChild(document.createElement('div'));
    const page = render(<CalendarDataContext.Provider value={data}><CalendarPage sidebarSlot={slot} /></CalendarDataContext.Provider>);
    await screen.findByLabelText('Show Mine');
    expect(screen.getByText('3 more')).toBeTruthy();
    rows.push({ ...calendars[1] } as CalendarInfo);
    act(() => tell('calendars'));
    await screen.findByLabelText('Show Team');
    const refetchEvents = vi.fn();
    (fcProps.at(-1)!.ref as { current: unknown }).current = { getApi: () => ({ refetchEvents }) };
    act(() => tell('items'));
    expect(refetchEvents).toHaveBeenCalledOnce();
    expect(listCalendars).toHaveBeenCalledTimes(2);
    page.unmount();
    expect(ended).toHaveBeenCalledOnce();
  });

  it('says so when not every invitation is shown', async () => {
    let cut = true;
    const data = { listCalendars: vi.fn(async () => [calendars[0]]), listEvents: vi.fn(async () => []), cutShort: () => cut, listTasks: vi.fn(async () => []), tasksPage: true, holds: ['events'], rooms: false } as unknown as CalendarData;
    const slot = document.body.appendChild(document.createElement('div'));
    render(<CalendarDataContext.Provider value={data}><CalendarPage sidebarSlot={slot} /></CalendarDataContext.Provider>);
    await screen.findByLabelText('Show Mine');
    const fetchNow = () => act(async () => { await new Promise((done) => (fcProps.at(-1)!.events as (i: unknown, ok: unknown, no: unknown) => void)({ start: new Date(0), end: new Date(1) }, done, done)); });
    await fetchNow();
    expect(screen.getByText(/^Not everything is shown/)).toBeTruthy();
    cut = false;
    await fetchNow();
    expect(screen.queryByText(/^Not everything is shown/)).toBeNull();
  });

  it('closes an open event when its calendar is no longer shared, and says why', async () => {
    let tell!: (what: 'calendars' | 'items') => void;
    const garden = { ...calendars[1], id: 'cal_g', name: 'Garden', kind: 'personal', role: 'editor', shared_by: 'ann@example.test' };
    let rows = [calendars[0], garden] as CalendarInfo[];
    const data = { listCalendars: vi.fn(async () => [...rows]), listEvents: vi.fn(async () => []), listTasks: vi.fn(async () => []), tasksPage: true, holds: ['events'], rooms: false,
      createEvent: vi.fn(), updateEvent: vi.fn(), onLate: (f: typeof tell) => { tell = f; return () => {}; } } as unknown as CalendarData;
    const slot = document.body.appendChild(document.createElement('div'));
    render(<CalendarDataContext.Provider value={data}><CalendarPage sidebarSlot={slot} /></CalendarDataContext.Provider>);
    await screen.findByLabelText('Show Garden');
    const open = (calendar_id: string) => act(() => (fcProps.at(-1)!.eventClick as (a: unknown) => void)({ event: { extendedProps: { info: {
      calendar_id, uid: 'u', etag: 'e', title: 'Plant beans', description: '', location: '', start: '2026-12-14T10:00:00.000Z', end: '2026-12-14T11:00:00.000Z',
      series_start: '2026-12-14T10:00:00.000Z', series_end: '2026-12-14T11:00:00.000Z', all_day: false, recurring: false, repeat: { freq: '', weekdays: [] }, editable: true } } } }));
    open('cal_g');
    await screen.findByRole('dialog');
    rows = [calendars[0]] as CalendarInfo[];
    act(() => tell('calendars'));
    expect((await screen.findByText('“Garden” is no longer shared with you.')).getAttribute('role')).toBe('alert');
    expect(screen.queryByRole('dialog')).toBeNull();
    // An event of the user's own stays open whatever leaves.
    rows = [calendars[0], garden] as CalendarInfo[];
    act(() => tell('calendars'));
    await screen.findByLabelText('Show Garden');
    open(calendars[0].id);
    await screen.findByRole('dialog');
    expect(screen.queryByText(/no longer shared/)).toBeNull();
    rows = [calendars[0]] as CalendarInfo[];
    act(() => tell('calendars'));
    await waitFor(() => expect(screen.queryByLabelText('Show Garden')).toBeNull());
    await act(async () => {});
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(screen.queryByText(/no longer shared/)).toBeNull();
  });

  it('disables New event when only subscribed calendars exist', async () => {
    const sub = { id: 'cal_s', name: 'Work', color: '', description: '', kind: 'personal', role: 'owner', components: ['VEVENT'], subscription: { host: 'h', refreshed_at: null, checked_at: null } };
    mockFetch({ '/api/calendars': () => [sub], '/api/events': () => [] });
    renderPage();
    await screen.findByLabelText('Show Work');
    expect((screen.getByRole('button', { name: 'New event' }) as HTMLButtonElement).disabled).toBe(true);
    expect(fcProps.at(-1)!.selectable).toBe(false);
  });

  it.each(['not json', '{}', '[1,"a"]'])('loadHidden survives %s', (raw) => {
    localStorage.setItem(HIDDEN_KEY, raw);
    expect([...loadHidden()]).toEqual(raw === '[1,"a"]' ? ['a'] : []);
  });
});
