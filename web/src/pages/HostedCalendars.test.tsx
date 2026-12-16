import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { HostedCalendars } from './HostedCalendars';
import { confirmMember, personalCalendars, type PersonalCalendar } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';

vi.mock('../calendarAccount', () => ({ personalCalendars: vi.fn(), confirmMember: vi.fn(), createCollection: vi.fn() }));
vi.mock('./PersonalItems', () => ({ PersonalItems: ({ calendar }: { calendar: PersonalCalendar }) => <p>items of {calendar.name}</p> }));
vi.mock('./ShareCalendar', () => ({ ShareCalendar: () => null }));
vi.mock('../components/LegalFooter', () => ({ LegalFooter: () => null }));
afterEach(() => { cleanup(); vi.resetAllMocks(); });

const snapshot = { ID: '', Chain: [], WrapRecord: '', WrappedSeed: '', Metadata: '', Grants: [], Contacts: {} };
const closedA: PersonalCalendar = { id: 'a', name: 'Closed', components: ['VEVENT'], readOnly: true, unreadable: true, snapshot,
  changedMembers: [{ account: 'usr_bob', email: 'bob@example.test', safetyNumber: '1 2', head: 'ab12' }] };
const openA: PersonalCalendar = { id: 'a', name: 'Team', components: ['VEVENT'], readOnly: false, snapshot };
const b: PersonalCalendar = { id: 'b', name: 'Mine', components: ['VEVENT'], readOnly: false, snapshot };
const session = { lifetime: new AbortController(), guard: vi.fn(async () => {}), identity: { safetyNumber: '', defaultCalendarID: 'b' } } as unknown as CalendarSession;

it('a confirmation that finishes later keeps whatever calendar the owner moved to, and the refreshed list opens the confirmed one', async () => {
  vi.mocked(personalCalendars).mockResolvedValueOnce([closedA, b]).mockResolvedValueOnce([openA, b]);
  let finish!: () => void;
  vi.mocked(confirmMember).mockReturnValue(new Promise<void>(resolve => { finish = resolve; }));
  render(<HostedCalendars session={session} signOut={async () => {}} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Closed' }));
  fireEvent.click(screen.getByRole('button', { name: /confirm their new key/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Mine' }));
  expect(screen.getByText('items of Mine')).toBeTruthy();
  finish();
  await waitFor(() => expect(screen.getByRole('button', { name: 'Team' })).toBeTruthy());
  expect(screen.getByText('items of Mine')).toBeTruthy(); // still on B
  fireEvent.click(screen.getByRole('button', { name: 'Team' }));
  expect(screen.getByText('items of Team')).toBeTruthy(); // A, refreshed, opens
  expect(screen.queryByRole('button', { name: /confirm their new key/ })).toBeNull();
  expect(confirmMember).toHaveBeenCalledWith(session, 'usr_bob', 'ab12');
});
