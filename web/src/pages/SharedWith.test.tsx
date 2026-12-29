import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { SharedWith } from './SharedWith';
import { calendarMembers, changeAccess, shareCalendar, type PersonalCalendar } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';

vi.mock('../calendarAccount', () => ({ calendarMembers: vi.fn(), changeAccess: vi.fn(), shareCalendar: vi.fn() }));
const calendar = { id: 'cal-1', name: 'Work', named: true } as PersonalCalendar;
const session = { lifetime: new AbortController() } as unknown as CalendarSession;
const changed = vi.fn();
const bob = { account: 'usr_bob', email: 'bob@example.test', role: 'editor', waiting: false };
const confirm = vi.fn();
beforeEach(() => { vi.stubGlobal('confirm', confirm); vi.mocked(calendarMembers).mockResolvedValue([bob]); });
afterEach(() => { cleanup(); vi.resetAllMocks(); vi.unstubAllGlobals(); });
const show = (c = calendar, canShare = true) => render(<SharedWith calendar={c} session={session} canShare={canShare} onChanged={changed} />);

it('stops a share only after the user agrees, then reads the calendar again', async () => {
  show();
  const stop = await screen.findByRole('button', { name: 'Stop sharing with bob@example.test' });
  confirm.mockReturnValueOnce(false);
  fireEvent.click(stop);
  expect(changeAccess).not.toHaveBeenCalled();
  confirm.mockReturnValueOnce(true);
  fireEvent.click(stop);
  await waitFor(() => expect(changed).toHaveBeenCalledOnce());
  expect(changeAccess).toHaveBeenCalledWith(session, calendar, 'usr_bob', '', 'Work');
  expect(String(confirm.mock.calls[1][0])).toMatch(/lose access right away.*may still have what they opened.*keeps the name “Work”/);
  cleanup();
  // A stand-in is no name to keep.
  const { named: _, ...unnamed } = { ...calendar, name: 'Unnamed calendar' };
  confirm.mockReturnValueOnce(true);
  show(unnamed);
  fireEvent.click(await screen.findByRole('button', { name: 'Stop sharing with bob@example.test' }));
  await waitFor(() => expect(changeAccess).toHaveBeenLastCalledWith(session, unnamed, 'usr_bob', '', ''));
  expect(String(confirm.mock.calls[2][0])).toMatch(/have to name the calendar again/);
});

it('lowers access with a signed change and raises it with a share', async () => {
  show();
  const access = await screen.findByLabelText('Access for bob@example.test');
  fireEvent.change(access, { target: { value: 'reader' } });
  await waitFor(() => expect(changed).toHaveBeenCalledOnce());
  expect(changeAccess).toHaveBeenCalledWith(session, calendar, 'usr_bob', 'reader');
  expect(shareCalendar).not.toHaveBeenCalled();
  cleanup();
  vi.mocked(calendarMembers).mockResolvedValue([{ ...bob, role: 'reader' }]);
  vi.mocked(shareCalendar).mockResolvedValue({ shared: true, safetyNumber: '1' });
  show();
  fireEvent.change(await screen.findByLabelText('Access for bob@example.test'), { target: { value: 'editor' } });
  await waitFor(() => expect(shareCalendar).toHaveBeenCalledWith(session, calendar, 'bob@example.test', 'editor'));
  expect(changeAccess).toHaveBeenCalledOnce();
});

it('lowers a member who still waits for keys, and never raises one', async () => {
  vi.mocked(calendarMembers).mockResolvedValue([{ ...bob, waiting: true }]);
  show();
  const access = await screen.findByLabelText<HTMLSelectElement>('Access for bob@example.test');
  expect(access.disabled).toBe(false);
  fireEvent.change(access, { target: { value: 'reader' } });
  await waitFor(() => expect(changeAccess).toHaveBeenCalledExactlyOnceWith(session, calendar, 'usr_bob', 'reader'));
  expect(shareCalendar).not.toHaveBeenCalled();
  cleanup();
  vi.mocked(calendarMembers).mockResolvedValue([{ ...bob, role: 'reader', waiting: true }]);
  show();
  expect((await screen.findByLabelText<HTMLSelectElement>('Access for bob@example.test')).disabled).toBe(true);
});

it('only lowers and stops while nobody may get more access, and says when nobody is left', async () => {
  show(calendar, false);
  fireEvent.change(await screen.findByLabelText('Access for bob@example.test'), { target: { value: 'reader' } });
  await waitFor(() => expect(changeAccess).toHaveBeenCalledExactlyOnceWith(session, calendar, 'usr_bob', 'reader'));
  cleanup();
  vi.mocked(calendarMembers).mockResolvedValue([{ ...bob, role: 'reader' }]);
  show(calendar, false);
  expect((await screen.findByLabelText<HTMLSelectElement>('Access for bob@example.test')).disabled).toBe(true);
  expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Stop sharing with bob@example.test' }).disabled).toBe(false);
  cleanup();
  vi.mocked(calendarMembers).mockResolvedValue([]);
  show(calendar, false);
  expect(await screen.findByText(/Not shared with any one person/)).toBeTruthy();
});

it('offers to finish for a member who has no key yet, at the access they were given', async () => {
  vi.mocked(calendarMembers).mockResolvedValue([{ ...bob, role: 'reader', waiting: true }]);
  vi.mocked(shareCalendar).mockResolvedValue({ shared: true, safetyNumber: '1' });
  show();
  fireEvent.click(await screen.findByRole('button', { name: 'Finish sharing with bob@example.test' }));
  await waitFor(() => expect(shareCalendar).toHaveBeenCalledWith(session, calendar, 'bob@example.test', 'reader'));
  expect(changeAccess).not.toHaveBeenCalled();
});

it('says why a change failed and when the list could not be read', async () => {
  vi.mocked(changeAccess).mockRejectedValue(new Error('Calendar could not confirm the change. Try again.'));
  confirm.mockReturnValue(true);
  show();
  fireEvent.click(await screen.findByRole('button', { name: 'Stop sharing with bob@example.test' }));
  expect((await screen.findByRole('alert')).textContent).toMatch(/could not confirm the change/);
  expect(changed).toHaveBeenCalledOnce();
  cleanup();
  vi.mocked(calendarMembers).mockRejectedValue(new Error('x'));
  show();
  expect((await screen.findByRole('alert')).textContent).toMatch(/could not read who/);
});
