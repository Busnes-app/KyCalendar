import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { startCalendarLogin } from '../calendarLogin';
import type { CalendarSession } from '../calendarSession';
import { NewKey, StoreKeyAgain } from './StoreKeyAgain';

vi.mock('../calendarLogin', () => ({ startCalendarLogin: vi.fn() }));
const mark = 'ky-calendar-store-again';
const issuer = 'https://id.example';
const login = vi.mocked(startCalendarLogin);
const storeAgain = vi.fn<() => Promise<'stored' | 'sign-in'>>();
const session = { storeAgain, lifetime: new AbortController() } as unknown as CalendarSession;
const button = () => screen.getByRole('button');

beforeEach(() => { sessionStorage.clear(); login.mockResolvedValue(undefined); });
afterEach(() => { cleanup(); vi.resetAllMocks(); });

it('stores nothing unasked, warns before a sign-out and says when it is stored', async () => {
  storeAgain.mockResolvedValue('stored');
  render(<StoreKeyAgain session={session} issuer={issuer} />);
  expect(screen.getByRole('group', { name: 'Encryption key' }).textContent).toContain('Don’t sign out here before that');
  expect(storeAgain).not.toHaveBeenCalled();
  fireEvent.click(button());
  fireEvent.click(button()); // once
  await waitFor(() => expect(screen.getByRole('status').textContent).toContain('Your key is stored.'));
  expect(storeAgain).toHaveBeenCalledOnce();
  expect(login).not.toHaveBeenCalled();
});

it('has the sign-in confirmed, then stores by itself, and never asks for a second one', async () => {
  storeAgain.mockResolvedValue('sign-in');
  render(<StoreKeyAgain session={session} issuer={issuer} />);
  fireEvent.click(button());
  await waitFor(() => expect(login).toHaveBeenCalledWith(issuer, '/', true, false, session.lifetime.signal));
  expect(sessionStorage.getItem(mark)).toBe('1');
  cleanup(); // the page that the sign-in returns to
  render(<StoreKeyAgain session={session} issuer={issuer} />);
  await screen.findByRole('alert');
  expect(storeAgain).toHaveBeenCalledTimes(2);
  expect(login).toHaveBeenCalledOnce();
  expect(sessionStorage.getItem(mark)).toBeNull();
});

it('says that the key is still here after a failure, and tries again', async () => {
  storeAgain.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce('stored');
  render(<StoreKeyAgain session={session} issuer={issuer} />);
  fireEvent.click(button());
  expect((await screen.findByRole('alert')).textContent).toContain('This browser still has it.');
  fireEvent.click(button());
  await screen.findByRole('status');
});

it('forgets the mark when the sign-in can not start', async () => {
  storeAgain.mockResolvedValue('sign-in');
  login.mockRejectedValue(new Error('offline'));
  render(<StoreKeyAgain session={session} issuer={issuer} />);
  fireEvent.click(button());
  await screen.findByRole('alert');
  expect(sessionStorage.getItem(mark)).toBeNull();
});

it('Settings starts a sign-in without signing out', async () => {
  render(<NewKey issuer={issuer} />);
  fireEvent.click(screen.getByRole('button', { name: 'Get my new key' }));
  await waitFor(() => expect(login).toHaveBeenCalledWith(issuer, '/', true, false, expect.any(AbortSignal)));
  login.mockRejectedValueOnce(new Error('offline'));
  cleanup();
  render(<NewKey issuer={issuer} />);
  fireEvent.click(button());
  await screen.findByRole('alert');
});
