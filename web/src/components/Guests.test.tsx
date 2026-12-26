import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { answerWords, deliveryWords, guestParts, repeatWords } from './Guests';
import { EventDialog } from './EventDialog';
import { CalendarDataContext, apiCalendarData } from '../calendarData';
import { emptyForm, formFromEvent } from '../eventForm';
import { GuestsRefused, MailUnseen, type GuestData, type Waiting } from '../guestsData';
import { browserZone, type CalendarInfo, type EventInfo } from '../calendarApi';
import type { GuestPerson, SealedInvite } from '../calendarWasm';

vi.mock('./ZoneNotice', () => ({ ZoneNotice: () => null })); // asks its own yes or no where the clock is UTC
afterEach(cleanup);

const bob: GuestPerson = { account: 'usr_bob', email: 'bob@x.test', safetyNumber: '11111 22222', head: 'h', trust: 'changed' };
const reach = (a: string) => (a.startsWith('nobody') ? undefined : a.endsWith('@y.test') ? (a.startsWith('kim') ? 'elsewhere' as const : 'outside' as const) : 'inside' as const);
function source(extra: Partial<GuestData> = {}): GuestData {
  return { known: vi.fn(async (a: string) => reach(a)), reach, save: vi.fn(async () => []), remind: vi.fn(async () => []), discard: vi.fn(async () => {}),
    answer: vi.fn(async () => {}), deliveries: vi.fn(async () => new Map()), people: vi.fn(async () => new Map()), compared: vi.fn(async () => {}),
    waiting: () => none, watch: () => () => {}, refresh: vi.fn(async () => {}), decide: vi.fn(async () => {}), dismiss: vi.fn(async () => {}),
    setAnswer: vi.fn(async () => {}), missed: vi.fn(async () => 0), ...extra };
}
const none: readonly Waiting[] = [];
const zoneNote = browserZone() === 'UTC' ? '' : ' (time in UTC)';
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
    expect(vi.mocked(data.save).mock.calls).toEqual([[undefined, 'cal', { body: expect.objectContaining({ title: 'Lunch' }), cancel: undefined, guests: ['bob@x.test', 'cleo@x.test'], notTold: ['bob@x.test'], mail: false }]]);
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

  it('shows people outside the mail they get before anything is sent', async () => {
    const mails = [{ address: 'pat@y.test', subject: 'Invitation: Lunch', text: 'What: Lunch\r\nWhen: today', event: 'h1', was_inside: true }];
    const save = vi.fn<GuestData['save']>(async (_e, _c, change) => { if (!change.approved) throw new MailUnseen(mails); return []; });
    const { onDone } = dialog(source({ save }), { invitations: 'outside' });
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    await add('kim@y.test');
    expect(screen.getByRole('alert').textContent).toContain('uses Ky in another organization');
    await add('bob@x.test');
    await add('pat@y.test');
    expect(screen.getByText('Outside, ordinary mail. Invited when you save')).toBeTruthy();
    click('Save…');
    expect(screen.getByText('An invitation, by ordinary mail')).toBeTruthy();
    click('Look at the mail');
    const mail = await screen.findByRole('region', { name: 'Mail to pat@y.test' });
    expect(mail.textContent).toContain('Invitation: Lunch');
    expect(mail.querySelector('pre')!.textContent).toBe(mails[0].text);
    expect(within(mail).getByRole('note').textContent).toContain('went to them encrypted');
    expect(screen.getByText(/can read the whole invitation/)).toBeTruthy();
    expect(onDone).not.toHaveBeenCalled();
    click('Back'); // to the question who is told
    click('Look at the mail');
    click(await screen.findByRole('button', { name: 'Save and send' }).then(() => 'Save and send'));
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(save.mock.calls.map(([, , change]) => [change.mail, change.approved])).toEqual([[true, undefined], [true, undefined], [true, mails]]);
  });

  it('sends a mail again only after it was seen, and tells nobody outside while that is off', async () => {
    const mails = [{ address: 'pat@y.test', subject: 'Changed: Lunch', text: 'What: Lunch', event: 'h1' }];
    const remind = vi.fn<GuestData['remind']>(async (_e, _to, mailing) => { if (!mailing?.approved) throw new MailUnseen(mails); return []; });
    const guests = [{ address: 'pat@y.test', message_id: 'm1', told: 'outside' as const }];
    const deliveries = vi.fn(async () => new Map([['m1', { state: 'failed' as const, reason: 'kypost_suppressed' }]]));
    const { onDone } = dialog(source({ remind, deliveries }), { event: event(invite({ guests })), invitations: 'outside' });
    expect(await screen.findByText("Not sent: mail to this address didn't arrive before")).toBeTruthy();
    click('Send again to pat@y.test');
    await screen.findByRole('region', { name: 'Mail to pat@y.test' });
    click('Send');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(remind.mock.calls.map(([, to, mailing]) => [to, mailing])).toEqual([[['pat@y.test'], { mail: true, approved: undefined }], [['pat@y.test'], { mail: true, approved: mails }]]);
    cleanup();
    dialog(source({ remind, deliveries }), { event: event(invite({ guests })) });
    await screen.findByText(/^Not sent: /);
    deliveries.mockResolvedValueOnce(new Map([['m1', { state: 'failed' as const, reason: 'address_changed' }]]));
    cleanup();
    dialog(source({ remind, deliveries }), { event: event(invite({ guests })) });
    await screen.findByText('Not sent: your address changed after your calendar was set up');
    expect(screen.queryByRole('button', { name: /^Send/ })).toBeNull();
    deliveries.mockResolvedValueOnce(new Map([['m1', { state: 'pending' as never, reason: 'address_changed' }]]));
    cleanup();
    dialog(source({ remind, deliveries }), { event: event(invite({ guests })) });
    await screen.findByText('Waiting: your address changed after your calendar was set up');
  });

  it('takes 25 guests and says so for the next one', async () => {
    const data = source();
    dialog(data, { initialPeople: Array.from({ length: 25 }, (_, i) => `g${i}@x.test`) });
    expect(screen.getByText('25 of up to 25')).toBeTruthy();
    await add('one-more@x.test');
    expect(screen.getByRole('alert').textContent).toBe('An event can have up to 25 guests.');
    expect(data.known).not.toHaveBeenCalled();
  });

  it('offers nobody while invitations are off', async () => {
    dialog(source(), { invitations: false, initialPeople: ['bob@x.test'] });
    expect(screen.queryByLabelText(/^People/)).toBeNull();
  });

  it('invites people to every date of a repeating event', async () => {
    const data = source();
    dialog(data);
    fireEvent.change(screen.getByLabelText('Repeat'), { target: { value: 'daily' } });
    await add('bob@x.test');
    click('Save…');
    expect(screen.getByText('This is a repeating event. Everybody answers for all dates and can answer differently for single ones.')).toBeTruthy();
    click('Save and send');
    await waitFor(() => expect(vi.mocked(data.save).mock.calls[0]?.[2]).toMatchObject({ body: { repeat: { freq: 'daily' } }, guests: ['bob@x.test'] }));
  });

  it('adds guests to all events of a series only', async () => {
    const series = event(undefined, { recurring: true, recurrence_id: '20991012T090000Z', repeat: { freq: 'daily' }, start: '2099-10-14T09:00:00Z', end: '2099-10-14T10:00:00Z' });
    const data = source();
    dialog(data, { event: series });
    expect(screen.queryByLabelText(/^People/)).toBeNull();
    expect(screen.getByText(/^To add guests, choose All events/)).toBeTruthy();
    fireEvent.click(screen.getByLabelText('All events'));
    await add('bob@x.test');
    fireEvent.click(screen.getByLabelText('This event')); // forgets them: they belong to all dates
    expect(screen.getByRole('button', { name: 'Save' })).toBeTruthy();
    fireEvent.click(screen.getByLabelText('All events'));
    expect(screen.queryByText('bob@x.test')).toBeNull();
    cleanup();
    dialog(source(), { event: event(undefined, { alone: true, recurrence_id: '20991012T090000Z' }) });
    expect(screen.getByRole('button', { name: 'Save' })).toBeTruthy();
    expect(screen.queryByLabelText(/^People/)).toBeNull();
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
    expect(vi.mocked(data.save).mock.calls[0][2]).toEqual({ body: undefined, cancel: true, guests: ['bob@x.test'], notTold: [], mail: false });
    expect(deleteEvent).not.toHaveBeenCalled();
  });

  it('sends to each guest by themselves, so one who has left holds up nobody', async () => {
    const guests = [{ address: 'bob@x.test', message_id: 'm1' }, { address: 'cleo@x.test', message_id: 'm2' }, { address: 'dora@x.test', message_id: 'm3', times_only: true, delivered: true }];
    const late = { state: 'expired' as const, reason: 'expired' };
    for (const ended of [false, true]) {
      const remind = vi.fn<GuestData['remind']>(async (_e, to) => { if (to.includes('bob@x.test')) throw new GuestsRefused([{ email: 'bob@x.test', gone: true }]); return []; });
      const { onDone } = dialog(source({ remind, deliveries: vi.fn(async () => new Map([['m1', late], ['m2', late]])) }),
        { event: event(invite({ guests, ended }), ended ? { editable: false, cancelled: true } : {}) });
      click(await screen.findByRole('button', { name: 'Send again to bob@x.test' }).then((b) => b.getAttribute('aria-label')!));
      expect((await screen.findByRole('alert')).textContent).toContain('Nobody in your organization uses bob@x.test any more.');
      expect(onDone).not.toHaveBeenCalled();
      expect(screen.getByRole('button', { name: 'Send again to all' })).toBeTruthy();
      expect(!!screen.queryByRole('button', { name: 'Send details to dora@x.test' })).toBe(!ended);
      click('Send again to cleo@x.test');
      await waitFor(() => expect(onDone).toHaveBeenCalled());
      expect(remind.mock.calls.map((c) => c[1])).toEqual([['bob@x.test'], ['cleo@x.test']]);
      cleanup();
    }
  });

  it('says when nobody knows what became of a message, and that a guest removed last was never told', async () => {
    dialog(source(), { event: event(invite()) });
    expect(await screen.findByText("Delivery couldn't be confirmed")).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Send again to bob@x.test' })).toBeTruthy();
    cleanup();
    dialog(source(), { event: event(invite({ guests: [{ address: 'bob@x.test', removed: true, behind: 'removed' }] })) });
    expect(screen.getByRole('note').textContent).toContain("Never told that they're no longer invited: bob@x.test");
    expect(screen.queryByRole('button', { name: /^Send/ })).toBeNull();
  });

  it('closes the older version after the times went out, and sends nothing past an unsaved guest', async () => {
    const guests = [{ address: 'bob@x.test', message_id: 'm1', times_only: true, delivered: true }];
    const data = source({ remind: vi.fn(async () => ['bob@x.test']) });
    const { onDone } = dialog(data, { event: event(invite({ guests })) });
    await add('cleo@x.test');
    click('Send details to bob@x.test');
    expect((await screen.findByRole('alert')).textContent).toContain('Save or cancel your changes first');
    click('Remove cleo@x.test');
    click('Send details to bob@x.test');
    expect(await screen.findByText(/got the times only/)).toBeTruthy();
    expect(screen.queryByLabelText('Title')).toBeNull(); // its window shows the version before
    click('Close');
    expect(onDone).toHaveBeenCalled();
  });

  it('sends nothing while inviting is switched off, but still saves, removes and calls off', async () => {
    const data = source({ deliveries: vi.fn(async () => new Map([['m1', { state: 'expired' as const, reason: 'expired' }]])) });
    const guests = [{ address: 'bob@x.test', message_id: 'm1' }, { address: 'cleo@x.test', message_id: 'm2', delivered: true }];
    dialog(data, { event: event(invite({ guests })), invitations: false });
    expect((await screen.findByRole('note')).textContent).toContain('Inviting people is switched off');
    expect(screen.queryByRole('button', { name: /^(Add$|Send)/ })).toBeNull();
    click('Remove cleo@x.test');
    click('Save…');
    expect(screen.getByText(/can't be sent this change right now/)).toBeTruthy();
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'bob@x.test' }).disabled).toBe(true);
    click('Save and send');
    await waitFor(() => expect(vi.mocked(data.save).mock.calls[0][2]).toMatchObject({ guests: ['bob@x.test'], notTold: ['bob@x.test'] }));
    cleanup();
    dialog(source(), { event: event(invite({ guests })), invitations: false });
    click('Save…');
    expect(screen.getByRole('heading', { name: 'Save without telling 2 people?' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Save without telling anybody' })).toBeTruthy();
    click('Back');
    click('Cancel event…');
    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: 'bob@x.test' }).disabled).toBe(false);
  });

  const weekly = { recurring: true, recurrence_id: '20991026T090000Z', repeat: { freq: 'weekly' as const }, rule: 'FREQ=WEEKLY', start: '2099-10-26T09:00:00Z', end: '2099-10-26T10:00:00Z' };

  it('changes and cancels all dates of a repeating event with guests', async () => {
    const data = source();
    dialog(data, { event: event(invite(), { ...weekly, changed_dates: { '20991102T090000Z': '2099-11-03T09:00:00Z', '20991109T090000Z': '2099-11-09T09:00:00Z' } }) });
    fireEvent.click(screen.getByLabelText('All events'));
    expect(screen.getByRole('note').textContent).toContain('This changes all dates of the event');
    expect(new Date(screen.getByLabelText<HTMLInputElement>('Start').value).toISOString()).toBe('2099-10-12T09:00:00.000Z');
    click('Save…');
    click('Save and send');
    await waitFor(() => expect(vi.mocked(data.save).mock.calls[0]?.[2].body).toMatchObject({ scope: 'all', start: '2099-10-12T09:00:00.000Z', repeat: { freq: 'weekly' } }));
    expect(screen.queryByText(/back to the new time/)).toBeNull(); // the same start: single dates stay as they are
    click('Back');
    fireEvent.change(screen.getByLabelText('End'), { target: { value: '2099-10-12T12:00' } });
    fireEvent.change(screen.getByLabelText('Start'), { target: { value: '2099-10-12T11:00' } });
    click('Save…');
    expect(screen.getByText('2 dates that you changed on their own go back to the new time. Dates you cancelled before take place again.')).toBeTruthy();
    click('Back');
    click('Cancel event…');
    expect(screen.getByText('All dates of this repeating event are cancelled.')).toBeTruthy();
    expect(screen.queryByText(/back to the new time/)).toBeNull();
    click('Cancel event');
    await waitFor(() => expect(vi.mocked(data.save).mock.calls[1]?.[2]).toMatchObject({ cancel: true, date: undefined }));
  });

  it('changes and cancels one date of a repeating event with guests', async () => {
    const data = source();
    const guests = [{ address: 'bob@x.test', answer: 'ACCEPTED', message_id: 'm1', dates: [{ date: '20991026T090000Z', answer: 'DECLINED' }] }, { address: 'cleo@x.test', answer: 'TENTATIVE', message_id: 'm2' }];
    const one = event(invite({ guests }), weekly);
    dialog(data, { event: one, initial: formFromEvent(one, 'this') });
    expect(within(screen.getByRole('list', { name: 'Answers for this date' })).getAllByRole('listitem').map((g) => g.textContent)).toEqual(['bob@x.testNo', 'cleo@x.testMaybe']);
    expect(screen.queryByLabelText(/^People/)).toBeNull();
    fireEvent.change(screen.getByLabelText(/^Location/), { target: { value: 'Room 2' } });
    click('Save…');
    expect(screen.getByText(/^Only this date changes/)).toBeTruthy();
    click('Save and send');
    await waitFor(() => expect(vi.mocked(data.save).mock.calls[0]?.[2]).toMatchObject({ body: { scope: 'this', recurrence_id: '20991026T090000Z', location: 'Room 2' }, guests: ['bob@x.test', 'cleo@x.test'] }));
    click('Back');
    click('Cancel this date…');
    expect(screen.getByRole('heading', { name: 'Cancel this date and tell 2 people?' })).toBeTruthy();
    expect(screen.getByText('Only this date is cancelled. The other dates stay as they are.')).toBeTruthy();
    click('Cancel this date');
    await waitFor(() => expect(vi.mocked(data.save).mock.calls[1]?.[2]).toMatchObject({ cancel: true, date: '20991026T090000Z', guests: ['bob@x.test', 'cleo@x.test'] }));
  });

  it('answers one date of a repeating event differently', async () => {
    const answer = vi.fn<GuestData['answer']>().mockRejectedValueOnce(new Error('no'));
    const meeting = invite({ mine: false, organizer: 'ann@x.test', signed_by: 'usr_ann', answer: 'ACCEPTED', dates: [{ date: '20991026T090000Z', answer: 'DECLINED' }] });
    dialog(source({ answer }), { event: event(meeting, { ...weekly, editable: false }) });
    const pressed = (name: string) => within(screen.getByRole('group', { name })).getAllByRole('button', { pressed: true }).map((b) => b.textContent);
    expect([pressed('Your answer for all dates'), pressed('Your answer for this date')]).toEqual([['Yes'], ['No']]);
    fireEvent.click(within(screen.getByRole('group', { name: 'Your answer for this date' })).getByRole('button', { name: 'Maybe' }));
    await waitFor(() => expect(answer.mock.calls[0]?.[1]).toEqual({ answer: 'TENTATIVE', quiet: undefined, date: '20991026T090000Z' }));
  });

  it('says who answered single dates differently, only for those to come', () => {
    const on = (day: number, answer: string) => ({ date: `209911${String(day).padStart(2, '0')}`, answer });
    const g = { address: 'bob@x.test', answer: 'ACCEPTED', message_id: 'm1' };
    expect(answerWords({ ...g, dates: [{ date: '20201102', answer: 'DECLINED' }, on(2, 'DECLINED'), on(3, '')] }, { 20991103: '2099-11-05' }))
      .toBe('Yes. Nov 2, 2099: No. Nov 5, 2099: No answer yet');
    expect(answerWords({ ...g, dates: [1, 2, 3, 4, 5, 6, 7].map((d) => on(d, 'DECLINED')) })).toMatch(/Nov 5, 2099: No\. And 2 more dates$/);
  });

  it('answers once for all dates of a repeating event', async () => {
    const data = source();
    dialog(data, { event: event(invite({ mine: false, organizer: 'ann@x.test', signed_by: 'usr_ann', answer: 'NEEDS-ACTION' }), { ...weekly, editable: false }) });
    expect(screen.getByText('Repeats every week, without an end' + zoneNote)).toBeTruthy();
    fireEvent.click(within(screen.getByRole('group', { name: 'Your answer for all dates' })).getByRole('button', { name: 'Yes' }));
    await waitFor(() => expect(vi.mocked(data.answer).mock.calls[0]?.[1]).toEqual({ answer: 'ACCEPTED', quiet: undefined }));
  });

  it('copies a cancelled series from the date that is open', () => {
    const onCopy = vi.fn();
    dialog(source(), { event: event(invite({ ended: true }), { ...weekly, editable: false, cancelled: true }), onCopy });
    click('Copy as new event');
    expect(onCopy.mock.calls[0][0]).toMatchObject({ freq: 'weekly' });
    expect(new Date(onCopy.mock.calls[0][0].start).toISOString()).toBe('2099-10-26T09:00:00.000Z');
    cleanup();
    dialog(source(), { event: event(invite({ ended: true }), { ...weekly, repeat: { freq: 'custom' }, editable: false, cancelled: true }), onCopy });
    click('Copy as new event');
    expect(onCopy.mock.calls[1][0]).toMatchObject({ freq: '' });
  });

  it.each([
    [{ rule: 'FREQ=DAILY' }, 'Repeats every day, without an end'],
    [{ rule: 'FREQ=WEEKLY;BYDAY=MO,WE' }, 'Repeats every week on Mon, Wed, without an end'],
    [{ rule: 'FREQ=WEEKLY;INTERVAL=2;COUNT=3', last_end: '2099-11-09T10:00:00Z' }, 'Repeats every 2 weeks until Nov 9, 2099'],
    [{ rule: 'FREQ=MONTHLY;UNTIL=20991231', all_day: true, last_end: '2099-12-13' }, 'Repeats every month until Dec 12, 2099'],
    [{ rule: 'FREQ=MONTHLY;BYDAY=-1FR' }, 'Repeats in a pattern of its own, without an end'],
    [{ rule: 'FREQ=YEARLY;COUNT=99999' }, 'Repeats every year'],
  ] as [Partial<EventInfo>, string][])('says how an event repeats: %j', (extra, words) => {
    expect(repeatWords(event(invite(), { repeat: { freq: 'custom' }, ...extra }))).toBe(words + (extra.all_day ? '' : zoneNote));
    expect(repeatWords(event(invite(), { ...extra }))).toBe('');
  });

  it('names the zone the dates are counted in, and the day a series without a length ends', () => {
    const says = (extra: Partial<EventInfo>) => repeatWords(event(invite(), { repeat: { freq: 'custom' }, rule: 'FREQ=DAILY', ...extra })).replace('Repeats every day', '');
    expect(says({ zone: undefined })).toBe(', without an end' + zoneNote); // UTC has no zone of its own
    expect(says({ zone: 'Nowhere/Else', unknown_zone: true })).toBe(', without an end' + zoneNote);
    expect(says({ zone: undefined, floating: true })).toBe(', without an end');
    expect(says({ zone: 'Pacific/\u202eApia' })).toBe(', without an end (time in Pacific/Apia)');
    const midnight = new Date(2099, 9, 14).toISOString();
    expect(says({ rule: 'FREQ=DAILY;COUNT=2', last_end: midnight })).toBe(' until Oct 13, 2099' + zoneNote);
    expect(says({ rule: 'FREQ=DAILY;COUNT=2', last_end: midnight, series_end: '2099-10-12T09:00:00Z' })).toBe(' until Oct 14, 2099' + zoneNote);
  });

  it('never invites the user, and takes guests only into a calendar of their own', async () => {
    const data = source();
    dialog(data, { me: 'me@x.test', initialPeople: ['ME@x.test', 'bob@x.test'], calendars: [...cals, { ...cals[0], id: 'ann', name: 'Garden', shared_by: 'ann@x.test', role: 'editor' }] });
    expect(screen.queryByText('ME@x.test')).toBeNull();
    await add('Me@x.test');
    expect(screen.getByRole('alert').textContent).toContain('your own address');
    expect(data.known).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText('Calendar'), { target: { value: 'ann' } });
    expect(screen.queryByLabelText(/^People/)).toBeNull();
    expect(screen.getByRole('note').textContent).toContain('go on without bob@x.test');
    click('Remove guests');
    expect(screen.queryByRole('note')).toBeNull();
    expect(screen.getByRole('button', { name: 'Save' })).toBeTruthy();
    cleanup();
    for (const calendars of [[], [{ ...cals[0], role: 'reader' as const }]]) {
      dialog(source(), { event: event(invite({ ended: true }), { editable: false, cancelled: true }), calendars });
      expect(screen.queryByRole('button', { name: 'Remove from calendar' })).toBeNull();
      cleanup();
    }
  });

  it('sends again only what was saved', async () => {
    const data = source({ deliveries: vi.fn(async () => new Map([['m1', { state: 'expired' as const, reason: 'expired' }]])) });
    const { onDone } = dialog(data, { event: event(invite()) });
    expect((await screen.findByRole('note')).textContent).toContain('Not sent to these guests yet: bob@x.test');
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Other' } });
    click('Send again to bob@x.test');
    expect((await screen.findByRole('alert')).textContent).toContain('Save or cancel your changes first');
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'Lunch' } });
    click('Send again to bob@x.test');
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

  it('removes the event of somebody who has left without telling them', async () => {
    const answer = vi.fn<GuestData['answer']>().mockRejectedValueOnce(new GuestsRefused([{ email: 'bob@x.test', gone: true }])).mockResolvedValueOnce();
    const { onDone } = dialog(source({ answer }), { event: theirs() });
    click('Remove from calendar');
    expect(document.activeElement?.textContent).toBe('Keep it');
    click('Remove');
    click(await screen.findByRole('button', { name: 'Remove without telling them' }).then((b) => b.textContent!));
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(answer.mock.calls.map((c) => c[1])).toEqual([{ remove: true, quiet: undefined }, { remove: true, quiet: true }]);
  });

  it('offers no comparison for an address known as somebody else’s', async () => {
    const answer = vi.fn<GuestData['answer']>().mockRejectedValueOnce(new GuestsRefused([{ ...bob, taken: true as const }]));
    dialog(source({ answer }), { event: theirs() });
    click('Yes');
    expect((await screen.findByRole('alert')).textContent).toContain("You know bob@x.test as somebody else's address.");
    expect(screen.queryByText('The numbers match')).toBeNull();
  });

  it('only shows an event of somebody else’s calendar', () => {
    dialog(source(), { event: theirs(), calendars: [{ ...cals[0], shared_by: 'ann@x.test' }] });
    expect(screen.getByText(/Organized by/)).toBeTruthy();
    expect(screen.getAllByRole('button').map((b) => b.textContent)).toEqual(['Close']);
  });

  it('takes no answer to an event that holds text of others, and still removes it', async () => {
    const data = source();
    const { onDone } = dialog(data, { event: { ...theirs({ signed_by: undefined }), origin: { booked: false, room: true, ended: false } } });
    expect(screen.getByText('The server added the video link.')).toBeTruthy();
    expect(screen.queryByRole('group', { name: 'Your answer' })).toBeNull();
    expect(screen.queryByText(/Your answer goes to/)).toBeNull();
    click('Remove from calendar');
    click('Remove');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(vi.mocked(data.answer).mock.calls.map((c) => c[1])).toEqual([{ remove: true, quiet: undefined }]);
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

  const pat = 'pat@y.test';
  const mailed = (extra: Partial<Waiting>): Waiting => ({ key: 'inbox/i1', kind: 'invitation', outcome: 'new', message: { ...message, mail_from: pat }, trust: 'mail', mailFrom: pat, organizer: pat,
    current: true, answerable: true, missing: true, event: event(undefined, { title: 'Demo' }), ...extra });

  it('says of every mail from outside who sent it, and never that the organizer did', () => {
    const says = (extra: Partial<Waiting>, name = 'Demo') => {
      cleanup();
      const li = list([mailed(extra)]).item(name);
      return { text: li.getByRole('heading').closest('li')!.textContent!, buttons: li.getAllByRole('button', { hidden: true }).map((b) => b.textContent) };
    };
    const own = { kind: 'answer' as const, answer: 'ACCEPTED', guest: pat, missing: undefined };
    const cases = [
      [says({}), 'invites you, by mail', 'Not confirmed. Nobody has proven who sent this. Add it only', ['Yes', 'Maybe', 'No', 'Add without answering', 'Dismiss without answering']],
      [says({ answerable: false }), 'because nobody has proven who sent it', 'Answer in the mail itself.', ['Add without answering', 'Dismiss without answering']],
      [says({ outcome: 'update', missing: undefined }), 'sent a change of this event', 'Nobody has proven who wrote this. The mail names pat@y.test as its sender.', ['Yes', 'Maybe', 'No', 'Change it in my calendar', 'Dismiss without answering']],
      [says({ outcome: 'cancel', missing: undefined }), 'cancelled this event', 'Nobody has proven who wrote this.', ['Cross it out', 'Dismiss']],
      [says({ outcome: 'cancel', missing: undefined, date: '20991012T090000Z' }), 'cancelled only this date', 'Nobody has proven who wrote this.', ['Cross out this date', 'Dismiss']],
      [says({ outcome: 'cancel', event: event(undefined, { title: '' }) }, 'Cancelled event'), 'cancelled this event', "It isn't in your calendar", ['Dismiss']],
      [says({ outcome: 'beside', organizer: 'zoe@y.test' }), 'From pat@y.test, by mail', "Calendar can't add it", ['Dismiss without answering']],
      [says({ outcome: 'beside', missing: undefined }), 'From pat@y.test, by mail', 'Your calendar keeps the event as it is.', ['Dismiss without answering']],
      [says({ ...own, outcome: 'offered' }), 'pat@y.test answered Yes', 'Nobody has proven who sent this answer.', ['Accept as current answer', 'Dismiss']],
      [says({ ...own, outcome: 'offered', current: false }), 'pat@y.test answered Yes', 'an earlier time or place', ['Accept as current answer', 'Dismiss']],
      [says({ ...own, outcome: 'one_date' }), 'pat@y.test answered for one date. Open the mail.', '', ['Dismiss']],
      [says({ ...own, outcome: 'history' }), 'pat@y.test answered Yes', "doesn't count for your invitation", ['Dismiss']],
      [says({ ...own, outcome: 'history', event: undefined, missing: true }, 'An answer by mail'), "doesn't belong to an invitation of yours", '', ['Dismiss']],
    ] as const;
    for (const [{ text, buttons }, first, second, offered] of cases) {
      expect(text).toContain(first);
      expect(text).toContain(second);
      expect(text).not.toContain('organizer confirmed');
      expect(buttons).toEqual(offered);
    }
  });

  it('accepts an answer nobody proved, and keeps an answer that can\'t go out by mail', async () => {
    const w = mailed({ kind: 'answer', outcome: 'offered', answer: 'DECLINED', guest: pat, missing: undefined }), first = list([w]);
    fireEvent.click(first.item('Demo').getByText('Accept as current answer'));
    await waitFor(() => expect(first.data.decide).toHaveBeenCalledWith(w, {}));
    cleanup();
    const v = mailed({}), decide = vi.fn<GuestData['decide']>().mockRejectedValueOnce(new Error('Sending calendar mail is switched off.'));
    const { item } = list([v], { decide });
    fireEvent.click(item('Demo').getByText('Maybe'));
    fireEvent.click(await item('Demo').findByText('Save “Maybe” without telling them'));
    await waitFor(() => expect(decide).toHaveBeenLastCalledWith(v, { answer: 'TENTATIVE', quiet: true }));
  });

  it('sends to the mail when one from outside can\'t be opened', () => {
    list([{ key: 'inbox/i1', kind: 'closed', message: { ...message, mail_from: pat } }]);
    expect(screen.getByText(/^A calendar mail that names/).textContent).toBe("A calendar mail that names pat@y.test as its sender can't be shown here. Open the mail. Nothing in your calendar was changed.");
  });

  it('says how many calendar mails came by mail only', async () => {
    const data = source({ missed: vi.fn(async () => 2) }), { Invitations } = guestParts(data);
    render(<Invitations ready onOpen={vi.fn()} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Invitations' }));
    expect(screen.getByText(/^2 invitations or answers of the last 30 days couldn't be added here/)).toBeTruthy();
  });

  it('answers a filed invitation by mail, or says where to answer', async () => {
    const by = (answerable: boolean) => event(invite({ mine: false, organizer: pat, by_mail: true, answerable, guests: [] }), { editable: false });
    const one = source();
    dialog(one, { event: by(true) });
    expect(screen.getByRole('note').textContent).toContain('Your answer goes to them by ordinary mail');
    expect(screen.queryByText('Safety numbers')).toBeNull();
    click('Yes');
    await waitFor(() => expect(one.answer).toHaveBeenCalledWith(by(true), { answer: 'ACCEPTED', quiet: undefined }));
    cleanup();
    const other = source();
    dialog(other, { event: by(false) });
    expect(screen.getByRole('note').textContent).toContain('Answer in the mail itself. What you choose here is only for you.');
    click('No');
    await waitFor(() => expect(other.answer).toHaveBeenCalledWith(by(false), { answer: 'DECLINED', quiet: true }));
  });

  it('says who cancelled by mail, and takes the mark back with one click', async () => {
    const by = (extra: Partial<SealedInvite>, more: Partial<EventInfo> = {}) =>
      event(invite({ mine: false, organizer: pat, by_mail: true, answerable: true, guests: [], ...extra }), { editable: false, cancelled: true, ...more });
    const all = source(), whole = by({ ended: true, undo: true });
    const { onDone } = dialog(all, { event: whole });
    expect(screen.getByText('Cancelled.').parentElement!.textContent).toBe('Cancelled. This event was called off.');
    expect(screen.getByText(/^Cancelled by e-mail by/).textContent).toBe('Cancelled by e-mail by pat@y.test.');
    click('Undo');
    await waitFor(() => expect(onDone).toHaveBeenCalled());
    expect(vi.mocked(all.answer).mock.calls).toEqual([[whole, { undo: true, quiet: true }]]);
    cleanup();
    const date = '20991012T090000Z', weekly: Partial<EventInfo> = { recurring: true, repeat: { freq: 'weekly' }, rule: 'FREQ=WEEKLY', recurrence_id: date };
    const one = source(), single = by({ answer: 'ACCEPTED', undo_dates: [date] }, weekly);
    dialog(one, { event: single });
    expect(screen.getByText('Cancelled.').parentElement!.textContent).toBe('Cancelled. This date was called off.');
    expect(screen.getByRole('group', { name: 'Your answer for all dates' })).toBeTruthy();
    expect(screen.queryByRole('group', { name: 'Your answer for this date' })).toBeNull(); // nothing to come to
    click('Undo');
    await waitFor(() => expect(one.answer).toHaveBeenCalledWith(single, { undo: true, quiet: true, date }));
    cleanup();
    // Another date than the cancelled one, and an event that its organizer here called off: nothing to undo.
    for (const ev of [by({ undo_dates: ['20991019T090000Z'] }, { ...weekly, cancelled: false }), by({ ended: true, by_mail: undefined })]) {
      dialog(source(), { event: ev });
      expect(screen.queryByText(/^Cancelled by e-mail/)).toBeNull();
      expect(screen.queryByRole('button', { name: 'Undo' })).toBeNull();
      cleanup();
    }
    // In somebody else's calendar only its owner takes it back.
    dialog(source(), { event: whole, calendars: [{ ...cals[0], role: 'reader' }] });
    expect(screen.getByText(/^Cancelled by e-mail by/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Undo' })).toBeNull();
  });

  it('lets the organizer set the answer of a guest outside only', async () => {
    const data = source(), ev = event(invite({ guests: [{ address: 'bob@x.test', told: 'inside', delivered: true }, { address: pat, told: 'outside', delivered: true, answer: 'DECLINED', answer_by: 'mail' }] }));
    const { onDone } = dialog(data, { event: ev });
    expect(screen.getAllByText('Set answer')).toHaveLength(1);
    expect(screen.getByText('No, answered by mail')).toBeTruthy();
    fireEvent.click(screen.getByText('Set answer'));
    click('Yes');
    await waitFor(() => expect(data.setAnswer).toHaveBeenCalledWith(ev, pat, 'ACCEPTED'));
    expect(onDone).toHaveBeenCalled();
  });

  it('says that the organizer has left, or that somebody no longer invited answered', () => {
    const { item } = list([{ key: 'event/cal/a', kind: 'invitation', trust: 'left', organizer: 'bob@x.test', event: event(undefined, { title: 'Alone' }) },
      { key: 'inbox/i1', kind: 'closed', uninvited: true, message, event: event(undefined, { title: 'Late' }) }]);
    expect(item('Alone').getByText('Signed, but the organizer has left.')).toBeTruthy();
    expect(item('Alone').queryByText('Not confirmed.')).toBeNull();
    expect(item('Late').getByRole('paragraph').textContent).toContain("isn't invited any more answered Late");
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
  expect(deliveryWords({ address: 'a', told: 'outside' }, { state: 'with_mail', reason: '' })).toBe('Waiting');
  expect(deliveryWords({ address: 'a', told: 'outside' }, { state: 'delivered', reason: '' })).toBe('Handed to their mail provider');
  expect(deliveryWords({ address: 'a', told: 'outside' }, { state: 'failed', reason: 'kypost_uncertain' })).toContain("couldn't be confirmed");
});
