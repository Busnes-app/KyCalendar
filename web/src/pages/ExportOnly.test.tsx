import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { CalendarSession } from '../calendarSession';
import { CalendarKeyScreen } from './CalendarKeyScreen';
import { ExportOnly } from './ExportOnly';

vi.mock('../sealedCalendarData', () => ({ sealedCalendarDataFor: vi.fn() }));
afterEach(cleanup);
const session = { lifetime: new AbortController(), guard: vi.fn() } as unknown as CalendarSession;

it('says why, and offers the export and signing out', () => {
  const signOut = vi.fn(async () => {});
  render(<ExportOnly session={session} signOut={signOut} />);
  expect(screen.getByText(/is paused or due to be deleted/)).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Export' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
  expect(signOut).toHaveBeenCalledOnce();
});

it('says that there is nothing to export for somebody who never set up a calendar', () => {
  render(<ExportOnly signOut={async () => {}} />);
  expect(screen.getByText(/there is nothing to export/)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Export' })).toBeNull();
});

it('asks for the key to export, without the keyring settings this sign-in can’t open', () => {
  render(<CalendarKeyScreen issuer="https://id.test" checking={false} exporting signOut={async () => {}} />);
  expect(screen.getByRole('status').textContent).toContain('to export your calendars');
  expect(screen.queryByRole('link', { name: 'Suite keyring settings' })).toBeNull();
});
