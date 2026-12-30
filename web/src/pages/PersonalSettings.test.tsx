import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, render, screen } from '@testing-library/react';
import { WRITER_TEXT } from '../brand';
import type { CalendarSession } from '../calendarSession';
import { PersonalSettings } from './PersonalSettings';

afterEach(cleanup);

it('says beside the safety number that nobody\'s authorship of an entry is proven', () => {
  const user = { username: 'eve', role: 'user', sso_provider: 'oidc' };
  const session = { identity: { safetyNumber: '11111 22222', defaultCalendarID: '', email: '' } } as unknown as CalendarSession;
  render(<PersonalSettings section="account" user={user} onPasswordChanged={vi.fn()} hosted session={session} />);
  expect(screen.getByText('11111 22222').parentElement!.textContent).toContain(WRITER_TEXT);
  expect(WRITER_TEXT).toMatch(/can't prove who wrote an entry.*also those who may only read/);
  cleanup();
  // A self-hosted account without a key shares nothing sealed.
  render(<PersonalSettings section="account" user={user} onPasswordChanged={vi.fn()} />);
  expect(screen.queryByText(WRITER_TEXT)).toBeNull();
});
