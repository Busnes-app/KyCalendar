import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
// These assertions name the hosted (Krotri) products; brand.test.ts covers the public Ky profile.
vi.mock('../ky-ui/brand.json', async () => ({ default: (await import('../ky-ui/brand-krotri.json')).default }));
import { EventDialog } from './EventDialog';
import { CalendarDataContext, apiCalendarData } from '../calendarData';
import { emptyForm, formFromEvent } from '../eventForm';
import type { CalendarInfo, EventInfo } from '../calendarApi';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const cals: CalendarInfo[] = [
  { id: 'cal_p', name: 'Mine', color: '', description: '', kind: 'personal', role: 'owner', components: ['VEVENT'] },
  { id: 'cal_r', name: 'News', color: '', description: '', kind: 'group', role: 'reader', components: ['VEVENT'] },
];
const recurring: EventInfo = {
  calendar_id: 'cal_p', uid: 'u1', recurrence_id: '20261012T070000Z', etag: 'e1', title: 'Standup',
  description: 'notes https://example.com <img src=x onerror=alert(1)>', start: '2026-10-12T09:00:00+02:00',
  end: '2026-10-12T10:00:00+02:00', series_start: '2026-10-05T09:00:00+02:00', series_end: '2026-10-05T10:00:00+02:00',
  all_day: false, recurring: true, repeat: { freq: 'custom' }, zone: 'Europe/Berlin', editable: true,
};

function capture() {
  const calls: { method: string; url: string; body?: unknown; ifMatch?: string | null }[] = [];
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
    const headers = new Headers(init?.headers);
    calls.push({ method: init?.method ?? 'GET', url: String(input), body: init?.body ? JSON.parse(String(init.body)) : undefined, ifMatch: headers.get('If-Match') });
    return new Response(JSON.stringify({ etag: 'e2', uid: 'new' }), { status: init?.method === 'POST' ? 201 : 200 });
  });
  return calls;
}

