import { useEffect, useId, useRef, useState, useSyncExternalStore, type ReactNode } from 'react';
import { Mail } from 'lucide-react';
import { browserZone, shownText, type Answer, type EventBody, type EventInfo } from '../calendarApi';
import type { GuestPerson, SealedGuest } from '../calendarWasm';
import { GuestsRefused, MAX_GUESTS, invited, type Delivery, type GuestData, type Waiting } from '../guestsData';
import { WEEKDAYS, addDays, parseLocal } from '../eventForm';
import { timeRange } from '../timeRange';
import { Modal } from './ui';

/** The parts of the calendar that deal with guests of a sealed event, for CalendarPage and EventDialog. */

const ANSWERS: [Answer, string][] = [['ACCEPTED', 'Yes'], ['TENTATIVE', 'Maybe'], ['DECLINED', 'No']];
const saying = (answer?: string) => ANSWERS.find(([a]) => a === answer)?.[1];
const same = (a: string, b: string) => a.toLowerCase() === b.toLowerCase();
const words = (e: unknown, fallback: string) => (e instanceof Error && e.message ? e.message : fallback);
const people = (n: number) => (n === 1 ? '1 person' : `${n} people`);

function when(ev: EventInfo) {
  if (!ev.all_day) return timeRange(ev);
  const day = (s: string, back = 0) => {
    const [y, m, d] = s.split('-').map(Number);
    return new Date(y, m - 1, d - back).toLocaleDateString([], { dateStyle: 'medium' });
  };
  const [first, last] = [day(ev.start), day(ev.end, 1)];
  return first === last ? first : `${first} – ${last}`;
}

const UNITS: Record<string, string> = { DAILY: 'day', WEEKLY: 'week', MONTHLY: 'month', YEARLY: 'year' };

/** How an event with guests repeats, for somebody who answers for all dates at once; '' for one that doesn't. */
export function repeatWords(ev: EventInfo): string {
  if (!ev.repeat.freq) return '';
  const rule = new Map((ev.rule ?? '').toUpperCase().split(';').map((part) => part.split('=') as [string, string]));
  const [unit, every] = [UNITS[rule.get('FREQ') ?? ''], rule.get('INTERVAL') ?? '1'];
  const days = (rule.get('BYDAY') ?? '').split(',').filter(Boolean);
  const plain = unit && [...rule.keys()].every((k) => ['FREQ', 'INTERVAL', 'BYDAY', 'COUNT', 'UNTIL', 'WKST'].includes(k))
    && (days.length === 0 || (unit === 'week' && days.every((d) => WEEKDAYS.includes(d))));
  const day = (d: string) => new Date(2024, 0, 1 + WEEKDAYS.indexOf(d)).toLocaleDateString([], { weekday: 'short' }); // a Monday
  let last = '';
  if (ev.last_end) {
    // The end isn't part of it any more: an all-day one is the day after.
    const end = ev.all_day ? addDays(parseLocal(ev.last_end), -1) : new Date(Date.parse(ev.last_end) - (ev.series_start === ev.series_end ? 0 : 1));
    last = ` until ${end.toLocaleDateString([], { dateStyle: 'medium' })}`;
  } else if (!rule.has('COUNT') && !rule.has('UNTIL')) last = ', without an end';
  // A time without a zone is the reader's own; one in UTC, or in a zone nobody knows, is counted in UTC.
  const zone = ev.all_day || ev.floating ? '' : ev.unknown_zone || !ev.zone ? 'UTC' : shownText(ev.zone);
  return (plain ? `Repeats every ${every === '1' ? unit : `${every} ${unit}s`}${days.length > 0 ? ' on ' + days.map(day).join(', ') : ''}` : 'Repeats in a pattern of its own') + last + (zone && zone !== browserZone() ? ` (time in ${zone})` : '');
}

/** What a guest answered, and what they said before that no longer counts. */
export function answerWords(g: SealedGuest): string {
  if (g.removed) return 'Removed';
  const said = saying(g.answer), before = saying(g.earlier);
  const now = !said ? 'No answer yet' : g.answer_is_old ? `Said ${said}, before the time or place changed` : said;
  if (!before) return now;
  return now + (g.earlier_by === 'unconfirmed' ? `. An answer that can't be confirmed said ${before}` : `. Said ${before} before`);
}

