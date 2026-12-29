import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { ShareCalendar } from './ShareCalendar';
import { confirmMember, shareCalendar, type PersonalCalendar } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';

vi.mock('../calendarAccount', () => ({ shareCalendar: vi.fn(), confirmMember: vi.fn(), calendarMembers: vi.fn(async () => []) }));
afterEach(() => { cleanup(); vi.resetAllMocks(); });
const calendar = { id: 'cal-1', name: 'Work' } as PersonalCalendar;
const session = { lifetime: new AbortController() } as unknown as CalendarSession;

it('a blocked share offers to confirm the new key, then shares', async () => {
  vi.mocked(shareCalendar)
    .mockResolvedValueOnce({ shared: false, blocked: true, safetyNumber: '11111 22222', member: 'usr_bob', head: 'ab12' })
    .mockResolvedValueOnce({ shared: true, safetyNumber: '11111 22222' });
  let finish!: () => void;
  vi.mocked(confirmMember).mockReturnValue(new Promise<void>(resolve => { finish = resolve; }));
  const changed = vi.fn();
  render(<ShareCalendar calendar={calendar} session={session} canShare onMembersChanged={changed} />);
  fireEvent.change(screen.getByLabelText("Member's email"), { target: { value: 'bob@example.test' } });
  fireEvent.click(screen.getByRole('button', { name: 'Share' }));
  const confirm = await screen.findByRole('button', { name: /confirm their new key/ });
  expect(screen.getByText('11111 22222')).toBeTruthy();
  expect(confirmMember).not.toHaveBeenCalled();
  fireEvent.click(confirm);
  // While confirming, nothing in the form can change what the retry shares.
  await waitFor(() => expect(screen.getByLabelText("Member's email").matches(':disabled')).toBe(true));
  expect(screen.getByLabelText('Access').matches(':disabled')).toBe(true);
  finish();
  await waitFor(() => expect(screen.getByText(/^Shared\./)).toBeTruthy());
  expect(changed).toHaveBeenCalledTimes(2); // the confirmation, then the share
  expect(confirmMember).toHaveBeenCalledWith(session, 'usr_bob', 'ab12', { address: undefined });
  expect(shareCalendar).toHaveBeenCalledTimes(2);
});