describe('EventDialog', () => {
  it('creates an event in a writable calendar only', async () => {
    const calls = capture();
    const onDone = vi.fn();
    render(<EventDialog calendars={cals} initial={emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p')} onDone={onDone} onClose={vi.fn()} />);
    expect(screen.queryByRole('option', { name: 'News' })).toBeNull();
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(calls[0]).toMatchObject({ method: 'POST', url: '/api/calendars/cal_p/events' });
    expect((calls[0].body as { title: string }).title).toBe('Lunch');
  });

  it('creates a repeating event in one step', async () => {
    const calls = capture();
    const onDone = vi.fn();
    render(<EventDialog calendars={cals} initial={emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p')} onDone={onDone} onClose={vi.fn()} />);
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Standup' } });
    fireEvent.change(screen.getByLabelText('Repeat'), { target: { value: 'daily' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(calls[0]).toMatchObject({ method: 'POST', url: '/api/calendars/cal_p/events' });
    expect(calls[0].body).toMatchObject({ repeat: { freq: 'daily' } });
    expect(calls[0].body).not.toHaveProperty('scope');
  });

  it('keeps the first date among the days of a weekly series', async () => {
    const calls = capture();
    render(<EventDialog calendars={cals} initial={emptyForm(new Date(2026, 9, 7, 9), new Date(2026, 9, 7, 10), false, 'cal_p')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.change(screen.getByLabelText('Repeat'), { target: { value: 'weekly' } });
    const boxes = () => ['MO', 'TU', 'WE', 'TH', 'FR', 'SA', 'SU'].filter((d) => screen.getByLabelText<HTMLInputElement>(d).checked);
    const wednesday = screen.getByLabelText<HTMLInputElement>('WE');
    expect([boxes(), wednesday.disabled]).toEqual([['WE'], true]);
    fireEvent.click(screen.getByLabelText('FR'));
    expect(boxes()).toEqual(['WE', 'FR']);
    fireEvent.click(screen.getByLabelText('FR'));
    fireEvent.change(screen.getByLabelText('Start'), { target: { value: '2026-10-06T09:00' } });
    expect([boxes(), wednesday.disabled]).toEqual([['TU'], false]);
    fireEvent.click(screen.getByLabelText('TH'));
    fireEvent.change(screen.getByLabelText('Start'), { target: { value: '2026-10-05T09:00' } });
    expect(boxes()).toEqual(['MO', 'TU', 'TH']);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    const { repeat } = calls[0].body as { repeat: { freq: string; weekdays: string[] } };
    expect([repeat.freq, [...repeat.weekdays].sort()]).toEqual(['weekly', ['MO', 'TH', 'TU']]);
  });

  it('leaves a weekly series stored otherwise as it is', async () => {
    const calls = capture();
    const odd: EventInfo = { ...recurring, repeat: { freq: 'weekly', weekdays: ['TU'] } }; // it starts on a Monday
    render(<EventDialog calendars={cals} event={odd} initial={formFromEvent(odd, 'all')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByLabelText('All events'));
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'New name' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].body).toMatchObject({ title: 'New name', repeat: { freq: 'weekly', weekdays: ['TU'] } });
  });

  it('edits one occurrence or the series, keeping a custom rule, with If-Match', async () => {
    const calls = capture();
    render(<EventDialog calendars={cals} event={recurring} initial={formFromEvent(recurring, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByText('Custom (edit on your device)')).toBeTruthy();
    fireEvent.click(screen.getByLabelText('All events'));
    expect((screen.getByLabelText('Start') as HTMLInputElement).value).toContain('T');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0]).toMatchObject({ method: 'PUT', url: '/api/events/cal_p/u1', ifMatch: '"e1"' });
    expect(calls[0].body).toMatchObject({ scope: 'all', repeat: { freq: 'custom' }, zone: 'Europe/Berlin' });
    expect(new Date((calls[0].body as { start: string }).start).toISOString()).toBe('2026-10-05T07:00:00.000Z');
  });

  it('switches a changed occurrence to the series text for All events, keeping what the user typed', async () => {
    const calls = capture();
    const own: EventInfo = { ...recurring, title: 'Own', description: 'own notes', location: 'Own room', series_text: { title: 'Standup', description: 'series notes', location: 'Room 1' } };
    render(<EventDialog calendars={cals} event={own} initial={formFromEvent(own, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Own');
    fireEvent.change(screen.getByLabelText(/^Location/), { target: { value: 'Typed room' } });
    fireEvent.click(screen.getByLabelText('All events'));
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Standup');
    fireEvent.click(screen.getByLabelText('This event'));
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Own');
    fireEvent.click(screen.getByLabelText('All events'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].body).toMatchObject({ scope: 'all', title: 'Standup', description: 'series notes', location: 'Typed room' });
  });

  it('edits All events of a changed occurrence as the series\' own kind, all-day or timed', async () => {
    // A timed occurrence of an all-day series: the series stays all-day on its own dates.
    let calls = capture();
    const timed: EventInfo = { ...recurring, repeat: { freq: 'daily' }, series_start: '2026-10-05', series_end: '2026-10-06', series_all_day: true };
    render(<EventDialog calendars={cals} event={timed} initial={formFromEvent(timed, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByLabelText('All events'));
    expect((screen.getByLabelText('All day') as HTMLInputElement).checked).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].body).toMatchObject({ scope: 'all', all_day: true, start: '2026-10-05', end: '2026-10-06' });
    cleanup();
    vi.restoreAllMocks();

    // An all-day occurrence of a timed series: the series keeps its own times.
    calls = capture();
    const allDay: EventInfo = { ...recurring, repeat: { freq: 'daily' }, start: '2026-10-12', end: '2026-10-13', all_day: true, series_all_day: false };
    render(<EventDialog calendars={cals} event={allDay} initial={formFromEvent(allDay, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByLabelText('All events'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    const body = calls[0].body as { all_day: boolean; start: string; end: string };
    expect(body.all_day).toBe(false);
    expect(new Date(body.start).toISOString()).toBe('2026-10-05T07:00:00.000Z');
    expect(new Date(body.end).toISOString()).toBe('2026-10-05T08:00:00.000Z');
  });

  it('deletes one occurrence', async () => {
    const calls = capture();
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    render(<EventDialog calendars={cals} event={recurring} initial={formFromEvent(recurring, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].method).toBe('DELETE');
    expect(calls[0].url).toBe('/api/events/cal_p/u1?scope=this&recurrence_id=20261012T070000Z');
  });

  it('edits and deletes a changed occurrence without its series as that occurrence', async () => {
    const calls = capture();
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    // series_start is the first of several such occurrences, not this one.
    const alone: EventInfo = { ...recurring, recurring: false, alone: true, repeat: { freq: '' } };
    render(<EventDialog calendars={cals} event={alone} initial={formFromEvent(alone, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.queryByLabelText('All events')).toBeNull();
    expect(screen.queryByLabelText('Repeat')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    const body = calls[0].body as { start: string };
    expect(body).toMatchObject({ scope: 'this', recurrence_id: '20261012T070000Z' });
    expect(new Date(body.start).toISOString()).toBe('2026-10-12T07:00:00.000Z');
    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(calls).toHaveLength(2));
    expect(window.confirm).toHaveBeenCalledWith('Delete this event?');
    expect(calls[1].url).toBe('/api/events/cal_p/u1?scope=this&recurrence_id=20261012T070000Z');
  });

  it('reports a conflict and asks to reload', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(JSON.stringify({ error: 'changed', code: 'conflict' }), { status: 412 }));
    const onDone = vi.fn();
    render(<EventDialog calendars={cals} event={recurring} initial={formFromEvent(recurring, 'this')} onDone={onDone} onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(/changed elsewhere/i);
    expect(onDone).not.toHaveBeenCalled();
  });

  it('keeps what was typed when the server is busy, and Save sends it again', async () => {
    for (const event of [undefined, recurring]) {
      const answers = [503, 200];
      const sent: { url: string; body: unknown; ifMatch: string | null }[] = [];
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
        sent.push({ url: String(input), body: JSON.parse(String(init?.body)), ifMatch: new Headers(init?.headers).get('If-Match') });
        return new Response(JSON.stringify({ uid: 'new', etag: 'e2', code: 'unavailable' }), { status: answers.shift() });
      });
      const onDone = vi.fn(), onClose = vi.fn();
      const initial = event ? formFromEvent(event, 'this') : emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p');
      render(<EventDialog calendars={cals} event={event} initial={initial} onDone={onDone} onClose={onClose} />);
      fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Long title' } });
      fireEvent.change(screen.getByLabelText(/^Description/), { target: { value: 'Long text' } });
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await screen.findByRole('alert');
      expect([onDone.mock.calls.length, onClose.mock.calls.length]).toEqual([0, 0]);
      expect(screen.getByLabelText<HTMLInputElement>('Title').value).toBe('Long title');
      expect(screen.getByLabelText<HTMLTextAreaElement>(/^Description/).value).toBe('Long text');
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(onDone).toHaveBeenCalledOnce());
      expect(sent[1]).toEqual(sent[0]);
      expect(sent[0].body).toMatchObject({ title: 'Long title', description: 'Long text' });
      cleanup();
    }
  });

  it('shows a read-only event as text with safe links and no actions', () => {
    const ro = { ...recurring, calendar_id: 'cal_r', editable: false };
    const { container } = render(<EventDialog calendars={cals} event={ro} initial={formFromEvent(ro, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Delete' })).toBeNull();
    expect(container.querySelector('img')).toBeNull();
    expect([...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual(['https://example.com']);
  });

  it('says who booked an event and what the server added to it', () => {
    const ro = { ...recurring, editable: false, origin: { booked: true, room: true, ended: false, name: 'Eve', email: 'eve@example.test' } };
    const { unmount } = render(<EventDialog calendars={cals} event={ro} initial={formFromEvent(ro, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getAllByRole('note').map((n) => n.textContent)).toEqual(['Booked on a booking page by eve@example.test (name given: Eve).', 'The server added the video link.']);
    unmount();
    const late = { ...ro, origin: { booked: false, room: false, ended: true } };
    render(<EventDialog calendars={cals} event={late} initial={formFromEvent(late, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByRole('note').textContent).toBe("Saved with a key that people whose access had ended may still have. The app can't tell who wrote it.");
  });

  it('removes a booking from a calendar the user may change, and says that nobody is told', async () => {
    const booked = { ...recurring, recurring: false, recurrence_id: undefined, editable: false, origin: { booked: true, room: false, ended: false, email: 'eve@example.test' } };
    const deleteEvent = vi.fn(async () => {}), onDone = vi.fn();
    const confirm = vi.spyOn(window, 'confirm').mockReturnValueOnce(false).mockReturnValue(true);
    const open = (event: EventInfo) => render(<CalendarDataContext.Provider value={{ ...apiCalendarData, deleteEvent }}>
      <EventDialog calendars={cals} event={event} initial={formFromEvent(event, 'all')} onDone={onDone} onClose={vi.fn()} />
    </CalendarDataContext.Provider>);
    const { unmount } = open(booked);
    const remove = screen.getByRole('button', { name: 'Remove from calendar' });
    fireEvent.click(remove);
    expect(confirm.mock.calls[0][0]).toContain('No mail is sent');
    expect(deleteEvent).not.toHaveBeenCalled();
    fireEvent.click(remove);
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(deleteEvent.mock.calls).toEqual([[booked, 'all']]);
    unmount();
    // Not in a calendar the user only reads, and not where the guests' own part removes it.
    for (const other of [{ ...booked, calendar_id: 'cal_r' }, { ...booked, invite: { organizer: 'a@x.test', mine: false, ended: false, mark: false, answer: '', guests: [] } }]) {
      const view = open(other);
      expect(screen.queryByRole('button', { name: 'Remove from calendar' })).toBeNull();
      view.unmount();
    }
  });

  it('focuses Title when editing, Close when read-only, and Escape closes', () => {
    const onClose = vi.fn();
    const { unmount } = render(<EventDialog calendars={cals} initial={emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p')} onDone={vi.fn()} onClose={onClose} />);
    expect(document.activeElement).toBe(screen.getByLabelText('Title'));
    fireEvent(document.querySelector('dialog')!, new Event('cancel', { cancelable: true }));
    expect(onClose).toHaveBeenCalledTimes(1);
    unmount();
    const ro = { ...recurring, editable: false };
    render(<EventDialog calendars={cals} event={ro} initial={formFromEvent(ro, 'this')} onDone={vi.fn()} onClose={onClose} />);
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Close' }));
  });

  it('restores focus to the opener on unmount', () => {
    const opener = document.createElement('button');
    document.body.append(opener);
    opener.focus();
    const { unmount } = render(<EventDialog calendars={cals} initial={emptyForm(new Date(), new Date(), false, 'cal_p')} onDone={vi.fn()} onClose={vi.fn()} />);
    unmount();
    expect(document.activeElement).toBe(opener);
    opener.remove();
  });

  it('toggles all-day values', () => {
    render(<EventDialog calendars={cals} initial={emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByLabelText('All day'));
    const start = screen.getByLabelText('Start') as HTMLInputElement;
    expect(start.value).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    fireEvent.click(screen.getByLabelText('All day'));
    expect(start.value).toMatch(/T09:00$/);
    expect((screen.getByLabelText('End') as HTMLInputElement).value).toMatch(/T10:00$/);
  });

  it('sends scope all without recurrence_id for a non-recurring edit', async () => {
    const calls = capture();
    const one = { ...recurring, recurring: false, recurrence_id: undefined, repeat: { freq: '' as const } };
    render(<EventDialog calendars={cals} event={one} initial={formFromEvent(one, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.queryByLabelText('All events')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].body).toMatchObject({ scope: 'all' });
    expect(calls[0].body).not.toHaveProperty('recurrence_id');
  });

  it('warns that All events drops single-event changes, and confirms deleting every occurrence', async () => {
    const calls = capture();
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true);
    render(<EventDialog calendars={cals} event={recurring} initial={formFromEvent(recurring, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    expect(screen.queryByText(/removes changes made to single events/)).toBeNull();
    fireEvent.click(screen.getByLabelText('All events'));
    expect(screen.getByText('Moving all events removes changes made to single events, including deleted ones.')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    expect(confirm).toHaveBeenCalledWith('Delete every occurrence of this event?');
    await waitFor(() => expect(calls).toHaveLength(1));
    expect(calls[0].url).toBe('/api/events/cal_p/u1?scope=all');
  });

  it('keeps typed text when the scope changes', () => {
    render(<EventDialog calendars={cals} event={recurring} initial={formFromEvent(recurring, 'this')} onDone={vi.fn()} onClose={vi.fn()} />);
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Typed' } });
    fireEvent.click(screen.getByLabelText('All events'));
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Typed');
  });

  it('shows the new event when the dialog is reopened with a new key', () => {
    const b = { ...recurring, uid: 'u2', title: 'Other' };
    const el = (ev: EventInfo, key: number) => <EventDialog key={key} calendars={cals} event={ev} initial={formFromEvent(ev, 'this')} onDone={vi.fn()} onClose={vi.fn()} />;
    const { rerender } = render(el(recurring, 1));
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'edited A' } });
    rerender(el(b, 2));
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Other');
  });

  describe('with scheduling', () => {
    const newForm = () => emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p');
    const meeting: EventInfo = {
      ...recurring, recurring: false, recurrence_id: undefined, repeat: { freq: '' }, organizer: 'me@example.com',
      attendees: [{ email: 'me@example.com', status: 'ACCEPTED' }, { email: 'ann@example.com', status: 'TENTATIVE' }, { email: 'bob@example.com', status: 'NEEDS-ACTION' }],
    };

    it('invites people on create, ignoring bad, duplicate and own addresses', async () => {
      const calls = capture();
      render(<EventDialog calendars={cals} initial={newForm()} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      const input = screen.getByLabelText('People');
      fireEvent.change(input, { target: { value: 'nope' } });
      fireEvent.click(screen.getByRole('button', { name: 'Invite' }));
      expect(screen.getByRole('alert').textContent).toMatch(/email address/);
      for (const v of ['ann@example.com', 'ANN@example.com', 'Me@Example.com']) {
        fireEvent.change(input, { target: { value: v } });
        expect(fireEvent.keyDown(input, { key: 'Enter' })).toBe(false); // Enter invites; default (submit) prevented
      }
      expect(screen.getByText('Awaiting reply')).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Remove ann@example.com' })).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(1));
      expect(calls[0].body).toMatchObject({ attendees: ['ann@example.com'] });
    });

    it('sends no attendees on a plain create or an edit that leaves people alone', async () => {
      const calls = capture();
      const { unmount } = render(<EventDialog calendars={cals} initial={newForm()} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(1));
      unmount();
      render(<EventDialog calendars={cals} event={meeting} initial={formFromEvent(meeting, 'this')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      expect(screen.getByText('Maybe')).toBeTruthy();
      expect(screen.queryByRole('button', { name: 'Remove me@example.com' })).toBeNull();
      fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Renamed' } });
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(2));
      expect(calls[0].body).not.toHaveProperty('attendees');
      expect(calls[1].body).not.toHaveProperty('attendees');
    });

    it('sends an empty list when everyone is removed', async () => {
      const calls = capture();
      render(<EventDialog calendars={cals} event={meeting} initial={formFromEvent(meeting, 'this')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      fireEvent.click(screen.getByRole('button', { name: 'Remove ann@example.com' }));
      fireEvent.click(screen.getByRole('button', { name: 'Remove bob@example.com' }));
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(1));
      expect(calls[0]).toMatchObject({ method: 'PUT', body: { attendees: [] } });
    });

    it('changes guests only for all events of a series', async () => {
      const calls = capture();
      const series: EventInfo = { ...meeting, recurring: true, recurrence_id: '20261012T070000Z', repeat: { freq: 'weekly' } };
      render(<EventDialog calendars={cals} event={series} initial={formFromEvent(series, 'this')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      expect(screen.queryByLabelText('People')).toBeNull();
      expect(screen.getByText(/choose All events/)).toBeTruthy();
      fireEvent.click(screen.getByLabelText('All events'));
      fireEvent.click(screen.getByRole('button', { name: 'Remove bob@example.com' }));
      fireEvent.click(screen.getByLabelText('This event'));
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(1));
      expect(calls[0].body).toMatchObject({ scope: 'this' });
      expect(calls[0].body).not.toHaveProperty('attendees');
    });

    it('lets an invitee answer with If-Match, for the occurrence chosen', async () => {
      const calls = capture();
      const onDone = vi.fn();
      const inv = { ...recurring, organizer: 'boss@example.com', attendees: [{ email: 'boss@example.com', status: 'ACCEPTED' }, { email: 'me@example.com', status: 'TENTATIVE' }], my_status: 'TENTATIVE' };
      render(<EventDialog calendars={cals} event={inv} initial={formFromEvent(inv, 'this')} onDone={onDone} onClose={vi.fn()} scheduling me="me@example.com" />);
      expect(screen.getByText('Organized by boss@example.com')).toBeTruthy();
      expect(screen.getByText('Accepted')).toBeTruthy();
      expect(screen.queryByLabelText('People')).toBeNull();
      expect(screen.getByRole('button', { name: 'Maybe' }).getAttribute('aria-pressed')).toBe('true');
      expect(screen.getByRole('button', { name: 'Decline' }).getAttribute('aria-pressed')).toBe('false');
      fireEvent.click(screen.getByRole('button', { name: 'Accept' }));
      await waitFor(() => expect(onDone).toHaveBeenCalled());
      expect(calls[0]).toMatchObject({ method: 'POST', url: '/api/events/cal_p/u1/rsvp', ifMatch: '"e1"', body: { partstat: 'ACCEPTED', recurrence_id: '20261012T070000Z' } });
    });

    it('marks a cancelled invitation and offers no answer, only Delete', () => {
      const inv = { ...meeting, organizer: 'boss@example.com', my_status: 'ACCEPTED', cancelled: true };
      render(<EventDialog calendars={cals} event={inv} initial={formFromEvent(inv, 'this')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      expect(screen.getByRole('note').textContent).toMatch(/Cancelled/);
      expect(screen.queryByRole('button', { name: 'Accept' })).toBeNull();
      expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
    });

    it('shows the server message when an answer fails', async () => {
      vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(JSON.stringify({ error: 'You are not invited', code: 'not_invited' }), { status: 422 }));
      const inv = { ...meeting, editable: false, organizer: 'boss@example.com', my_status: 'NEEDS-ACTION' };
      render(<EventDialog calendars={cals} event={inv} initial={formFromEvent(inv, 'this')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      fireEvent.click(screen.getByRole('button', { name: 'Decline' }));
      expect((await screen.findByRole('alert')).textContent).toBe('You are not invited');
    });

    it('renders nothing new with scheduling off', () => {
      const inv = { ...meeting, organizer: 'boss@example.com', my_status: 'ACCEPTED' };
      const { unmount } = render(<EventDialog calendars={cals} event={inv} initial={formFromEvent(inv, 'this')} onDone={vi.fn()} onClose={vi.fn()} me="me@example.com" />);
      expect(screen.queryByText(/Organized by/)).toBeNull();
      expect(screen.queryByRole('button', { name: 'Accept' })).toBeNull();
      unmount();
      render(<EventDialog calendars={cals} initial={newForm()} onDone={vi.fn()} onClose={vi.fn()} me="me@example.com" />);
      expect(screen.queryByLabelText('People')).toBeNull();
    });
  });

  describe('video meetings', () => {
    const single: EventInfo = { ...recurring, recurring: false, recurrence_id: undefined, repeat: { freq: '' }, description: '' };
    const newForm = () => emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p');

    it('shows no switch unless KyMessages is available', () => {
      render(<EventDialog calendars={cals} initial={newForm()} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      expect(screen.queryByRole('switch', { name: 'Video meeting' })).toBeNull();
      expect(screen.queryByText(/outside your organisation/)).toBeNull();
    });

    it('turns on with the first guest until the user chooses, and sends the choice', async () => {
      const calls = capture();
      const onDone = vi.fn();
      render(<EventDialog calendars={cals} initial={newForm()} onDone={onDone} onClose={vi.fn()} scheduling meetings me="me@example.com" />);
      const toggle = screen.getByRole('switch', { name: 'Video meeting' }) as HTMLInputElement;
      expect(toggle.checked).toBe(false);
      expect(screen.getByText(/get their own guest link in their invitation when Krotri Chat lets guests join/)).toBeTruthy();
      fireEvent.change(screen.getByLabelText('People'), { target: { value: 'ann@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Invite' }));
      expect(toggle.checked).toBe(true);
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(onDone).toHaveBeenCalled());
      expect(calls[0].body).toMatchObject({ meeting: true, attendees: ['ann@example.com'] });
    });

    it('sends meeting only when the switch changed, and only for all events', async () => {
      const calls = capture();
      const onDone = vi.fn();
      render(<EventDialog calendars={cals} event={{ ...single, meeting: true, meeting_url: 'https://chat.example/#/room/!a:example' }} initial={formFromEvent(single, 'all')} onDone={onDone} onClose={vi.fn()} meetings me="me@example.com" />);
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(onDone).toHaveBeenCalled());
      expect(calls[0].body).not.toHaveProperty('meeting');
      cleanup();
      render(<EventDialog calendars={cals} event={{ ...single, meeting: true }} initial={formFromEvent(single, 'all')} onDone={onDone} onClose={vi.fn()} meetings me="me@example.com" />);
      fireEvent.click(screen.getByRole('switch', { name: 'Video meeting' }));
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(2));
      expect(calls[1].body).toMatchObject({ meeting: false });
    });

    it('shows Join, a pending link and a refusal to the organizer', () => {
      render(<EventDialog calendars={cals} event={{ ...single, meeting: true, meeting_url: 'https://chat.example/#/room/!a:example' }} initial={formFromEvent(single, 'all')} onDone={vi.fn()} onClose={vi.fn()} meetings me="me@example.com" />);
      const open = vi.spyOn(window, 'open').mockReturnValue(null);
      fireEvent.click(screen.getByRole('button', { name: 'Join video meeting' }));
      expect(open).toHaveBeenCalledWith('https://chat.example/#/room/!a:example', '_blank', 'noopener,noreferrer');
      cleanup();
      render(<EventDialog calendars={cals} event={{ ...single, meeting: true }} initial={formFromEvent(single, 'all')} onDone={vi.fn()} onClose={vi.fn()} meetings me="me@example.com" />);
      expect(screen.getByRole('status').textContent).toBe('Meeting link pending');
      cleanup();
      render(<EventDialog calendars={cals} event={{ ...single, meeting: true, meeting_error: 'no_user' }} initial={formFromEvent(single, 'all')} onDone={vi.fn()} onClose={vi.fn()} meetings me="me@example.com" />);
      expect(screen.getByRole('alert').textContent).toMatch(/no Krotri Chat account/);
    });

    it('gives an invitee Join and no switch, and never links anything but https', () => {
      const invite: EventInfo = { ...single, organizer: 'boss@example.com', my_status: 'NEEDS-ACTION', attendees: [{ email: 'me@example.com', status: 'NEEDS-ACTION' }], meeting_url: 'https://chat.example/#/room/!b:example' };
      render(<EventDialog calendars={cals} event={invite} initial={formFromEvent(invite, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling meetings me="me@example.com" />);
      expect(screen.getByRole('button', { name: 'Join video meeting' })).toBeTruthy();
      expect(screen.queryByRole('switch')).toBeNull();
      cleanup();
      render(<EventDialog calendars={cals} event={{ ...invite, meeting_url: 'javascript:alert(1)' }} initial={formFromEvent(invite, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling meetings me="me@example.com" />);
      expect(screen.queryByRole('button', { name: 'Join video meeting' })).toBeNull();
    });
  });

  describe('meeting guests', () => {
    const single: EventInfo = { ...recurring, recurring: false, recurrence_id: undefined, repeat: { freq: '' }, description: '', meeting: true };
    const line = (ev: EventInfo) => {
      render(<EventDialog calendars={cals} event={ev} initial={formFromEvent(ev, 'all')} onDone={vi.fn()} onClose={vi.fn()} meetings me="me@example.com" />);
      const text = screen.getByRole('switch', { name: 'Video meeting' }).closest('form')!.textContent!;
      cleanup();
      return text;
    };
    it('says which attendees cannot join and why, or that they get their own link', () => {
      expect(line({ ...single, guests: ['out@x.test'], guests_error: 'guests_off' })).toContain('out@x.test cannot join: Krotri Chat does not let people outside the organisation join meetings.');
      expect(line({ ...single, guests: ['out@x.test', 'eve@y.test'], guests_error: 'guests_unsupported' })).toContain('out@x.test, eve@y.test cannot join: this Krotri Chat cannot take guests yet.');
      expect(line({ ...single, guests: ['out@x.test'] })).toContain('out@x.test can join as guests, each with their own link sent only in their invitation.');
    });
  });

  describe('chat', () => {
    const invite: EventInfo = {
      ...recurring, recurring: false, recurrence_id: undefined, repeat: { freq: '' }, description: '', organizer: 'boss@example.com', my_status: 'ACCEPTED',
      attendees: [{ email: 'me@example.com', status: 'ACCEPTED' }, { email: 'ann@example.com', status: 'ACCEPTED' }, { email: 'eve@elsewhere.test', status: 'NEEDS-ACTION' }],
    };
    // The organisation is boss@ and ann@; chat answers with reply.
    function suite(reply: { status: number; body: unknown }) {
      const asked: string[] = [];
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
        const url = String(input);
        asked.push(`${init?.method ?? 'GET'} ${url}${init?.body ? ' ' + String(init.body) : ''}`);
        if (url.startsWith('/api/suite/people?')) return new Response(JSON.stringify({ people: [{ sub: 's1', name: 'Boss', email: 'boss@example.com' }, { sub: 's2', name: 'Ann', email: 'ann@example.com' }] }));
        return new Response(JSON.stringify(reply.body), { status: reply.status });
      });
      return asked;
    }

    it('offers Chat on organisation people only, never the user, and opens the link', async () => {
      const asked = suite({ status: 200, body: { url: 'https://chat.example/#/user/@ann:example' } });
      const open = vi.spyOn(window, 'open').mockReturnValue(null);
      render(<EventDialog calendars={cals} event={invite} initial={formFromEvent(invite, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling chat me="me@example.com" />);
      await screen.findByRole('button', { name: 'Chat with ann@example.com' });
      expect(screen.getByRole('button', { name: 'Chat with boss@example.com' })).toBeTruthy();
      expect(screen.queryByRole('button', { name: 'Chat with eve@elsewhere.test' })).toBeNull();
      expect(screen.queryByRole('button', { name: 'Chat with me@example.com' })).toBeNull();
      expect(asked[0]).toBe('GET /api/suite/people?email=boss%40example.com&email=ann%40example.com&email=eve%40elsewhere.test');
      fireEvent.click(screen.getByRole('button', { name: 'Chat with ann@example.com' }));
      await waitFor(() => expect(open).toHaveBeenCalledWith('https://chat.example/#/user/@ann:example', '_blank', 'noopener,noreferrer'));
      expect(asked[1]).toBe('POST /api/suite/chat {"email":"ann@example.com"}');
    });

    it('says who is not on KyMessages, and never opens anything but https', async () => {
      suite({ status: 404, body: { error: 'x', code: 'no_target' } });
      const open = vi.spyOn(window, 'open').mockReturnValue(null);
      render(<EventDialog calendars={cals} event={invite} initial={formFromEvent(invite, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling chat me="me@example.com" />);
      fireEvent.click(await screen.findByRole('button', { name: 'Chat with ann@example.com' }));
      expect((await screen.findByRole('alert')).textContent).toBe("This person isn't on Krotri Chat yet.");
      cleanup();
      vi.restoreAllMocks();
      suite({ status: 200, body: { url: 'javascript:alert(1)' } });
      const open2 = vi.spyOn(window, 'open').mockReturnValue(null);
      render(<EventDialog calendars={cals} event={invite} initial={formFromEvent(invite, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling chat me="me@example.com" />);
      fireEvent.click(await screen.findByRole('button', { name: 'Chat with ann@example.com' }));
      expect((await screen.findByRole('alert')).textContent).toMatch(/Could not open the chat/);
      expect(open).not.toHaveBeenCalled();
      expect(open2).not.toHaveBeenCalled();
    });

    it('offers nothing and asks nothing without Element in the suite apps', async () => {
      const asked = suite({ status: 200, body: {} });
      render(<EventDialog calendars={cals} event={invite} initial={formFromEvent(invite, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
      await new Promise((r) => setTimeout(r, 10));
      expect(screen.queryByRole('button', { name: /^Chat with/ })).toBeNull();
      expect(asked).toHaveLength(0);
    });

    it('offers Chat in the organizer\'s People list', async () => {
      suite({ status: 200, body: {} });
      const mine: EventInfo = { ...invite, organizer: 'me@example.com', my_status: undefined };
      render(<EventDialog calendars={cals} event={mine} initial={formFromEvent(mine, 'all')} onDone={vi.fn()} onClose={vi.fn()} scheduling chat me="me@example.com" />);
      await screen.findByRole('button', { name: 'Chat with ann@example.com' });
      expect(screen.getByRole('button', { name: 'Remove ann@example.com' })).toBeTruthy();
      expect(screen.queryByRole('button', { name: 'Chat with eve@elsewhere.test' })).toBeNull();
    });
  });

  describe('files from KyDrive', () => {
    const single: EventInfo = { ...recurring, recurring: false, recurrence_id: undefined, repeat: { freq: '' }, description: '' };
    const linked: EventInfo = { ...single, files: [{ name: 'Report.pdf', url: 'https://drive.example/l/#a' }] };

    it('adds picked files and sends the list only when it changed', async () => {
      const calls = capture();
      const popup = { closed: false } as unknown as Window;
      const open = vi.spyOn(window, 'open').mockReturnValue(popup);
      const onDone = vi.fn();
      render(<EventDialog calendars={cals} event={linked} initial={formFromEvent(linked, 'all')} onDone={onDone} onClose={vi.fn()} drive="https://drive.example" />);
      expect(screen.getByText(/outside your organisation see the file/)).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Add file from Krotri Drive' }));
      expect(String(open.mock.calls[0][0])).toMatch(/^https:\/\/drive\.example\/pick\?origin=.+&mode=link$/);
      window.dispatchEvent(new MessageEvent('message', { origin: 'https://drive.example', source: popup, data: { type: 'kydrive.picked', files: [{ name: 'Budget', size: 1, url: 'https://drive.example/l/#b' }] } }));
      await screen.findByRole('link', { name: 'Budget' });
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(onDone).toHaveBeenCalled());
      expect(calls[0].body).toMatchObject({ files: [{ name: 'Report.pdf', url: 'https://drive.example/l/#a' }, { name: 'Budget', url: 'https://drive.example/l/#b' }] });
    });

    it('keeps files untouched on a save that did not change them, and removes on Remove', async () => {
      const calls = capture();
      const onDone = vi.fn();
      render(<EventDialog calendars={cals} event={linked} initial={formFromEvent(linked, 'all')} onDone={onDone} onClose={vi.fn()} />);
      expect(screen.queryByRole('button', { name: 'Add file from Krotri Drive' })).toBeNull(); // no Krotri Drive in the suite
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(1));
      expect(calls[0].body).not.toHaveProperty('files');
      fireEvent.click(screen.getByRole('button', { name: 'Remove Report.pdf' }));
      fireEvent.click(screen.getByRole('button', { name: 'Save' }));
      await waitFor(() => expect(calls).toHaveLength(2));
      expect(calls[1].body).toMatchObject({ files: [] });
    });

    it('lists files in the event view, linking https only', () => {
      const shown: EventInfo = { ...linked, editable: false, files: [...linked.files!, { name: 'Bad', url: 'javascript:alert(1)' }] };
      render(<EventDialog calendars={cals} event={shown} initial={formFromEvent(shown, 'all')} onDone={vi.fn()} onClose={vi.fn()} />);
      const link = screen.getByRole('link', { name: 'Report.pdf' });
      expect(link.getAttribute('href')).toBe('https://drive.example/l/#a');
      expect(link.getAttribute('rel')).toBe('noopener noreferrer');
      expect(screen.queryByText('Bad')).toBeNull();
    });
  });

  it('prefills guests from a New meeting link and saves them only on Save', async () => {
    const calls = capture();
    const onDone = vi.fn();
    render(<EventDialog calendars={cals} initial={{ ...emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p'), title: '<img src=x onerror=alert(1)>' }} initialPeople={['ann@example.com', 'me@example.com']} onDone={onDone} onClose={vi.fn()} scheduling me="me@example.com" />);
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('<img src=x onerror=alert(1)>');
    expect(document.querySelector('img')).toBeNull();
    expect(screen.getByText('ann@example.com')).toBeTruthy();
    expect(calls).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(calls[0].body).toMatchObject({ attendees: ['ann@example.com'] });
  });

  it('suggests organisation people in the Invite field', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => new Response(JSON.stringify(String(input).startsWith('/api/suite/people?q=al')
      ? { people: [{ sub: 's', name: 'Alice <b>Example</b>', email: 'alice@example.com' }, { name: 1 }] } : {}), { status: 200 }));
    render(<EventDialog calendars={cals} initial={emptyForm(new Date('2026-10-07T09:00:00Z'), new Date('2026-10-07T10:00:00Z'), false, 'cal_p')} onDone={vi.fn()} onClose={vi.fn()} scheduling me="me@example.com" />);
    fireEvent.change(screen.getByLabelText('People'), { target: { value: 'al' } });
    await waitFor(() => expect(document.querySelectorAll('#kc-invite-people option')).toHaveLength(1));
    const option = document.querySelector('#kc-invite-people option') as HTMLOptionElement;
    expect(option.value).toBe('alice@example.com');
    expect(option.textContent).toBe('Alice <b>Example</b>');
  });
});
