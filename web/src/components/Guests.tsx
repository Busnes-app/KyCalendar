import { useEffect, useId, useRef, useState, useSyncExternalStore, type ReactNode } from 'react';
import { Mail } from 'lucide-react';
import { suite } from '../brand';
import { browserZone, shownText, type Answer, type EventBody, type EventInfo } from '../calendarApi';
import type { GuestAnswer, GuestPerson, MailPreview, SealedGuest } from '../calendarWasm';
import { GuestsRefused, MAX_GUESTS, MailUnseen, invited, type Delivery, type GuestData, type Mailing, type Waiting } from '../guestsData';
import { WEEKDAYS, addDays, localDate, parseLocal } from '../eventForm';
import { answerOn, dayWords, keyTime } from '../guestDates';
import { timeRange } from '../timeRange';
import { Modal } from './ui';

const MAILED_ANSWER = 'Your answer goes to them by ordinary mail, and their mail provider can read it. Answer only if you expected this.';
const NO_ANSWER = "It can't be answered from here, because nobody has proven who sent it. Answer in the mail itself.";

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
function said(g: GuestAnswer): string {
  const said = saying(g.answer), before = saying(g.earlier);
  const how = g.answer_by === 'mail' ? ', answered by mail' : g.answer_by === 'organizer' ? ', set by you' : '';
  const now = !said ? 'No answer yet' : g.answer_is_old ? `Said ${said}, before the time or place changed` : said + how;
  if (!before) return now;
  if (g.earlier_by === 'organizer') return now + `. You had set ${before}`;
  return now + (g.earlier_by === 'unconfirmed' ? `. An answer that can't be confirmed said ${before}` : `. Said ${before} before`);
}

/** What a guest answered to all dates, then to single ones that are still to come. `moved` as in EventInfo.changed_dates. */
export function answerWords(g: SealedGuest, moved: Record<string, string> = {}): string {
  if (g.removed) return 'Removed';
  const today = Date.parse(localDate(new Date()));
  const coming = (g.dates ?? []).filter((d) => !((Date.parse(moved[d.date]) || keyTime(d.date)) < today));
  const shown = coming.slice(0, 5).map((d) => `. ${dayWords(d.date, moved[d.date])}: ${said(d)}`).join('');
  return said(g) + shown + (coming.length > 5 ? `. And ${coming.length - 5} more ${coming.length === 6 ? 'date' : 'dates'}` : '');
}

/** Whether people may be invited, and whether people outside Krotri too. */
export type Invitations = boolean | 'outside';

// Why Krotri Mail didn't send, for what the user can do something about or has to know.
const NOT_SENT: Record<string, string> = {
  unknown_recipient: 'nobody has this address any more',
  address_changed: 'your address changed after your calendar was set up',
  kypost_suppressed: "mail to this address didn't arrive before",
  kypost_refused_by_server: 'their mail server refused it',
  kypost_encryption_required: `they use ${suite} now, and people in another organization can't be invited yet`,
  kypost_krotri_no_key: `they use ${suite} now, and people in another organization can't be invited yet`,
  kypost_external_send_blocked: "your organization can't send mail to people outside yet",
  kypost_sending_off: 'calendar mail is switched off in your mail settings',
  kypost_too_many_open: 'you have too many open invitations to people outside',
  kypost_too_many_changes: 'this invitation was changed too often. Let them know yourself',
  kypost_address_limit: 'this address gets too many invitations at the moment',
};

const unsent = (d?: Delivery) => d?.state === 'failed' || d?.state === 'expired' || d?.state === 'unknown';

/** Whether a guest doesn't have the event as it is now, and nothing is on its way to them. */
export const behind = (g: SealedGuest, d?: Delivery) => unsent(d) || !!g.behind;