const unsent = (d?: Delivery) => d?.state === 'failed' || d?.state === 'expired' || d?.state === 'unknown';

/** Whether a guest doesn't have the event as it is now, and nothing is on its way to them. */
export const behind = (g: SealedGuest, d?: Delivery) => unsent(d) || !!g.behind;

export function deliveryWords(g: SealedGuest, d?: Delivery): string {
  if (d?.state === 'expired') return "Not sent: it couldn't be delivered within a day";
  if (d?.state === 'failed') return d.reason === 'unknown_recipient' ? 'Not sent: nobody has this address any more' : 'Not sent';
  if (d?.state === 'unknown' && !g.behind) return "Delivery couldn't be confirmed";
  switch (g.behind) {
    case 'never': return 'Not told';
    case 'removed': return "Not told that they're no longer invited";
    case 'time': return 'Not told about the new time';
    case 'text': return 'Not told about the last change';
  }
  if (d?.state === 'pending') return 'Waiting';
  if (g.times_only) return "Times only: they haven't set up encryption yet";
  return g.delivered || d?.state === 'delivered' ? 'Delivered to Calendar' : '';
}

/** A guest row: who, what they said, whether they know. */
function Guest({ guest, delivery, children }: { guest: SealedGuest; delivery?: Delivery; children?: ReactNode }) {
  const told = deliveryWords(guest, delivery);
  return (
    <li className="kc-guest">
      <span className="kc-guest-who"><bdi>{shownText(guest.address)}</bdi></span>
      <span className="kc-hint">{answerWords(guest)}</span>
      {told && <span className="kc-hint" data-late={behind(guest, delivery) || undefined}>{told}</span>}
      {children && <span className="kc-guest-act">{children}</span>}
    </li>
  );
}

