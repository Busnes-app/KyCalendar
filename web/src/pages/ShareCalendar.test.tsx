import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { ShareCalendar } from './ShareCalendar';
import { shareCalendar, type PersonalCalendar } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';

vi.mock('../calendarAccount', () => ({ shareCalendar: vi.fn(), calendarMembers: vi.fn(async () => []) }));
afterEach(() => { cleanup(); vi.resetAllMocks(); });
const changed = vi.fn();
const calendar = { id: 'cal-1', name: 'Work' } as PersonalCalendar;
const session = { lifetime: new AbortController() } as unknown as CalendarSession;

it('clears the previous member\'s result when the recipient or access changes', async () => {
  vi.mocked(shareCalendar).mockResolvedValue({ shared: true, safetyNumber: '11111 22222' });
  render(<ShareCalendar calendar={calendar} session={session} canShare onMembersChanged={changed} />);
  const email = screen.getByLabelText("Member's email");
  fireEvent.change(email, { target: { value: 'alice@example.test' } });
  fireEvent.click(screen.getByRole('button', { name: 'Share' }));
  await waitFor(() => expect(screen.getByText('11111 22222')).toBeTruthy());
  fireEvent.change(email, { target: { value: 'bob@example.test' } });
  expect(screen.queryByText('11111 22222')).toBeNull();

  vi.mocked(shareCalendar).mockRejectedValue(new Error('No Calendar member uses that address.'));
  fireEvent.click(screen.getByRole('button', { name: 'Share' }));
  await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/No Calendar member/));
  expect(changed).toHaveBeenCalledOnce(); // only the share that was stored
  fireEvent.change(screen.getByLabelText('Access'), { target: { value: 'editor' } });
  expect(screen.queryByRole('alert')).toBeNull();
});