export function deliveryWords(g: SealedGuest, d?: Delivery): string {
  if (d?.state === 'expired') return "Not sent: it couldn't be delivered within a day";
  if (d?.state === 'failed') return d.reason === 'kypost_uncertain' ? "Delivery couldn't be confirmed" : NOT_SENT[d.reason] ? 'Not sent: ' + NOT_SENT[d.reason] : 'Not sent';
  if (d?.state === 'unknown' && !g.behind) return "Delivery couldn't be confirmed";
  switch (g.behind) {
    case 'never': return 'Not told';
    case 'removed': return "Not told that they're no longer invited";
    case 'time': return 'Not told about the new time';
    case 'text': return 'Not told about the last change';
  }
  if (d?.state === 'pending' && d.reason === 'kypost_invite_limit') return "Waiting: today's limit for mail to people outside is reached";
  if (d?.state === 'pending' && d.reason === 'address_changed') return 'Waiting: ' + NOT_SENT.address_changed;
  if (d?.state === 'pending' || d?.state === 'with_mail') return 'Waiting';
  if (g.times_only) return "Times only: they haven't set up encryption yet";
  return g.delivered || d?.state === 'delivered' ? (g.told === 'outside' ? 'Handed to their mail provider' : 'Delivered to Calendar') : '';
}