/** Two people compare this number; then this browser knows who signs for that address. */
function Compare({ data, person, onCompared }: { data: GuestData; person: GuestPerson; onCompared: () => unknown }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const who = <bdi>{shownText(person.email)}</bdi>;
  if (person.taken) {
    return <p><strong>You know {who} as somebody else's address.</strong> Nothing goes to it until it's clear whose it is. Ask them which address is theirs.</p>;
  }
  async function confirm() {
    if (busy) return;
    setBusy(true);
    setError('');
    try {
      await data.compared(person);
      await onCompared();
    } catch (e) {
      setError(words(e, 'The confirmation failed.'));
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className="kc-compare">
      <p>{person.knownEmail ? <><strong>You know this person as <bdi>{shownText(person.knownEmail)}</bdi>. They now use {who}.</strong> Their safety number:</>
        : person.trust === 'changed' ? <><strong>The security key of {who} has changed.</strong> Their new safety number:</> : <>Safety number of {who}:</>}</p>
      <p className="safety-number">{person.safetyNumber}</p>
      <p className="kc-hint">
        Compare it with the number in their Calendar settings, in person or by phone.
        {person.knownEmail ? ' Ask whether this is their new address.' : person.trust === 'changed' && ' Ask whether they reset their account.'} Confirm only if it matches.
      </p>
      <button type="button" className="btn-secondary btn-sm" aria-disabled={busy} onClick={() => void confirm()}>The numbers match</button>
      {error && <p role="alert">{error}</p>}
    </div>
  );
}

/** Who can't be sent to as they are now, with what the user can do about it. */
function Refused({ data, refused, onCompared }: { data: GuestData; refused: GuestsRefused; onCompared: () => unknown }) {
  const [done, setDone] = useState<string[]>([]);
  return (
    <div role="alert" className="stack">
      <p>{refused.message}</p>
      {refused.people.map((p) => p.account === undefined
        ? <p key={p.email}>{p.gone ? <>Nobody in your organization uses <bdi>{shownText(p.email)}</bdi> any more.</>
          : <>It isn't clear who uses <bdi>{shownText(p.email)}</bdi> now, so nothing goes to that address.</>}</p>
        : done.includes(p.account) ? <p key={p.account}>Confirmed: <bdi>{shownText(p.email)}</bdi></p>
          : <Compare key={p.account} data={data} person={p} onCompared={async () => { setDone((d) => [...d, p.account]); await onCompared(); }} />)}
    </div>
  );
}

const TRUST = {
  new: 'Not confirmed yet', known: 'Not confirmed yet', verified: 'Confirmed', changed: 'Their security key or address has changed',
} as const;

/** The people of an event and their safety numbers, read when the user opens it. */
function Identities({ data, event }: { data: GuestData; event: EventInfo }) {
  const [found, setFound] = useState<Map<string, GuestPerson>>();
  const [error, setError] = useState('');
  const load = async () => {
    setError('');
    try {
      setFound(await data.people(event));
    } catch (e) {
      setError(words(e, 'The safety numbers could not be read. Try again.'));
    }
  };
  const invite = event.invite!;
  const about = invite.mine ? invited(invite) : [invite.organizer];
  if (about.length === 0) return null;
  return (
    <details className="kc-identities" onToggle={(e) => { if (e.currentTarget.open && !found) void load(); }}>
      <summary>Safety numbers</summary>
      {error && <p role="alert">{error}</p>}
      {!found && !error && <p role="status">Loading…</p>}
      {found && about.map((address) => {
        const person = found.get(address.toLowerCase());
        if (!person) return <p key={address}><bdi>{shownText(address)}</bdi>: no encryption identity yet.</p>;
        return (
          <div key={address}>
            <p><bdi>{shownText(address)}</bdi>: <strong>{person.taken ? 'Not clear whose address this is' : TRUST[person.trust]}</strong></p>
            {person.trust !== 'verified' && <Compare data={data} person={person} onCompared={load} />}
          </div>
        );
      })}
    </details>
  );
}

/** What became of the messages about the user's own event, while it is open. */
function useDeliveries(data: GuestData, event?: EventInfo) {
  const [deliveries, setDeliveries] = useState<Map<string, Delivery>>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    if (!event?.invite?.mine) return;
    let live = true;
    data.deliveries(event).then((d) => { if (live) setDeliveries(d); }, () => { if (live) setFailed(true); });
    return () => { live = false; };
  }, [data, event]);
  // Asked about every message that hasn't arrived for sure: one without an answer is one nobody knows about.
  const of = (g: SealedGuest): Delivery | undefined => (!g.message_id || !deliveries ? undefined
    : deliveries.get(g.message_id) ?? (g.delivered ? undefined : { state: 'unknown', reason: '' }));
  return { of, known: deliveries !== undefined, failed };
}

/** Runs one action at a time and says what went wrong. Busy buttons keep the focus. */
function useAct() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<{ text?: string; refused?: GuestsRefused }>({});
  async function act(work: () => Promise<unknown>, fallback: string) {
    if (busy) return;
    setBusy(true);
    setError({});
    try {
      await work();
    } catch (e) {
      setError(e instanceof GuestsRefused ? { refused: e } : { text: words(e, fallback) });
    } finally {
      setBusy(false);
    }
  }
  return { busy, error, act, clear: () => setError({}) };
}

function Trouble({ data, act, onCompared }: { data: GuestData; act: ReturnType<typeof useAct>; onCompared?: () => unknown }) {
  if (act.error.refused) return <div ref={reveal}><Refused data={data} refused={act.error.refused} onCompared={onCompared ?? (() => undefined)} /></div>;
  return act.error.text ? <p role="alert" ref={reveal}>{act.error.text}</p> : null;
}
/** The button that failed may be far up in a list of guests. */
const reveal = (el: HTMLElement | null) => el?.scrollIntoView?.({ block: 'center' });

/** Said after somebody without encryption got the times only. */
const timesOnly = (addresses: string[]) =>
  `${addresses.map(shownText).join(', ')} ${addresses.length === 1 ? "hasn't" : "haven't"} set up encryption yet and got the times only. Send the details once they have.`;

