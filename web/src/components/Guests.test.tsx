import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { answerWords, deliveryWords, guestParts } from './Guests';
import { EventDialog } from './EventDialog';
import { CalendarDataContext, apiCalendarData } from '../calendarData';
import { emptyForm, formFromEvent } from '../eventForm';
import { GuestsRefused, type GuestData, type Waiting } from '../guestsData';
import type { CalendarInfo, EventInfo } from '../calendarApi';
import type { GuestPerson, SealedInvite } from '../calendarWasm';

afterEach(cleanup);

const bob: GuestPerson = { account: 'usr_bob', email: 'bob@x.test', safetyNumber: '11111 22222', head: 'h', trust: 'changed' };
function source(extra: Partial<GuestData> = {}): GuestData {
  return { known: vi.fn(async (a: string) => !a.startsWith('nobody')), save: vi.fn(async () => []), remind: vi.fn(async () => []), discard: vi.fn(async () => {}),
    answer: vi.fn(async () => {}), deliveries: vi.fn(async () => new Map()), people: vi.fn(async () => new Map()), compared: vi.fn(async () => {}),
    waiting: () => none, watch: () => () => {}, refresh: vi.fn(async () => {}), decide: vi.fn(async () => {}), dismiss: vi.fn(async () => {}), ...extra };
}
const none: readonly Waiting[] = [];
const cals: CalendarInfo[] = [{ id: 'cal', name: 'Mine', color: '', description: '', kind: 'personal', role: 'owner', components: ['VEVENT'] }];
const invite = (extra: Partial<SealedInvite> = {}): SealedInvite => ({ organizer: 'me@x.test', mine: true, ended: false, mark: false, answer: '', guests: [{ address: 'bob@x.test', answer: 'ACCEPTED', message_id: 'm1' }], ...extra });
const event = (meeting?: SealedInvite, extra: Partial<EventInfo> = {}): EventInfo => ({ calendar_id: 'cal', uid: 'u1', etag: 'e1', title: 'Lunch', description: '', location: '',
  start: '2099-10-12T09:00:00Z', end: '2099-10-12T10:00:00Z', series_start: '2099-10-12T09:00:00Z', series_end: '2099-10-12T10:00:00Z', all_day: false, recurring: false,
  repeat: { freq: '' }, zone: 'UTC', editable: true, invite: meeting, ...extra });

function dialog(data: GuestData, props: Partial<Parameters<typeof EventDialog>[0]> = {}) {
  const onDone = vi.fn(), createEvent = vi.fn(async () => {}), deleteEvent = vi.fn(async () => {});
  const initial = props.event ? formFromEvent(props.event, 'all') : emptyForm(new Date('2099-10-07T09:00:00Z'), new Date('2099-10-07T10:00:00Z'), false, 'cal');
  render(<CalendarDataContext.Provider value={{ ...apiCalendarData, createEvent, deleteEvent, guests: guestParts(data) } as never}>
    <EventDialog calendars={cals} initial={initial} onDone={onDone} onClose={vi.fn()} invitations {...props} />
  </CalendarDataContext.Provider>);
  return { onDone, createEvent, deleteEvent };
}
const click = (name: string | RegExp) => fireEvent.click(screen.getByRole('button', { name }));
async function add(address: string) {
  fireEvent.change(screen.getByLabelText(/^People/), { target: { value: address } });
  click('Add');
  await waitFor(() => expect(screen.getByRole('button', { name: 'Add' }).getAttribute('aria-disabled')).toBe('false'));
}