/** A guest row: who, what they said, whether they know. */
function Guest({ guest, moved, delivery, children }: { guest: SealedGuest; moved?: Record<string, string>; delivery?: Delivery; children?: ReactNode }) {
  const told = deliveryWords(guest, delivery);
  return (
    <li className="kc-guest">
      <span className="kc-guest-who"><bdi>{shownText(guest.address)}</bdi></span>
      <span className="kc-hint">{answerWords(guest, moved)}</span>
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
        ? <p key={p.email}>{p.elsewhere ? <><bdi>{shownText(p.email)}</bdi> uses {suite} in another organization. They can't be invited yet.</> : p.gone ? <>Nobody in your organization uses <bdi>{shownText(p.email)}</bdi> any more.</>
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
  const about = invite.mine ? invited({ ...invite, guests: invite.guests.filter((g) => g.told !== 'outside') }) : [invite.organizer];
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
  const [error, setError] = useState<{ text?: string; refused?: GuestsRefused; mails?: MailPreview[] }>({});
  async function act(work: () => Promise<unknown>, fallback: string) {
    if (busy) return;
    setBusy(true);
    setError({});
    try {
      await work();
    } catch (e) {
      setError(e instanceof GuestsRefused ? { refused: e } : e instanceof MailUnseen ? { mails: e.mails } : { text: words(e, fallback) });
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

/** What people outside get, word for word, before it goes. */
function Mails({ mails }: { mails: MailPreview[] }) {
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus(), []);
  return (
    <div className="kc-mails">
      <h3 ref={heading} tabIndex={-1} className="kc-label">{mails.length === 1 ? 'This mail' : `These ${mails.length} mails`} will be sent</h3>
      <p className="kc-hint">It is ordinary mail, not end-to-end encrypted. Your guest's mail provider, for example Google or Microsoft, can read the whole invitation: title, time, place, notes, your name and address, and theirs. It doesn't see your other guests.</p>
      {mails.map((m) => (
        <section key={m.address} aria-label={`Mail to ${shownText(m.address)}`} className="kc-mail">
          <p>To <bdi>{shownText(m.address)}</bdi></p>
          {m.was_inside && <p role="note"><strong>Until now this event went to them encrypted.</strong> From now on it goes by ordinary mail.</p>}
          <p><strong><bdi>{shownText(m.subject)}</bdi></strong></p>
          <pre>{shownText(m.text)}</pre>
        </section>
      ))}
    </div>
  );
}

/** Said after somebody without encryption got the times only. */
const timesOnly = (addresses: string[]) =>
  `${addresses.map(shownText).join(', ')} ${addresses.length === 1 ? "hasn't" : "haven't"} set up encryption yet and got the times only. Send the details once they have.`;

/** What to say after sending: who got the times only, and who used to get mail and has a Krotri calendar now. */
function afterwards(data: GuestData, brief: string[], told: string[], guests: SealedGuest[] = []) {
  const joined = guests.filter((g) => g.told === 'outside' && told.some((a) => same(a, g.address)) && data.reach(g.address) === 'inside');
  return [...(brief.length > 0 ? [timesOnly(brief)] : []),
    ...joined.map((g) => `${shownText(g.address)} uses ${suite} now and got this in their Calendar. An older copy in another calendar won't change any more.`)].join(' ');
}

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

interface Sending { data: GuestData; event?: EventInfo; invitations: Invitations; dirty: boolean; onSent: (note: string) => void; onDone: () => void }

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
  const can = (g: SealedGuest) => left && ((g.told === 'outside' ? invitations === 'outside' : invitations) || !!g.removed || !!invite?.ended);
  const again = late.filter(can);
  const brief = guests.filter((g) => g.times_only && !g.removed && !invite?.ended && !late.includes(g) && can(g));
  const [sending, setSending] = useState<SealedGuest[]>([]);
  const send = (to: SealedGuest[], approved?: MailPreview[]) => void act.act(async () => {
    if (dirty) throw new Error('Save or cancel your changes first. This sends the event as it was saved last.');
    setSending(to);
    const still = await data.remind(event!, to.map((g) => g.address), { mail: invitations === 'outside', approved });
    const note = afterwards(data, still, to.map((g) => g.address), guests);
    if (note) onSent(note);
    else onDone();
  }, 'Calendar could not send this again.');
  // Nobody outside answers in Calendar itself: by mail, in words or by phone, and then the organizer says it here.
  const heard = (g: SealedGuest) => g.told === 'outside' && !g.removed && !invite?.ended && (
    <details className="kc-heard">
      <summary aria-label={`Set the answer of ${shownText(g.address)}`}>Set answer</summary>
      <span className="kc-actions">{ANSWERS.map(([value, label]) => (
        <button key={value} type="button" className="btn-secondary btn-sm" aria-pressed={g.answer === value} aria-disabled={act.busy} onClick={() => void act.act(async () => {
          if (dirty) throw new Error('Save or cancel your changes first.');
          await data.setAnswer(event!, g.address, value);
          onDone();
        }, 'Could not save the answer')}>{label}</button>
      ))}</span>
    </details>
  );
  const button = (label: string, to: SealedGuest[], who?: string) => (
    <button type="button" className="btn-secondary btn-sm" aria-label={who && `${label} to ${who}`} aria-disabled={act.busy} onClick={() => send(to)}>{label}</button>
  );
  const row = (g: SealedGuest) => {
    const label = again.includes(g) ? 'Send again' : brief.includes(g) ? 'Send details' : undefined;
    const set = heard(g);
    return (label || set) && <>{label && button(label, [g], shownText(g.address))}{set}</>;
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
      {act.error.mails && <div ref={reveal}>
        <Mails mails={act.error.mails} />
        <div className="kc-actions">
          <button type="button" className="btn-secondary btn-sm" onClick={act.clear}>Don't send</button>
          <button type="button" className="btn-sm" aria-disabled={act.busy} onClick={() => send(sending, act.error.mails)}>Send</button>
        </div>
      </div>}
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
        const reach = await data.known(email, invitations === 'outside');
        if (reach === 'elsewhere') return setError(`${shownText(email)} uses ${suite} in another organization. They can't be invited yet.`);
        if (!reach) return setError(`${shownText(email)} isn't available yet. For now you can invite people in your organization only.`);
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
              return was ? <Guest key={g} guest={was} moved={event?.changed_dates} delivery={deliveries.of(was)}>{row(was)}{remove}</Guest> : (
                <li key={g} className="kc-guest"><span className="kc-guest-who"><bdi>{shownText(g)}</bdi></span><span className="kc-hint">{data.reach(g) === 'outside' ? 'Outside, ordinary mail. Invited when you save' : 'Same organization, invited when you save'}</span><span className="kc-guest-act">{remove}</span></li>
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
        {error && <p id={id + '-error'} role="alert" ref={reveal}>{error}</p>}
        {summary}
        {event?.invite && <Identities data={data} event={event} />}
      </div>
    );
  }

  /** What the guests said for the one date that is open. */
  function OneDate({ event }: { event: EventInfo }) {
    return (
      <>
        <h3 className="kc-label">Answers for this date</h3>
        <ul className="kc-people" aria-label="Answers for this date">
          {event.invite!.guests.filter((g) => !g.removed).map((g) => <Guest key={g.address} guest={{ address: g.address, ...(g.dates?.find((d) => d.date === event.recurrence_id) ?? { ...g, dates: undefined }) }} />)}
        </ul>
      </>
    );
  }

  /** The step between Save and sending: who is told what. Everybody, unless the user leaves somebody out.
   * `date`: only this date of a series is called off. `restores`: all its dates get the new time. */
  function Tell({ event, calendarID, guests, body, cancel, date, restores, invitations, onBack, onDone, onSent }: {
    invitations: Invitations; onSent: (note: string) => void; event?: EventInfo; calendarID: string; guests: string[]; body?: EventBody; cancel?: true; date?: string; restores?: boolean; onBack: () => void; onDone: () => void;
  }) {
    const before = invited(event?.invite);
    const about = [...guests, ...before.filter((b) => !guests.some((g) => same(g, b)))];
    // While inviting is switched off, only what takes an event away is sent. A series without one date is a change.
    const outside = (a: string) => (event?.invite?.guests.find((g) => same(g.address, a))?.told ?? data.reach(a)) === 'outside';
    const held = (a: string) => !(outside(a) ? invitations === 'outside' : invitations) && !(cancel && !date) && guests.some((g) => same(g, a));
    const [skip, setSkip] = useState<string[]>(() => about.filter(held));
    const act = useAct();
    const heading = useRef<HTMLHeadingElement>(null);
    useEffect(() => heading.current?.focus(), []);
    const told = about.filter((a) => !skip.includes(a));
    const what = (a: string) => {
      if (cancel) return date ? 'That this date is cancelled' : 'That it is cancelled';
      if (!guests.some((g) => same(g, a))) return "That they're no longer invited";
      return before.some((b) => same(b, a)) ? 'The event as it is now' : 'An invitation';
    };
    const send = (mailing: Mailing = {}) => act.act(async () => {
      const brief = await data.save(event, calendarID, { body, cancel, date, guests, notTold: about.filter((a) => skip.includes(a)), mail: invitations === 'outside', ...mailing });
      const note = afterwards(data, brief, told, event?.invite?.guests);
      if (note) onSent(note);
      else onDone();
    }, 'Could not save the event');
    const thing = date ? 'this date' : 'event';
    const mails = act.error.mails;
    if (mails) {
      return (
        <div>
          <Mails mails={mails} />
          <div className="modal-actions">
            <button type="button" className="btn-secondary" onClick={() => { if (!act.busy) act.clear(); }}>Back</button>
            <button type="button" className={cancel ? 'btn-danger' : undefined} aria-disabled={act.busy} onClick={() => void send({ approved: mails })}>{cancel ? `Cancel ${thing} and send` : 'Save and send'}</button>
          </div>
        </div>
      );
    }
    const mailed = told.some(outside);
    const back = Object.keys(event?.changed_dates ?? {}).length;
    return (
      <div>
        <h3 ref={heading} tabIndex={-1} className="kc-label">{about.every(held) ? 'Save without telling' : cancel ? `Cancel this ${date ? 'date' : 'event'} and tell` : 'Tell'} {people(about.length)}?</h3>
        {(cancel ? event?.repeat.freq : body?.repeat.freq) && <p>{date ? 'Only this date is cancelled. The other dates stay as they are.' : cancel ? 'All dates of this repeating event are cancelled.'
          : body?.scope === 'this' ? 'Only this date changes. If its time or place is another one, your guests are asked again for this date.' : 'This is a repeating event. Everybody answers for all dates and can answer differently for single ones.'}</p>}
        {restores && <p role="note"><strong>{back > 0 && `${back === 1 ? 'One date that you changed on its own goes' : `${back} dates that you changed on their own go`} back to the new time. `}Dates you cancelled before take place again.</strong></p>}
        <p className="kc-hint">{date && !about.some(held) ? 'It disappears from your calendar and from theirs.' : cancel && !date ? 'It stays in the calendar, crossed out. A cancelled event can’t be switched back on.'
          : about.some(held) ? "Inviting people is switched off, so your guests can't be sent this change right now. You will see in the event who wasn't told." : mailed ? 'People in your organization get it in their Calendar, encrypted. The others get ordinary mail; you see it before it goes.' : 'They get it in their Calendar; no mail is sent. Title, place and notes are encrypted. The server reads who is invited, when it is and what each person answers.'}</p>
        <ul className="kc-people" aria-label="Who is told">
          {about.map((a) => (
            <li key={a} className="kc-guest">
              <label className="kc-check kc-guest-who"><input type="checkbox" checked={!skip.includes(a)} disabled={held(a)} onChange={(e) => setSkip(e.target.checked ? skip.filter((s) => s !== a) : [...skip, a])} /> <bdi>{shownText(a)}</bdi></label>
              <span className="kc-hint">{skip.includes(a) ? 'Not told. You will see that in the event.' : what(a) + (outside(a) ? ', by ordinary mail' : '')}</span>
            </li>
          ))}
        </ul>
        <Trouble data={data} act={act} />
        <div className="modal-actions">
          <button type="button" className="btn-secondary" onClick={() => { if (!act.busy) onBack(); }}>Back</button>
          <button type="button" className={cancel ? 'btn-danger' : undefined} aria-disabled={act.busy} onClick={() => void send()}>
            {cancel && !mailed ? `Cancel ${thing}` : told.length === 0 ? 'Save without telling anybody' : mailed ? 'Look at the mail' : 'Save and send'}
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
    const [last, setLast] = useState<{ value: Answer | 'remove'; date?: string }>();
    const unheard = invite.by_mail && !invite.answerable;
    const answer = (value: Answer | 'remove', date?: string, quiet: true | undefined = unheard || undefined) => act.act(async () => {
      setLast({ value, date });
      await data.answer(event, value === 'remove' ? { remove: true, quiet } : { answer: value, quiet, ...(date ? { date } : {}) });
      onDone();
    }, value === 'remove' ? 'Could not remove the event' : 'Could not send your answer');
    // What a cancellation by mail marked: the whole event, or only the date on the screen.
    const day = !invite.undo && event.recurrence_id && invite.undo_dates?.includes(event.recurrence_id) ? event.recurrence_id : undefined;
    const undo = () => act.act(async () => {
      setLast(undefined);
      await data.answer(event, { undo: true, quiet: true, ...(day ? { date: day } : {}) });
      onDone();
    }, 'Could not undo this');
    const [asking, setAsking] = useState(false);
    if (own && invite.mine) {
      const waiting = invite.guests.some((g) => deliveries.of(g)?.state === 'pending');
      return (
        <>
          {repeats && <p>{repeats}</p>}
          <ul className="kc-people" aria-label="Guests">{invite.guests.map((g) => <Guest key={g.address} guest={g} moved={event.changed_dates} delivery={deliveries.of(g)}>{row(g)}</Guest>)}</ul>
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
        {(invite.undo || day) && (
          <div className="kc-actions">
            <p>Cancelled by e-mail by <bdi>{shownText(invite.organizer)}</bdi>.</p>
            {own && !event.origin && <button type="button" className="btn-secondary btn-sm" aria-disabled={act.busy} onClick={() => void undo()}>Undo</button>}
          </div>
        )}
        {invite.by_mail ? (
          <p role="note"><strong>Not confirmed.</strong> This came by ordinary mail.{answers && (invite.answerable ? ' ' + MAILED_ANSWER : ' ' + NO_ANSWER + ' What you choose here is only for you.')}</p>
        ) : !invite.signed_by && <p role="note"><strong>Not confirmed.</strong> We can't tell who sent this.{answers && ' Your answer goes to the address above. Answer only if you expected this.'}</p>}
        {invite.guests.length > 0 && <ul className="kc-people" aria-label="Guests">{invite.guests.map((g) => <li key={g.address}><span><bdi>{shownText(g.address)}</bdi></span></li>)}</ul>}
        {answers && (
          <div className="kc-actions" role="group" aria-label={repeats ? 'Your answer for all dates' : 'Your answer'}>
            {repeats && <span className="kc-hint">For all dates:</span>}
            {ANSWERS.map(([value, label]) => <button key={value} type="button" className="btn-secondary kc-answer" aria-pressed={invite.answer === value} aria-disabled={act.busy} onClick={() => void answer(value)}>{label}</button>)}
          </div>
        )}
        {answers && repeats && event.recurrence_id && !event.cancelled && (
          <div className="kc-actions" role="group" aria-label="Your answer for this date">
            <span className="kc-hint">Only this date:</span>
            {ANSWERS.map(([value, label]) => <button key={value} type="button" className="btn-secondary kc-answer" aria-pressed={answerOn(invite, event.recurrence_id) === value} aria-disabled={act.busy} onClick={() => void answer(value, event.recurrence_id)}>{label}</button>)}
          </div>
        )}
        <Trouble data={data} act={act} />
        {(act.error.refused || (invite.by_mail && !unheard && act.error.text)) && last && <p><button type="button" className="btn-secondary btn-sm" onClick={() => void answer(last.value, last.date, true)}>{last.value === 'remove' ? 'Remove without telling them' : `Save “${saying(last.value)}” without telling them`}</button></p>}
        {own && !invite.by_mail && <Identities data={data} event={event} />}
        {!own ? null : asking ? (
          <div role="group" aria-label="Remove this event" className="kc-late">
            <p>{invite.ended ? 'Remove this cancelled event from your calendar?' : <>{repeats ? 'Remove all dates of this event?' : 'Remove this event?'} <bdi>{shownText(invite.organizer)}</bdi> {unheard ? "isn't told. Let them know yourself." : "is told that you're not coming."}</>}</p>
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
    const mailed = w.trust === 'mail';
    const from = <bdi>{(mailed && w.mailFrom) || w.organizer || w.guest}</bdi>;
    const repeats = w.event && !w.date && repeatWords(w.event);
    const forDate = w.date && <> for {w.event ? when(w.event) : dayWords(w.date)}</>;
    const give = (value: Answer, quiet?: true) => act.act(async () => {
      setLast(value);
      // An event that ended and that the user doesn't want back stays away.
      const reply = w.outcome === 'again' && value === 'DECLINED' ? { remove: true as const, quiet } : { answer: value, quiet, ...(w.date ? { date: w.date } : {}) };
      await (w.message ? data.decide(w, reply) : data.answer(w.event!, reply));
    }, 'Could not send your answer');
    const file = (label: string) => <button type="button" className="btn-secondary btn-sm" aria-disabled={act.busy} onClick={() => void act.act(() => data.decide(w, {}), 'Could not save this')}>{label}</button>;
    const dismiss = w.message && <button type="button" className="btn-ghost btn-sm" aria-disabled={act.busy} onClick={() => void act.act(() => data.dismiss(w), 'Could not dismiss this')}>{w.kind === 'invitation' && w.outcome !== 'cancel' ? 'Dismiss without answering' : 'Dismiss'}</button>;
    const buttons = (
      <div className="kc-actions" role="group" aria-label={`Your answer to ${title}`}>
        {(repeats || w.date) && <span className="kc-hint">{w.date ? 'For this date:' : 'For all dates:'}</span>}
        {ANSWERS.map(([value, label]) => <button key={value} type="button" className="btn-secondary kc-answer" aria-disabled={act.busy} onClick={() => void give(value)}>{label}</button>)}
        {!w.message && <button type="button" className="btn-ghost btn-sm" onClick={() => onOpen(w.event!)}>Open</button>}
      </div>
    );
    const changed = w.trust === 'changed' && w.from;
    const asks = w.kind === 'invitation' && w.outcome !== 'cancel' && w.outcome !== 'beside' && !changed && (!mailed || !!w.answerable);
    if (mailed && w.message) {
      const answered = <>{from} answered <strong>{saying(w.answer) ?? 'something else'}</strong>{forDate}</>;
      const unproven = (of: string) => <p role="note"><strong>Nobody has proven who {of}.</strong> The mail names {from} as its sender.</p>;
      const cancelled = w.outcome === 'cancel';
      const heading = cancelled && w.missing ? 'Cancelled event' : w.kind === 'answer' && !w.event ? 'An answer by mail' : title;
      return (
        <li className="kc-waiting" aria-label={heading}>
          <h3 className="kc-label">{heading}</h3>
          {w.event && w.kind === 'invitation' && <p>{when(w.event)}</p>}
          {repeats && w.kind === 'invitation' && <p>{repeats}</p>}
          {w.event?.location && w.kind === 'invitation' && <p>{shownText(w.event.location)}</p>}
          {w.kind === 'answer' ? (
            w.outcome === 'one_date' ? <p>{from} answered for one date. Open the mail.</p>
              : w.outcome === 'history' ? <p>{answered}. {w.missing ? "It doesn't belong to an invitation of yours." : "It doesn't count for your invitation as it is now."} Nothing in your calendar was changed.</p>
                : <><p>{answered}</p>{unproven('sent this answer')}{!w.current && <p className="kc-hint">It may be about an earlier time or place.</p>}</>
          ) : cancelled ? <><p>{from} cancelled {w.date ? 'only this date' : 'this event'}{w.missing && ". It isn't in your calendar."}</p>{!w.missing && unproven('wrote this')}</>
            : w.outcome === 'beside' ? <><p>From {from}, by mail</p><p className="kc-hint">{w.missing ? "Calendar can't add it: it isn't addressed to you, or it isn't from the event's organizer. Open the mail." : 'Your calendar keeps the event as it is.'}</p></>
              : w.outcome === 'update' ? <><p>{from} sent a change of this event</p>{unproven('wrote this')}</>
                : <><p>{from} invites you{w.outcome === 'again' && <strong> again</strong>}, by mail</p><p role="note"><strong>Not confirmed.</strong>{w.answerable && ' Nobody has proven who sent this. Add it only if you expected it.'}</p></>}
          {asks && <details><summary>Answer</summary><p>{MAILED_ANSWER}</p>{buttons}</details>}
          {w.kind === 'invitation' && !cancelled && w.outcome !== 'beside' && !w.answerable && w.outcome !== 'update' && <p>{NO_ANSWER}</p>}
          <Trouble data={data} act={act} />
          {(act.error.refused || act.error.text) && last && <p><button type="button" className="btn-secondary btn-sm" onClick={() => void give(last, true)}>Save “{saying(last)}” without telling them</button></p>}
          <div className="kc-actions">
            {w.kind === 'answer' && w.outcome === 'offered' && file('Accept as current answer')}
            {w.kind === 'invitation' && (cancelled ? !w.missing && file(w.date ? 'Cross out this date' : 'Cross it out') : w.outcome === 'update' ? file('Change it in my calendar') : w.outcome !== 'beside' && file('Add without answering'))}
            {dismiss}
          </div>
        </li>
      );
    }
    return (
      <li className="kc-waiting" aria-label={title}>
        {w.uninvited ? <p>Somebody who isn't invited any more answered <strong>{title}</strong>. Nothing in your calendar was changed.</p> : w.later ? <p>A message about an event can't be checked right now. Calendar tries again by itself.</p> : w.kind === 'closed' ? <p>{w.message?.mail_from ? <>A calendar mail that names <bdi>{shownText(w.message.mail_from)}</bdi> as its sender can't be shown here. Open the mail.</> : "A message about an event can't be opened in this browser."} Nothing in your calendar was changed.</p> : (
          <>
            <h3 className="kc-label">{title}</h3>
            {w.event && w.kind === 'invitation' && <p>{when(w.event)}</p>}
            {repeats && w.kind === 'invitation' && <p>{repeats}</p>}
            {w.event?.location && w.kind === 'invitation' && <p>{shownText(w.event.location)}</p>}
            {w.kind === 'answer' ? <p>{from} answered <strong>{saying(w.answer) ?? 'something else'}</strong>{forDate}</p>
              : w.outcome === 'cancel' ? <p>{from} cancelled this event</p>
                : w.outcome === 'again' ? <p>{from} invites you <strong>again</strong></p> : <p>From {from}{w.date && '. This date of a repeating event was changed after you answered.'}</p>}
            {w.timesOnly && <p className="kc-hint">Only the times came. Ask the organizer to send the details.</p>}
          </>
        )}
        {w.trust === 'unconfirmed' && <p role="note"><strong>Not confirmed.</strong> We can't tell who sent this.</p>}
        {w.trust === 'left' && <p role="note"><strong>Signed, but the organizer has left.</strong> Nobody in your organization has this address any more, so no answer can reach them.</p>}
        {mailed && <p role="note"><strong>Not confirmed.</strong> This came by ordinary mail.</p>}
        {w.trust === 'verified' && <p className="kc-hint">Confirmed</p>}
        {(w.trust === 'new' || w.trust === 'known') && w.from && (
          <details>
            <summary><strong>Not confirmed yet.</strong> Compare the safety number</summary>
            <Compare data={data} person={w.from} onCompared={data.refresh} />
          </details>
        )}
        {changed && <Compare data={data} person={changed} onCompared={data.refresh} />}
        {w.outcome === 'beside' && !changed && <p className="kc-hint">Your calendar keeps the event as {from} confirmed it.</p>}
        {asks && (w.trust === 'unconfirmed' || mailed ? (
          <details>
            <summary>Answer anyway</summary>
            <p>{mailed ? MAILED_ANSWER : <>Your answer goes to {from}. Answer only if you expected this.</>}</p>
            {buttons}
          </details>
        ) : buttons)}
        <Trouble data={data} act={act} />
        {(act.error.refused || (mailed && act.error.text)) && last && <p><button type="button" className="btn-secondary btn-sm" onClick={() => void give(last, true)}>Save “{saying(last)}” without telling them</button></p>}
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
    const [missed, setMissed] = useState(0);
    useEffect(() => {
      if (!ready) return;
      void data.refresh().catch(() => undefined); // looked again on focus and every few minutes
      void data.missed().then(setMissed, () => undefined);
    }, [ready]);
    if (waiting.length === 0 && missed === 0 && !open) return null;
    return (
      <div className="kc-invitations">
        <button type="button" className="btn-secondary" onClick={() => setOpen(true)}>
          <Mail size={16} aria-hidden="true" /> Invitations {waiting.length > 0 && <span className="badge">{waiting.length}</span>}
        </button>
        {open && (
          <Modal title="Invitations" closable onClose={() => setOpen(false)}>
            {waiting.length === 0 ? <p role="status">Nothing is waiting for you.</p>
              : <ul className="kc-waiting-list">{waiting.map((w) => <Item key={w.key} w={w} onOpen={(event) => { setOpen(false); onOpen(event); }} />)}</ul>}
            {missed > 0 && <p className="kc-hint">{missed === 1 ? 'One invitation or answer' : `${missed} invitations or answers`} of the last 30 days couldn't be added here. Look in your mail.</p>}
          </Modal>
        )}
      </div>
    );
  }

  return { People, OneDate, Tell, Details, Invitations, Sent };
}
export type GuestParts = ReturnType<typeof guestParts>;
