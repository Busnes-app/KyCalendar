// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it } from 'vitest';
import { CalendarKeyScreen } from './CalendarKeyScreen';

afterEach(cleanup);

it('says who can help when there is no address yet', () => {
  render(<CalendarKeyScreen signOut={async () => {}} checking={false} unaddressed />);
  expect(screen.getByRole('heading').textContent).toBe('Your address isn’t ready yet');
  expect(screen.getByRole('status').textContent).toContain('Ask your administrator to add it, then sign in again.');
  expect(screen.getByRole('button', { name: 'Sign in again' })).toBeTruthy();
  expect(screen.queryByText(/Emergency Kit/)).toBeNull();
});

it('says what to do when the new key doesn’t open the calendar', () => {
  render(<CalendarKeyScreen signOut={async () => {}} checking={false} mismatch />);
  expect(screen.getByRole('heading').textContent).toBe('Your calendar can’t be opened here');
  expect(screen.getByRole('status').textContent).toContain('Nothing in your calendar was changed.');
  expect(screen.getByRole('status').textContent).toContain('choose Get my new key');
  expect(screen.getByRole('button', { name: 'Sign in again' })).toBeTruthy();
});
