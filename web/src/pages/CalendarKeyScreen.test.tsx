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