/** Said in place of the event, which is saved in a newer version than the window shows. */
export function Sent({ note, onDone }: { note: string; onDone: () => void }) {
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus(), []);
  return (
    <div>
      <h3 ref={heading} tabIndex={-1} className="kc-label">Saved and sent</h3>
      <p>{note}</p>
      <div className="modal-actions"><button type="button" onClick={onDone}>Close</button></div>
    </div>
  );
}

interface Sending { data: GuestData; event?: EventInfo; invitations: boolean; dirty: boolean; onSent: (note: string) => void; onDone: () => void }

/** Who is behind with the user's own event, and what sends it to them again: each guest by themselves, so
 * one who can't be reached holds up nobody else. */
function useSending({ data, event, invitations, dirty, onSent, onDone }: Sending) {
  const act = useAct();
  const deliveries = useDeliveries(data, event);
  const invite = event?.invite;
  const guests = invite?.mine ? invite.guests : [];
  // Without guests there is nothing that could be sent: whoever was removed last is only named.
  const left = guests.some((g) => !g.removed);
  const late = guests.filter((g) => behind(g, deliveries.of(g)));
  // A cancellation goes out whether or not inviting is switched on.
  const can = (g: SealedGuest) => left && (invitations || !!g.removed || !!invite?.ended);
  const again = late.filter(can);
  const brief = guests.filter((g) => g.times_only && !g.removed && !invite?.ended && !late.includes(g) && can(g));
  const send = (to: SealedGuest[]) => void act.act(async () => {
    if (dirty) throw new Error('Save or cancel your changes first. This sends the event as it was saved last.');
    const still = await data.remind(event!, to.map((g) => g.address));
    if (still.length > 0) onSent(timesOnly(still));
    else onDone();
  }, 'Calendar could not send this again.');
  const button = (label: string, to: SealedGuest[], who?: string) => (
    <button type="button" className="btn-secondary btn-sm" aria-label={who && `${label} to ${who}`} aria-disabled={act.busy} onClick={() => send(to)}>{label}</button>
  );
  const row = (g: SealedGuest) => {
    const label = again.includes(g) ? 'Send again' : brief.includes(g) ? 'Send details' : undefined;
    return label && button(label, [g], shownText(g.address));
  };
  const summary = !invite ? null : (
    <>
      {late.length > 0 && (left ? (
        <div className="kc-late" role="note">
          <p><strong>Saved. Not sent to these guests yet:</strong> {late.map((g) => shownText(g.address)).join(', ')}</p>
          {again.length > 1 && button('Send again to all', again)}
          {again.length < late.length && <p className="kc-hint">Inviting people is switched off, so the event can't be sent to them right now.</p>}
        </div>
      ) : <p className="kc-late" role="note"><strong>Never told that they're no longer invited:</strong> {late.map((g) => shownText(g.address)).join(', ')}. Calendar can't tell them any more. Let them know yourself.</p>)}
      {brief.length > 1 && <p>{button('Send details to all', brief)}</p>}
      {deliveries.failed && <p className="kc-hint" role="status">Calendar can't tell right now who got the last message.</p>}
      <Trouble data={data} act={act} />
    </>
  );
  return { deliveries, row, summary };
}

export function guestParts(data: GuestData) {
  /** The guests of the user's own event while it is edited. The form holds what is typed and not added yet. */
  function People({ guests, onChange, address, onAddress: setAddress, me, ...about }: { guests: string[]; onChange: (guests: string[]) => void; address: string; onAddress: (typed: string) => void; me: string } & Omit<Sending, 'data'>) {
    const { event, invitations } = about;
    const id = useId();
    const [busy, setBusy] = useState(false);
    const [error, setError] = useState('');
    const { deliveries, row, summary } = useSending({ data, ...about });
    const stored = event?.invite?.guests ?? [];
    async function add() {
      const email = address.trim().replace(/^mailto:/i, '');
      if (busy) return;
      setError('');
      if (!/^[^\s@,;<>"]+@[^\s@,;<>"]+$/.test(email)) return setError('Enter an email address like name@example.com');
      if (same(email, me)) return setError('This is your own address. You organize the event, so you are in it already.');
      if (guests.some((g) => same(g, email))) return setAddress('');
      if (guests.length >= MAX_GUESTS) return setError(`An event can have up to ${MAX_GUESTS} guests.`);
      setBusy(true);
      try {
        if (!(await data.known(email))) return setError(`${shownText(email)} isn't available yet. For now you can invite people in your organization only.`);
        onChange([...guests, email]);
        setAddress('');
      } catch (e) {
        setError(words(e, 'Calendar could not look up that address. Try again.'));
      } finally {
        setBusy(false);
      }
    }
    return (
      <div className="kc-guests">
        <label htmlFor={invitations ? id : undefined}>People <span className="field-optional">{guests.length} of up to {MAX_GUESTS}</span></label>
        {(guests.length > 0 || stored.some((g) => g.removed)) && (
          <ul className="kc-people" aria-label="Guests">
            {guests.map((g) => {
              const was = stored.find((s) => same(s.address, g) && !s.removed);
              const remove = <button type="button" className="btn-ghost btn-danger btn-sm" aria-label={`Remove ${shownText(g)}`} onClick={() => onChange(guests.filter((x) => x !== g))}>Remove</button>;
              return was ? <Guest key={g} guest={was} delivery={deliveries.of(was)}>{row(was)}{remove}</Guest> : (
                <li key={g} className="kc-guest"><span className="kc-guest-who"><bdi>{shownText(g)}</bdi></span><span className="kc-hint">Same organization, invited when you save</span><span className="kc-guest-act">{remove}</span></li>
              );
            })}
            {stored.filter((s) => s.removed && !guests.some((g) => same(g, s.address))).map((s) => <Guest key={'was ' + s.address} guest={s} delivery={deliveries.of(s)}>{row(s)}</Guest>)}
          </ul>
        )}
        {invitations && <div className="kc-invite">
          <input id={id} type="text" inputMode="email" autoComplete="off" placeholder="name@example.com" maxLength={320} value={address}
            aria-describedby={error ? id + '-error' : undefined} aria-invalid={!!error || undefined}
            onChange={(e) => { setAddress(e.target.value); setError(''); }} onKeyDown={(e) => { if (e.key === 'Enter') { e.preventDefault(); void add(); } }} />
          <button type="button" className="btn-secondary" aria-disabled={busy} onClick={() => void add()}>{busy ? 'Checking…' : 'Add'}</button>
        </div>}
        {error && <p id={id + '-error'} role="alert">{error}</p>}
        {summary}
        {event?.invite && <Identities data={data} event={event} />}
      </div>
    );
  }

  /** The step between Save and sending: who is told what. Everybody, unless the user leaves somebody out. */
  function Tell({ event, calendarID, guests, body, cancel, invitations, onBack, onDone, onSent }: {
    invitations: boolean; onSent: (note: string) => void; event?: EventInfo; calendarID: string; guests: string[]; body?: EventBody; cancel?: true; onBack: () => void; onDone: () => void;
  }) {
    const before = invited(event?.invite);
    const about = [...guests, ...before.filter((b) => !guests.some((g) => same(g, b)))];
    // While inviting is switched off, only what takes an event away is sent.
    const held = (a: string) => !invitations && !cancel && guests.some((g) => same(g, a));
    const [skip, setSkip] = useState<string[]>(() => about.filter(held));
    const act = useAct();
    const heading = useRef<HTMLHeadingElement>(null);
    useEffect(() => heading.current?.focus(), []);
    const told = about.filter((a) => !skip.includes(a));
    const what = (a: string) => {
      if (cancel) return 'That it is cancelled';
      if (!guests.some((g) => same(g, a))) return "That they're no longer invited";
      return before.some((b) => same(b, a)) ? 'The event as it is now' : 'An invitation';
    };
    const send = () => act.act(async () => {
      const brief = await data.save(event, calendarID, { body, cancel, guests, notTold: about.filter((a) => skip.includes(a)) });
      if (brief.length > 0) onSent(timesOnly(brief));
      else onDone();
    }, 'Could not save the event');
    return (
      <div>
        <h3 ref={heading} tabIndex={-1} className="kc-label">{about.every(held) ? 'Save without telling' : cancel ? 'Cancel this event and tell' : 'Tell'} {people(about.length)}?</h3>
        {(cancel ? event?.repeat.freq : body?.repeat.freq) && <p>{cancel ? 'All dates of this repeating event are cancelled.' : 'This is a repeating event. Everybody answers once, for all dates.'}</p>}
        <p className="kc-hint">{cancel ? 'It stays in the calendar, crossed out. A cancelled event can’t be switched back on.'
          : about.some(held) ? "Inviting people is switched off, so your guests can't be sent this change right now. You will see in the event who wasn't told." : 'They get it in their Calendar; no mail is sent. Title, place and notes are encrypted. The server reads who is invited, when it is and what each person answers.'}</p>
        <ul className="kc-people" aria-label="Who is told">
          {about.map((a) => (
            <li key={a} className="kc-guest">
              <label className="kc-check kc-guest-who"><input type="checkbox" checked={!skip.includes(a)} disabled={held(a)} onChange={(e) => setSkip(e.target.checked ? skip.filter((s) => s !== a) : [...skip, a])} /> <bdi>{shownText(a)}</bdi></label>
              <span className="kc-hint">{skip.includes(a) ? 'Not told. You will see that in the event.' : what(a)}</span>
            </li>
          ))}
        </ul>
        <Trouble data={data} act={act} />
        <div className="modal-actions">
          <button type="button" className="btn-secondary" onClick={() => { if (!act.busy) onBack(); }}>Back</button>
          <button type="button" className={cancel ? 'btn-danger' : undefined} aria-disabled={act.busy} onClick={() => void send()}>
            {cancel ? 'Cancel event' : told.length === 0 ? 'Save without telling anybody' : 'Save and send'}
          </button>
        </div>
      </div>
    );
  }

  /** Somebody else's event, or the user's own once it is cancelled: what can still be done with it. In a
   * calendar of somebody else (`own` false) nothing: only its owner answers and tells. */
  function Details({ event, own, onCopy, ...rest }: { event: EventInfo; own: boolean; onCopy?: () => void } & Pick<Sending, 'invitations' | 'onSent' | 'onDone'>) {
    const { onDone } = rest;
    const invite = event.invite!;
    // An answer saves the event as the user's own, so one with text of others takes none.
    const answers = own && !invite.ended && !event.origin;
    const repeats = repeatWords(event);
    const act = useAct();
    const { deliveries, row, summary } = useSending({ data, event: own ? event : undefined, dirty: false, ...rest });
    const [last, setLast] = useState<Answer | 'remove'>();
    const answer = (value: Answer | 'remove', quiet?: true) => act.act(async () => {
      setLast(value);
      await data.answer(event, value === 'remove' ? { remove: true, quiet } : { answer: value, quiet });
      onDone();
    }, value === 'remove' ? 'Could not remove the event' : 'Could not send your answer');
    const [asking, setAsking] = useState(false);
    if (own && invite.mine) {
      const waiting = invite.guests.some((g) => deliveries.of(g)?.state === 'pending');
      return (
        <>
          {repeats && <p>{repeats}</p>}
          <ul className="kc-people" aria-label="Guests">{invite.guests.map((g) => <Guest key={g.address} guest={g} delivery={deliveries.of(g)}>{row(g)}</Guest>)}</ul>
          {summary}
          <Trouble data={data} act={act} />
          <div className="kc-actions">
            {onCopy && <button type="button" className="btn-secondary" onClick={onCopy}>Copy as new event</button>}
            {invite.ended && <button type="button" className="btn-danger" disabled={waiting || !deliveries.known} aria-describedby={waiting ? 'kc-remove-later' : undefined}
              onClick={() => void act.act(async () => { await data.discard(event); onDone(); }, 'Could not remove the event')}>Remove from calendar</button>}
          </div>
          {invite.ended && waiting && <p id="kc-remove-later" className="kc-hint">You can remove it once everybody has been told.</p>}
        </>
      );
    }
    return (
      <>
        {repeats && <p>{repeats}</p>}
        <p>Organized by <bdi>{shownText(invite.organizer)}</bdi></p>
        {!invite.signed_by && <p role="note"><strong>Not confirmed.</strong> We can't tell who sent this.{answers && ' Your answer goes to the address above. Answer only if you expected this.'}</p>}
        {invite.guests.length > 0 && <ul className="kc-people" aria-label="Guests">{invite.guests.map((g) => <li key={g.address}><span><bdi>{shownText(g.address)}</bdi></span></li>)}</ul>}
        {answers && (
          <div className="kc-actions" role="group" aria-label={repeats ? 'Your answer for all dates' : 'Your answer'}>
            {repeats && <span className="kc-hint">For all dates:</span>}
            {ANSWERS.map(([value, label]) => <button key={value} type="button" className="btn-secondary kc-answer" aria-pressed={invite.answer === value} aria-disabled={act.busy} onClick={() => void answer(value)}>{label}</button>)}
          </div>
        )}
        <Trouble data={data} act={act} />
        {act.error.refused && last && <p><button type="button" className="btn-secondary btn-sm" onClick={() => void answer(last, true)}>{last === 'remove' ? 'Remove without telling them' : `Save “${saying(last)}” without telling them`}</button></p>}
        {own && <Identities data={data} event={event} />}
        {!own ? null : asking ? (
          <div role="group" aria-label="Remove this event" className="kc-late">
            <p>{invite.ended ? 'Remove this cancelled event from your calendar?' : <>{repeats ? 'Remove all dates of this event?' : 'Remove this event?'} <bdi>{shownText(invite.organizer)}</bdi> is told that you're not coming.</>}</p>
            <div className="kc-actions">
              <button type="button" className="btn-secondary btn-sm" autoFocus onClick={() => setAsking(false)}>Keep it</button>
              <button type="button" className="btn-danger btn-sm" aria-disabled={act.busy} onClick={() => void answer('remove')}>Remove</button>
            </div>
          </div>
        ) : <p><button type="button" className="btn-ghost btn-danger btn-sm" onClick={() => setAsking(true)}>Remove from calendar</button></p>}
      </>
    );
  }

  /** One message, or one unanswered event. */
  function Item({ w, onOpen }: { w: Waiting; onOpen: (event: EventInfo) => void }) {
    const act = useAct();
    const [last, setLast] = useState<Answer>();
    const title = shownText(w.event?.title ?? '') || (w.timesOnly ? 'Event without details' : '(no title)');
    const from = <bdi>{w.organizer || w.guest}</bdi>;
    const repeats = w.event && repeatWords(w.event);
    const give = (value: Answer, quiet?: true) => act.act(async () => {
      setLast(value);
      // An event that ended and that the user doesn't want back stays away.
      const reply = w.outcome === 'again' && value === 'DECLINED' ? { remove: true as const, quiet } : { answer: value, quiet };
      await (w.message ? data.decide(w, reply) : data.answer(w.event!, reply));
    }, 'Could not send your answer');
    const file = (label: string) => <button type="button" className="btn-secondary btn-sm" aria-disabled={act.busy} onClick={() => void act.act(() => data.decide(w, {}), 'Could not save this')}>{label}</button>;
    const dismiss = w.message && <button type="button" className="btn-ghost btn-sm" aria-disabled={act.busy} onClick={() => void act.act(() => data.dismiss(w), 'Could not dismiss this')}>{w.kind === 'invitation' && w.outcome !== 'cancel' ? 'Dismiss without answering' : 'Dismiss'}</button>;
    const buttons = (
      <div className="kc-actions" role="group" aria-label={`Your answer to ${title}`}>
        {repeats && <span className="kc-hint">For all dates:</span>}
        {ANSWERS.map(([value, label]) => <button key={value} type="button" className="btn-secondary kc-answer" aria-disabled={act.busy} onClick={() => void give(value)}>{label}</button>)}
        {!w.message && <button type="button" className="btn-ghost btn-sm" onClick={() => onOpen(w.event!)}>Open</button>}
      </div>
    );
    const changed = w.trust === 'changed' && w.from;
    const asks = w.kind === 'invitation' && w.outcome !== 'cancel' && w.outcome !== 'beside' && !changed;
    return (
      <li className="kc-waiting" aria-label={title}>
        {w.uninvited ? <p>Somebody who isn't invited any more answered <strong>{title}</strong>. Nothing in your calendar was changed.</p> : w.later ? <p>A message about an event can't be checked right now. Calendar tries again by itself.</p> : w.kind === 'closed' ? <p>A message about an event can't be opened in this browser. Nothing in your calendar was changed.</p> : (
          <>
            <h3 className="kc-label">{title}</h3>
            {w.event && w.kind === 'invitation' && <p>{when(w.event)}</p>}
            {repeats && w.kind === 'invitation' && <p>{repeats}</p>}
            {w.event?.location && w.kind === 'invitation' && <p>{shownText(w.event.location)}</p>}
            {w.kind === 'answer' ? <p>{from} answered <strong>{saying(w.answer) ?? 'something else'}</strong></p>
              : w.outcome === 'cancel' ? <p>{from} cancelled this event</p>
                : w.outcome === 'again' ? <p>{from} invites you <strong>again</strong></p> : <p>From {from}</p>}
            {w.timesOnly && <p className="kc-hint">Only the times came. Ask the organizer to send the details.</p>}
          </>
        )}
        {w.trust === 'unconfirmed' && <p role="note"><strong>Not confirmed.</strong> We can't tell who sent this.</p>}
        {w.trust === 'left' && <p role="note"><strong>Signed, but the organizer has left.</strong> Nobody in your organization has this address any more, so no answer can reach them.</p>}
        {w.trust === 'verified' && <p className="kc-hint">Confirmed</p>}
        {(w.trust === 'new' || w.trust === 'known') && w.from && (
          <details>
            <summary><strong>Not confirmed yet.</strong> Compare the safety number</summary>
            <Compare data={data} person={w.from} onCompared={data.refresh} />
          </details>
        )}
        {changed && <Compare data={data} person={changed} onCompared={data.refresh} />}
        {w.outcome === 'beside' && !changed && <p className="kc-hint">Your calendar keeps the event as {from} confirmed it.</p>}
        {asks && (w.trust === 'unconfirmed' ? (
          <details>
            <summary>Answer anyway</summary>
            <p>Your answer goes to {from}. Answer only if you expected this.</p>
            {buttons}
          </details>
        ) : buttons)}
        <Trouble data={data} act={act} />
        {act.error.refused && last && <p><button type="button" className="btn-secondary btn-sm" onClick={() => void give(last, true)}>Save “{saying(last)}” without telling them</button></p>}
        <div className="kc-actions">
          {!changed && w.kind === 'answer' && file('Keep with the event')}
          {!changed && w.outcome === 'cancel' && file('Cross it out')}
          {dismiss}
        </div>
      </li>
    );
  }

  /** What waits for the user's answer: a button with the count, and the list behind it. */
  function Invitations({ ready, onOpen }: { ready: boolean; onOpen: (event: EventInfo) => void }) {
    const waiting = useSyncExternalStore(data.watch, data.waiting);
    const [open, setOpen] = useState(false);
    useEffect(() => {
      if (ready) void data.refresh().catch(() => undefined); // looked again on focus and every few minutes
    }, [ready]);
    if (waiting.length === 0 && !open) return null;
    return (
      <div className="kc-invitations">
        <button type="button" className="btn-secondary" onClick={() => setOpen(true)}>
          <Mail size={16} aria-hidden="true" /> Invitations <span className="badge">{waiting.length}</span>
        </button>
        {open && (
          <Modal title="Invitations" closable onClose={() => setOpen(false)}>
            {waiting.length === 0 ? <p role="status">Nothing is waiting for you.</p>
              : <ul className="kc-waiting-list">{waiting.map((w) => <Item key={w.key} w={w} onOpen={(event) => { setOpen(false); onOpen(event); }} />)}</ul>}
          </Modal>
        )}
      </div>
    );
  }

  return { People, Tell, Details, Invitations, Sent };
}
export type GuestParts = ReturnType<typeof guestParts>;
