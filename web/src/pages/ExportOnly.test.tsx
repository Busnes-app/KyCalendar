import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { CalendarSession } from '../calendarSession';
import { CalendarKeyScreen } from './CalendarKeyScreen';
import { ExportOnly } from './ExportOnly';

vi.mock('../sealedCalendarData', () => ({ sealedCalendarDataFor: vi.fn() }));
afterEach(cleanup);
const session = { lifetime: new AbortController(), guard: vi.fn() } as unknown as CalendarSession;

it.each([[true, /is due to be deleted/], [false, /plan is paused/]])('says why (due for deletion: %s), and offers the export and signing out', (leaving, why) => {
  const signOut = vi.fn(async () => {});
  render(<ExportOnly leaving={leaving} session={session} signOut={signOut} />);
  expect(screen.getByText(why)).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Export' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
  expect(signOut).toHaveBeenCalledOnce();
});

it('says that there is nothing to export for somebody who never set up a calendar', () => {
  render(<ExportOnly leaving={false} signOut={async () => {}} />);
  expect(screen.getByText(/there is nothing to export/)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Export' })).toBeNull();
});

it('asks for the key to export, without the keyring settings this sign-in can’t open', () => {
  render(<CalendarKeyScreen issuer="https://id.test" checking={false} exporting signOut={async () => {}} />);
  expect(screen.getByRole('status').textContent).toContain('to export your calendars');
  expect(screen.queryByRole('link', { name: 'Suite keyring settings' })).toBeNull();
});

it('names neither the key nor the export once the sign-in ended', () => {
  render(<CalendarKeyScreen issuer="https://id.test" checking={false} exporting ended signOut={async () => {}} />);
  expect(screen.getByRole('heading').textContent).toBe('Your session ended');
  expect(screen.getByRole('button', { name: 'Sign in again' })).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/encryption key|Emergency Kit|export/i);
});