describe('inviting', () => {
  it('asks who is told before anything is saved, and says who is left out', async () => {
    const data = source();
    const { onDone, createEvent } = dialog(data);
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    await add('bob@x.test');
    await add('BOB@x.test'); // the same person
    await add('nobody@x.test');
    expect(screen.getByRole('alert').textContent).toContain('your organization only');
    click('Save…'); // what was typed and not added isn't forgotten
    expect(screen.queryByRole('heading', { name: /^Tell/ })).toBeNull();
    expect(screen.getByText(/^Add “nobody@x.test” under People first/)).toBeTruthy();
    await add('cleo@x.test');
    click('Save…');
    expect(screen.getByRole('heading', { name: 'Tell 2 people?' })).toBeTruthy();
    expect(data.save).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('checkbox', { name: 'cleo@x.test' }));
    expect(screen.getByText('Not told. You will see that in the event.')).toBeTruthy();
    click('Back');
    click('Save…'); // the step starts anew: nobody is left out by accident
    fireEvent.click(screen.getByRole('checkbox', { name: 'bob@x.test' }));
    click('Save and send');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(vi.mocked(data.save).mock.calls).toEqual([[undefined, 'cal', { body: expect.objectContaining({ title: 'Lunch' }), cancel: undefined, guests: ['bob@x.test', 'cleo@x.test'], notTold: ['bob@x.test'] }]]);
    expect(createEvent).not.toHaveBeenCalled();
  });

  it('keeps what was typed when the server refuses the save after all', async () => {
    const data = source({ save: vi.fn(async () => { throw new Error("Inviting people isn't available yet. Nothing was saved."); }) });
    const { onDone } = dialog(data);
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    await add('bob@x.test');
    click('Save…');
    click('Save and send');
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain("Inviting people isn't available yet"));
    expect(onDone).not.toHaveBeenCalled();
    click('Back');
    expect((screen.getByLabelText('Title') as HTMLInputElement).value).toBe('Lunch');
    expect(screen.getByText('bob@x.test')).toBeTruthy();
  });

  it('takes 25 guests and says so for the next one', async () => {
    const data = source();
    dialog(data, { initialPeople: Array.from({ length: 25 }, (_, i) => `g${i}@x.test`) });
    expect(screen.getByText('25 of up to 25')).toBeTruthy();
    await add('one-more@x.test');
    expect(screen.getByRole('alert').textContent).toBe('An event can have up to 25 guests.');
    expect(data.known).not.toHaveBeenCalled();
  });

  it('offers nobody while invitations are off, and none for a repeating event', async () => {
    dialog(source(), { invitations: false, initialPeople: ['bob@x.test'] });
    expect(screen.queryByLabelText(/^People/)).toBeNull();
    cleanup();
    dialog(source());
    fireEvent.change(screen.getByLabelText('Repeat'), { target: { value: 'daily' } });
    expect(screen.queryByLabelText(/^People/)).toBeNull();
    expect(screen.getByText(/repeating event can't have guests/)).toBeTruthy();
  });

  it('shows the new number of somebody whose key changed, and saves after the comparison', async () => {
    const save = vi.fn<GuestData['save']>().mockRejectedValueOnce(new GuestsRefused([bob, { email: 'cleo@x.test' }])).mockResolvedValueOnce(['bob@x.test']);
    const data = source({ save });
    const { onDone } = dialog(data, { event: event(invite()) });
    click('Save…');
    click('Save and send');
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Nothing was saved and nobody was told.');
    expect(alert.textContent).toContain('11111 22222');
    expect(alert.textContent).toContain('clear who uses cleo@x.test now');
    click('The numbers match');
    await screen.findByText(/^Confirmed:/);
    expect(data.compared).toHaveBeenCalledWith(bob);
    click('Save and send');
    expect(await screen.findByText(/hasn't set up encryption yet and got the times only/)).toBeTruthy();
    expect(onDone).not.toHaveBeenCalled(); // read first
    click('Close');
    expect(onDone).toHaveBeenCalled();
  });

  it('calls an event off through the same question and never deletes it silently', async () => {
    const data = source();
    const { onDone, deleteEvent } = dialog(data, { event: event(invite()) });
    click('Cancel event…');
    expect(screen.getByRole('heading', { name: 'Cancel this event and tell 1 person?' })).toBeTruthy();
    click('Cancel event');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(vi.mocked(data.save).mock.calls[0][2]).toEqual({ body: undefined, cancel: true, guests: ['bob@x.test'], notTold: [] });
    expect(deleteEvent).not.toHaveBeenCalled();
  });

  it('sends again only what was saved', async () => {
    const data = source({ deliveries: vi.fn(async () => new Map([['m1', { state: 'expired' as const, reason: 'expired' }]])) });
    const { onDone } = dialog(data, { event: event(invite()) });
    expect((await screen.findByRole('note')).textContent).toContain('Not sent to these guests yet: bob@x.test');
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Other' } });
    click('Send again');
    expect((await screen.findByRole('alert')).textContent).toContain('Save or cancel your changes first');
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    click('Send again');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(vi.mocked(data.remind).mock.calls[0][1]).toEqual(['bob@x.test']);
  });
});

describe('being invited', () => {
  const theirs = (extra: Partial<SealedInvite> = {}) => event(invite({ mine: false, organizer: 'bob@x.test', signed_by: 'usr_bob', guests: [], ...extra }), { editable: false });

  it('answers, also without telling when nothing may go to the organizer', async () => {
    const answer = vi.fn<GuestData['answer']>().mockRejectedValueOnce(new GuestsRefused([bob])).mockResolvedValueOnce();
    const { onDone } = dialog(source({ answer }), { event: theirs({ answer: 'TENTATIVE' }) });
    expect(screen.getByRole('button', { name: 'Maybe' }).getAttribute('aria-pressed')).toBe('true');
    click('Yes');
    click(await screen.findByRole('button', { name: /without telling them/ }).then((b) => b.textContent!));
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(answer.mock.calls.map((c) => c[1])).toEqual([{ answer: 'ACCEPTED', quiet: undefined }, { answer: 'ACCEPTED', quiet: true }]);
  });

  it('only shows an event of somebody else’s calendar', () => {
    dialog(source(), { event: theirs(), calendars: [{ ...cals[0], shared_by: 'ann@x.test' }] });
    expect(screen.getByText(/Organized by/)).toBeTruthy();
    expect(screen.getAllByRole('button').map((b) => b.textContent)).toEqual(['Close']);
  });

  it('lets go of the user’s own cancelled event only when everybody was told', async () => {
    const pending = source({ deliveries: vi.fn(async () => new Map([['m1', { state: 'pending' as const, reason: '' }]])) });
    dialog(pending, { event: event(invite({ ended: true }), { editable: false, cancelled: true }) });
    await screen.findByText('You can remove it once everybody has been told.');
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove from calendar' }).disabled).toBe(true);
    cleanup();
    const data = source();
    dialog(data, { event: event(invite({ ended: true }), { editable: false, cancelled: true }) });
    await waitFor(() => expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove from calendar' }).disabled).toBe(false));
    click('Remove from calendar');
    await waitFor(() => expect(data.discard).toHaveBeenCalled());
  });

  function list(waiting: Waiting[], extra: Partial<GuestData> = {}) {
    const data = source({ waiting: () => waiting, ...extra });
    const { Invitations } = guestParts(data), onOpen = vi.fn();
    render(<Invitations ready onOpen={onOpen} />);
    click(/^Invitations/);
    return { data, onOpen, item: (name: string) => within(screen.getByRole('listitem', { name })) };
  }
  const message = { id: 'i1', method: 'REQUEST', uid: 'u1', skeleton: '', envelope_record: '' };

  it('puts the answer to an unconfirmed invitation behind the question where it goes', () => {
    const w: Waiting = { key: 'inbox/i1', kind: 'invitation', outcome: 'new', message, trust: 'unconfirmed', organizer: 'eve@x.test', event: event(undefined, { title: 'Offer' }) };
    const { data, item } = list([w]);
    expect(item('Offer').getByText('Not confirmed.')).toBeTruthy();
    expect(item('Offer').getByText('Yes').closest('details')!.open).toBe(false);
    expect(item('Offer').getByText('Yes').closest('details')!.textContent).toContain('Your answer goes to eve@x.test');
    fireEvent.click(item('Offer').getByText('Dismiss without answering'));
    expect(data.dismiss).toHaveBeenCalledWith(w);
  });

  it('takes no answer until a changed key was compared', () => {
    const { data, item } = list([{ key: 'inbox/i1', kind: 'invitation', outcome: 'new', message, trust: 'changed', from: bob, organizer: 'bob@x.test', event: event(undefined, { title: 'Moved' }) }]);
    expect(item('Moved').queryByText('Yes')).toBeNull();
    fireEvent.click(item('Moved').getByText('The numbers match'));
    expect(data.compared).toHaveBeenCalledWith(bob);
  });

  it('names the address a person was known under when they use another one', () => {
    const { item } = list([{ key: 'inbox/i1', kind: 'invitation', outcome: 'new', message, trust: 'changed', from: { ...bob, knownEmail: 'rob@x.test' }, organizer: 'bob@x.test', event: event(undefined, { title: 'Moved' }) }]);
    expect(item('Moved').getByText(/You know this person as/).textContent).toBe('You know this person as rob@x.test. They now use bob@x.test.');
    expect(item('Moved').queryByText('Yes')).toBeNull();
  });

  it('says that somebody invites again, and a No then keeps it away', async () => {
    const w: Waiting = { key: 'inbox/i1', kind: 'invitation', outcome: 'again', message, trust: 'known', from: { ...bob, trust: 'known' }, organizer: 'bob@x.test', event: event(undefined, { title: 'Twice' }) };
    const { data, item } = list([w]);
    expect(item('Twice').getByText('again')).toBeTruthy();
    fireEvent.click(item('Twice').getByText('No'));
    await waitFor(() => expect(data.decide).toHaveBeenCalledWith(w, { remove: true, quiet: undefined }));
  });
});

it('says what a guest answered and whether they know', () => {
  expect(answerWords({ address: 'a' })).toBe('No answer yet');
  expect(answerWords({ address: 'a', answer: 'ACCEPTED', answer_is_old: true })).toBe('Said Yes, before the time or place changed');
  expect(answerWords({ address: 'a', answer: 'constructor' })).toBe('No answer yet');
  expect(answerWords({ address: 'a', earlier: 'DECLINED', earlier_by: 'unconfirmed' })).toContain("can't be confirmed said No");
  expect(deliveryWords({ address: 'a', behind: 'time' }, { state: 'delivered', reason: '' })).toBe('Not told about the new time');
  expect(deliveryWords({ address: 'a' }, { state: 'failed', reason: 'unknown_recipient' })).toContain('nobody has this address');
  expect(deliveryWords({ address: 'a', times_only: true, delivered: true })).toContain('Times only');
  expect(deliveryWords({ address: 'a' }, { state: 'pending', reason: '' })).toBe('Waiting');
});
