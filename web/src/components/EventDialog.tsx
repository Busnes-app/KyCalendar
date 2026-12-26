import { useEffect, useRef, useState } from 'react';
import { ApiError, browserZone, canAddEvents, chatLink, orgEmails, presenceOf, rsvp, searchPeople, shownText, type Answer, type CalendarInfo, type EventBody, type EventInfo, type Freq, type Person, type Presence } from '../calendarApi';
import { CalendarOptions } from './CalendarOptions';
import { WEEKDAYS, addDays, bodyFromForm, fixedDay, formFromEvent, moveStart, parseLocal, validZone, type FormState } from '../eventForm';
import { pickFromDrive, type DriveFile } from '../drivePicker';
import { linkify } from '../linkify';
import { originNotes } from '../origin';
import { FreeBusyStrip } from './FreeBusyStrip';
import { StatusLabel, statusText } from './StatusLabel';
import { RoomList, RoomPicker } from './RoomPicker';
import { timeRange } from '../timeRange';
import { MOVE_ALL_WARNING } from './ScopeDialog';
import { names } from '../brand';
import { useCalendarData } from '../calendarData';
import { ZoneNotice } from './ZoneNotice';
import type { Invitations } from './Guests';

interface Props {
  calendars: CalendarInfo[];
  event?: EventInfo;
  initial: FormState;
  initialPeople?: string[]; // guests for a new event (the "New meeting" link)
  onDone: () => void;
  onClose: () => void;
  onCopy?: (initial: FormState, people: string[]) => void; // a cancelled event as a new one
  invitations?: Invitations; // a source with guests of its own (data.guests) may invite new people
  scheduling?: boolean; // server sends invitations
  meetings?: boolean; // KyMessages is paired and in the user's suite apps
  chat?: boolean; // the same, with Element (kymessage-chat) in the suite apps: the Chat action
  status?: boolean; // KyMessages paired and a KyIdentity sign-in (/api/settings meetings): colleagues' status
  me?: string; // signed-in user's email
  drive?: string; // KyDrive's https origin when it is in the user's suite apps
}

const PRESETS: { value: Freq; label: string }[] = [
  { value: '', label: 'Does not repeat' },
  { value: 'daily', label: 'Daily' },
  { value: 'weekly', label: 'Weekly' },
  { value: 'monthly', label: 'Monthly' },
  { value: 'yearly', label: 'Yearly' },
];

const ANSWERS = new Map([['ACCEPTED', 'Accepted'], ['TENTATIVE', 'Maybe'], ['DECLINED', 'Declined'], ['DELEGATED', 'Delegated']]);
const answerText = (status?: string) => ANSWERS.get(status ?? '') ?? 'Awaiting reply';
const BUTTONS: [Answer, string][] = [['ACCEPTED', 'Accept'], ['TENTATIVE', 'Maybe'], ['DECLINED', 'Decline']];
const sameEmail = (a: string, b: string) => a.toLowerCase() === b.toLowerCase();

const MEETING_ERRORS: Record<string, string> = {
  no_user: `The video meeting could not be set up: you have no ${names.chat} account yet.`,
  no_account: `The video meeting could not be set up: your account did not sign in through ${names.account}.`,
};
const CHAT_ERRORS: Record<string, string> = {
  no_target: `This person isn't on ${names.chat} yet.`,
  no_user: `You have no ${names.chat} account yet.`,
  rate_limited: 'Too many chats opened; wait a minute.',
};
const chatError = (e: unknown) => (e instanceof ApiError && CHAT_ERRORS[e.code]) || 'Could not open the chat. Try again in a moment.';

// The line beside the Video meeting switch says what people outside the organisation get (contract L).
function guestsText(event?: EventInfo): string {
  const who = (event?.guests ?? []).join(', ');
  if (who && event?.guests_error === 'guests_off') return `${who} cannot join: ${names.chat} does not let people outside the organisation join meetings.`;
  if (who && event?.guests_error) return `${who} cannot join: this ${names.chat} cannot take guests yet.`;
  if (who) return `${who} can join as guests, each with their own link sent only in their invitation.`;
  return `People outside your organisation get their own guest link in their invitation when ${names.chat} lets guests join.`;
}

const meetingError = (code: string) => MEETING_ERRORS[code] ?? `The video meeting could not be set up (${code}).`;

function message(e: unknown, fallback: string): string {
  if (e instanceof ApiError && e.status === 412) return 'This event changed elsewhere. Close and reopen it to see the latest version.';
  return e instanceof Error && e.message ? e.message : fallback;
}

/** A copy starts at the date that is open. A rule the form can't show stays behind. */
function copied(event: EventInfo): FormState {
  const form = formFromEvent(event, event.recurring ? 'this' : 'all');
  return form.freq === 'custom' ? { ...form, freq: '', weekdays: [] } : form;
}

export function EventDialog({ calendars, event, initial, initialPeople = [], onDone, onClose, onCopy, invitations = false, scheduling = false, meetings = false, chat: chatOn = false, status: statusOn = false, me = '', drive = '' }: Props) {
  const data = useCalendarData();
  // An object with no recurrence_id cannot be edited per occurrence: no choice, series scope.
  // A changed occurrence without its series has no choice either: it is all there is to edit.
  const alone = !!event?.alone;
  const choose = !!event?.recurring && !!event.recurrence_id;
  const [scope, setScope] = useState<'this' | 'all'>(choose || alone ? 'this' : 'all');
  const [form, setForm] = useState<FormState>(() => (event && !choose && !alone ? formFromEvent(event, 'all') : initial));
  const [start] = useState(form);
  const dirty = JSON.stringify(form) !== JSON.stringify(start);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const dialog = useRef<HTMLDialogElement>(null);
  const first = useRef<HTMLInputElement>(null);
  const closeBtn = useRef<HTMLButtonElement>(null);
  const readOnly = event !== undefined && !event.editable;
  const invited = scheduling && !!event?.my_status;
  // Only the organizer (or anyone, before there is one) manages people; the server lists the organizer itself.
  const organizes = scheduling && !readOnly && !invited && !!me && (!event?.organizer || sameEmail(event.organizer, me));
  const [loaded] = useState(() => (event?.attendees ?? []).filter((a) => !sameEmail(a.email, me)));
  const [people, setPeople] = useState(() => [...loaded, ...initialPeople.filter((e) => !sameEmail(e, me)).map((email) => ({ email, status: 'NEEDS-ACTION' }))]);
  // Guests of a sealed event (hosted): the browser tells them, after asking.
  const G = data.guests;
  const had = (event?.invite?.guests ?? []).filter((g) => !g.removed).map((g) => g.address);
  const [guests, setGuests] = useState(() => (event ? had : G && invitations ? initialPeople.filter((e) => !sameEmail(e, me)).slice(0, 25) : []));
  const [tell, setTell] = useState<{ body?: EventBody; cancel?: true; date?: string } | null>(null);
  const [sent, setSent] = useState(''); // the event is newer now than what is on the screen
  // Guests go with a whole event in a calendar of the user's own that takes events.
  const calendar = calendars.find((c) => c.id === (event?.calendar_id ?? form.calendarId));
  const ownCalendar = !!calendar && calendar.shared_by === undefined && canAddEvents(calendar);
  const canInvite = !!G && !readOnly && !alone && ownCalendar && (invitations || !!event?.invite);
  const withGuests = !!G && (guests.length > 0 || had.length > 0);
  const [invitee, setInvitee] = useState('');
  const guestsChanged = invitee.trim() !== '' || guests.join() !== had.join();
  // The video meeting switch: a new event follows its guests until the user chooses.
  const [meetingChoice, setMeetingChoice] = useState<boolean | null>(event ? !!event.meeting : null);
  const meeting = meetingChoice ?? people.length > 0;
  const canMeet = meetings && !readOnly && !invited && (!event?.organizer || sameEmail(event.organizer, me));
  const [suggestions, setSuggestions] = useState<Person[]>([]);
  // Chat (contract H): offered on the organisation people of a saved event, asked once.
  const [chatty, setChatty] = useState<string[]>([]);
  useEffect(() => {
    if (!chatOn || !event) return;
    const emails = [event.organizer, ...(event.attendees ?? []).map((a) => a.email)].filter((e): e is string => !!e && !sameEmail(e, me));
    let live = true;
    void orgEmails([...new Set(emails)].slice(0, 100)).then((found) => { if (live) setChatty(found); });
    return () => {
      live = false;
    };
  }, [event, chatOn, me]);
  // Colleagues' status (KyMessages): asked for everyone shown, at most 50, refreshed as the list changes.
  const [statuses, setStatuses] = useState<Record<string, Presence>>({});
  const shown = [...new Set([event?.organizer, ...(event?.attendees ?? []).map((a) => a.email), ...people.map((p) => p.email), ...suggestions.map((p) => p.email)]
    .filter((e): e is string => !!e && !sameEmail(e, me)).map((e) => e.toLowerCase()))].sort().slice(0, 50).join(',');
  useEffect(() => {
    if (!statusOn || !shown) return;
    let live = true;
    const t = setTimeout(() => void presenceOf(shown.split(',')).then((found) => {
      if (live) setStatuses(Object.fromEntries(found.map((p) => [p.email.toLowerCase(), p])));
    }), 300);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [statusOn, shown]);
  const statusOf = (email: string) => <StatusLabel presence={statuses[email.toLowerCase()]} />;
  // Linked files (contract I): kept by the server unless Save sends a changed list.
  const [files, setFiles] = useState<DriveFile[]>(() => event?.files ?? []);
  // Rooms and equipment: the organizer's (or anyone's, before there is one) to change, for the whole series.
  const canRoom = data.rooms && !readOnly && !invited && (!event?.organizer || sameEmail(event.organizer, me));
  const [rooms, setRooms] = useState(() => event?.resources ?? []);
  // Location filled from a room that was then declined would send people to a room the event does not have.
  const declinedPlace = rooms.find((r) => r.status === 'declined' && form.location.trim() === [r.name, r.location].filter(Boolean).join(', '));
  const roomsChanged = rooms.length !== (event?.resources ?? []).length || rooms.some((r, i) => r.id !== event!.resources![i].id);
  const filesChanged = files.length !== (event?.files ?? []).length || files.some((f, i) => f.url !== event!.files![i].url);
  // Organisation people for the Invite field, after a short pause in typing; free text still works.
  useEffect(() => {
    const q = invitee.trim();
    if (!organizes || q.length < 2) {
      setSuggestions([]);
      return;
    }
    let live = true;
    const t = setTimeout(() => void searchPeople(q).then((p) => { if (live) setSuggestions(p); }), 200);
    return () => {
      live = false;
      clearTimeout(t);
    };
  }, [invitee, organizes]);

  useEffect(() => {
    const d = dialog.current!;
    const prev = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    d.showModal();
    (readOnly ? closeBtn : first).current?.focus();
    return () => {
      d.close();
      prev?.focus();
    };
  }, [readOnly]);

  const writable = calendars.filter(canAddEvents);
  const zone = validZone(event?.zone) ? event!.zone! : browserZone();
  const set = (patch: Partial<FormState>) => setForm({ ...form, ...patch });
  const move = (to: Pick<FormState, 'start' | 'allDay'>) => ({ ...to, weekdays: moveStart(form, to, zone) });
  const stored = event && formFromEvent(event, scope);
  // Another start or another rule gives every date of a series its time anew.
  const restores = !!stored && !!event.recurring && scope === 'all' && (stored.start !== form.start || stored.allDay !== form.allDay
    || stored.freq !== form.freq || [...stored.weekdays].sort().join() !== [...form.weekdays].sort().join());
  const fixed = fixedDay(form, zone, stored);
  const withFixed = (days: string[]) => (!fixed || days.includes(fixed) ? days : [...days, fixed]);

  function chooseScope(next: 'this' | 'all') {
    setScope(next);
    if (!event) return;
    if (next === 'this' && G) {
      setGuests(had); // guests are for all dates
      setInvitee('');
    }
    const { start, end, allDay, freq, weekdays, title, location, description } = formFromEvent(event, next);
    // Text follows the scope too (a changed occurrence's differs from the series'), unless the user typed it.
    const was = formFromEvent(event, scope);
    const text = (k: 'title' | 'location' | 'description', v: string) => (form[k] === was[k] ? v : form[k]);
    setForm({ ...form, start, end, allDay, freq, weekdays, title: text('title', title), location: text('location', location), description: text('description', description) });
  }

  async function act(fn: () => Promise<unknown>, fallback: string) {
    setError(null);
    setBusy(true);
    try {
      await fn();
      onDone();
    } catch (e) {
      setError(message(e, fallback));
    } finally {
      setBusy(false);
    }
  }

  function save(e: React.FormEvent) {
    e.preventDefault();
    if (!event && !form.calendarId) {
      setError('Choose a calendar.');
      return;
    }
    const body = bodyFromForm({ ...form, weekdays: form.weekdays.length ? withFixed(form.weekdays) : [] }, zone, event ? scope : undefined, event?.recurrence_id);
    if (typeof body === 'string') {
      setError(body);
      return;
    }
    if (organizes && scope === 'all' && (people.length !== loaded.length || people.some((p, i) => p.email !== loaded[i].email))) body.attendees = people.map((p) => p.email);
    if (canMeet && scope === 'all' && meeting !== !!event?.meeting) body.meeting = meeting;
    if (scope === 'all' && filesChanged) body.files = files;
    if (canRoom && scope === 'all' && roomsChanged) body.resources = rooms.map((r) => r.id);
    if (canInvite && invitee.trim()) return setError(`Add “${invitee.trim()}” under People first, or clear that field.`);
    if (withGuests) {
      if (!ownCalendar) return setError('Guests belong to an event in your own calendar. Choose one of yours.');
      setError(null);
      setTell({ body });
      return;
    }
    void act(() => (event ? data.updateEvent!(event, body) : data.createEvent!(form.calendarId, body)), 'Could not save the event');
  }

  function invite() {
    const email = invitee.trim();
    if (!/^[^\s@]+@[^\s@]+$/.test(email)) {
      setError('Enter an email address like name@example.com');
      return;
    }
    setError(null);
    setInvitee('');
    if (!sameEmail(email, me) && !people.some((p) => sameEmail(p.email, email))) setPeople([...people, { email, status: 'NEEDS-ACTION' }]);
  }

  async function chat(email: string) {
    setError(null);
    try {
      window.open(await chatLink(email), '_blank', 'noopener,noreferrer');
    } catch (e) {
      setError(chatError(e));
    }
  }

  const chatButton = (email: string, push = false) =>
    chatty.some((e) => sameEmail(e, email)) && (
      <button type="button" className={`btn-ghost btn-sm${push ? ' kc-push' : ''}`} aria-label={`Chat with ${email}`} onClick={() => void chat(email)}>Chat</button>
    );

  async function addFiles() {
    const picked = await pickFromDrive(drive);
    setFiles((now) => [...now, ...picked.filter((p) => !now.some((f) => f.url === p.url))].slice(0, 20));
  }

  function answer(partstat: Answer) {
    if (!event) return;
    // An occurrence answer only where the user can pick "This event"; otherwise the series.
    const rid = !readOnly && choose && scope === 'this' ? event.recurrence_id : undefined;
    void act(() => rsvp(event.calendar_id, event.uid, event.etag, partstat, rid), 'Could not send your answer');
  }

  function remove() {
    if (!event) return;
    if (had.length > 0) {
      setError(null);
      setTell({ cancel: true, ...(choose && scope === 'this' ? { date: event.recurrence_id } : {}) });
      return;
    }
    if (!window.confirm(choose && scope === 'this' ? 'Delete this occurrence?' : event.recurring ? 'Delete every occurrence of this event?' : 'Delete this event?')) return;
    void act(() => data.deleteEvent!(event, scope), 'Could not delete the event');
  }

  // An event with text that isn't from the calendar's people can't be changed, only taken away. One with
  // guests is removed where they are listed.
  const removable = !!event?.origin && !event.invite && !!calendar && canAddEvents(calendar) && !!data.deleteEvent;
  function takeAway() {
    if (!event) return;
    if (!window.confirm(event.origin?.booked
      ? 'Remove this booking from the calendar? No mail is sent: write to the person who booked it yourself. The link they got then says that the booking is cancelled.'
      : event.recurring ? 'Remove every occurrence of this event?' : 'Remove this event from the calendar?')) return;
    void act(() => data.deleteEvent!(event, 'all'), 'Could not remove the event');
  }

  // Join for anyone the event carries a room for; the organizer sees the room's state too.
  const room = (
    <>
      {event?.meeting_url?.startsWith('https://') && <p><button type="button" className="btn-secondary" onClick={() => window.open(event.meeting_url, '_blank', 'noopener,noreferrer')}>Join video meeting</button></p>}
      {canMeet && event?.meeting && !event.meeting_url && !event.meeting_error && <p className="kc-hint" role="status">Meeting link pending</p>}
      {canMeet && event?.meeting && event.meeting_error && <p role="alert">{meetingError(event.meeting_error)}</p>}
    </>
  );

  // Only https links are ever made clickable; the name is text.
  const fileList = (event?.files?.length ?? 0) > 0 && (
    <>
      <h3 className="kc-label">Files</h3>
      <ul className="kc-people">
        {event!.files!.filter((f) => f.url.startsWith('https://')).map((f) => <li key={f.url}><a href={f.url} target="_blank" rel="noopener noreferrer">{f.name}</a></li>)}
      </ul>
    </>
  );

  const invitation = invited && (
    <>
      {event!.organizer && <p>Organized by {event!.organizer} {statusOf(event!.organizer)} {chatButton(event!.organizer)}</p>}
      <ul className="kc-people">
        {(event!.attendees ?? []).map((p) => <li key={p.email}><span title={p.email}>{p.email}</span> <span className="kc-hint">{answerText(p.status)}</span>{statusOf(p.email)}{chatButton(p.email, true)}</li>)}
      </ul>
      {!event!.cancelled && <div className="kc-actions" role="group" aria-label="Your answer">
        {BUTTONS.map(([value, label]) => (
          <button key={value} type="button" className="btn-secondary kc-answer" aria-pressed={event!.my_status === value} disabled={busy} onClick={() => answer(value)}>{label}</button>
        ))}
      </div>}
    </>
  );

  return (
    <dialog ref={dialog} aria-labelledby="kc-event-title" className="kc-dialog" onCancel={(e) => { e.preventDefault(); onClose(); }}>
      <h2 id="kc-event-title">{event ? (readOnly ? form.title || '(no title)' : 'Edit event') : 'New event'}</h2>
      <ZoneNotice />
      {error && <p role="alert">{error}</p>}
      {event?.cancelled && <p role="note"><strong>Cancelled.</strong> This {event.invite && !event.invite.ended ? 'date' : 'event'} was called off.</p>}
      {originNotes(event?.origin).map((note) => <p key={note} role="note">{note}</p>)}
      {sent && G ? <G.Sent note={sent} onDone={onDone} /> : readOnly ? (
        <div>
          <p>{event!.all_day ? `${form.start} – ${form.end}` : timeRange(event!)}</p>
          {form.location && <p>{linkify(form.location)}</p>}
          {form.description && <p className="kc-description">{linkify(form.description)}</p>}
          {fileList}
          <RoomList rooms={event!.resources ?? []} place={form.location} series={event!.recurring} />
          {room}
          {invitation}
          {G && event!.invite && <G.Details event={event!} own={ownCalendar} invitations={invitations} onSent={setSent} onDone={onDone} onCopy={onCopy && writable.length > 0 && invitations ? () => onCopy(copied(event!), had) : undefined} />}
          <div className="modal-actions">
            {removable && <button type="button" className="btn-danger push-start" disabled={busy} onClick={takeAway}>Remove from calendar</button>}
            <button type="button" className="btn-secondary" ref={closeBtn} onClick={onClose}>Close</button>
          </div>
        </div>
      ) : tell && G ? (
        <G.Tell event={event} calendarID={form.calendarId} guests={guests} body={tell.body} cancel={tell.cancel} date={tell.date} restores={restores && !tell.cancel} invitations={invitations} onSent={setSent} onDone={onDone} onBack={() => { setTell(null); requestAnimationFrame(() => first.current?.focus()); }} />
      ) : (
        <form className="kc-form" onSubmit={save}>
          {choose && (
            <fieldset>
              <legend>Change</legend>
              <label className="kc-check"><input type="radio" name="scope" checked={scope === 'this'} onChange={() => chooseScope('this')} /> This event</label>
              <label className="kc-check"><input type="radio" name="scope" checked={scope === 'all'} onChange={() => chooseScope('all')} /> All events</label>
            </fieldset>
          )}
          {event?.recurring && scope === 'all' && <p role="note">{event.invite ? 'This changes all dates of the event; start and end are those of the first one. ' : ''}{MOVE_ALL_WARNING}</p>}
          {room}
          {invitation}
          {invited && <RoomList rooms={event!.resources ?? []} place={form.location} series={event!.recurring} />}
          <label htmlFor="kc-title">Title</label>
          <input id="kc-title" ref={first} value={form.title} maxLength={1000} onChange={(e) => set({ title: e.target.value })} />
          <label className="kc-check"><input type="checkbox" checked={form.allDay} onChange={(e) => set({ ...move({ allDay: e.target.checked, start: form.start.slice(0, 10) + (e.target.checked ? '' : 'T09:00') }), end: form.end.slice(0, 10) + (e.target.checked ? '' : 'T10:00') })} /> All day</label>
          <div className="kc-pair">
            <div className="field">
              <label htmlFor="kc-start">Start</label>
              <input id="kc-start" type={form.allDay ? 'date' : 'datetime-local'} value={form.start} required onChange={(e) => set(move({ start: e.target.value, allDay: form.allDay }))} />
            </div>
            <div className="field">
              <label htmlFor="kc-end">End</label>
              <input id="kc-end" type={form.allDay ? 'date' : 'datetime-local'} value={form.end} required onChange={(e) => set({ end: e.target.value })} />
            </div>
          </div>
          <label htmlFor="kc-location">Location <span className="field-optional">(optional)</span></label>
          <input id="kc-location" value={form.location} maxLength={1000} onChange={(e) => set({ location: e.target.value })} />
          {declinedPlace && (
            <p role="note" className="kc-declined-place">
              Location names {declinedPlace.name}, which is declined.{' '}
              <button type="button" className="btn-secondary btn-sm" onClick={() => set({ location: '' })}>Clear location</button>
            </p>
          )}
          {canRoom && scope === 'all' && (
            <RoomPicker
              rooms={rooms}
              onChange={(next) => {
                const added = next.find((r) => !rooms.includes(r));
                if (added?.kind === 'room' && !form.location.trim()) set({ location: [added.name, added.location].filter(Boolean).join(', ') });
                setRooms(next);
              }}
              start={form.allDay ? parseLocal(form.start.slice(0, 10)) : parseLocal(form.start)}
              end={form.allDay ? addDays(parseLocal(form.end.slice(0, 10)), 1) : parseLocal(form.end)}
              event={event}
              repeats={form.freq !== ''}
              place={form.location}
            />
          )}
          {canRoom && scope === 'this' && rooms.length > 0 && (
            <>
              <RoomList rooms={rooms} place={form.location} series />
              <p className="kc-hint">Rooms apply to all events in the series.</p>
            </>
          )}
          <label htmlFor="kc-description">Description <span className="field-optional">(optional)</span></label>
          <textarea id="kc-description" value={form.description} maxLength={65536} onChange={(e) => set({ description: e.target.value })} />
          {scope === 'all' && (files.length > 0 || drive) && (
            <>
              <h3 className="kc-label" id="kc-files">Files</h3>
              {files.length > 0 && (
                <ul className="kc-people" aria-labelledby="kc-files">
                  {files.map((f) => (
                    <li key={f.url}>
                      <a href={f.url.startsWith('https://') ? f.url : undefined} target="_blank" rel="noopener noreferrer">{f.name}</a>
                      <button type="button" className="btn-ghost btn-danger btn-sm kc-push" aria-label={`Remove ${f.name}`} onClick={() => setFiles(files.filter((x) => x !== f))}>Remove</button>
                    </li>
                  ))}
                </ul>
              )}
              {drive && files.length < 20 && (
                <>
                  <p><button type="button" className="btn-secondary" onClick={() => void addFiles()}>Add file from {names.drive}</button></p>
                  <p className="kc-hint">People outside your organisation see the file&apos;s name and link but cannot open it.</p>
                </>
              )}
            </>
          )}
          {!event && (
            <>
              <label htmlFor="kc-calendar">Calendar</label>
              <select id="kc-calendar" value={form.calendarId} required onChange={(e) => set({ calendarId: e.target.value })}>
                <CalendarOptions calendars={writable} ask={initial.calendarId ? undefined : 'Choose a calendar'} />
              </select>
            </>
          )}
          {scope === 'all' && (
            form.freq === 'custom' ? (
              <p className="kc-hint">Repeats: <span>Custom (edit on your device)</span></p>
            ) : (
              <>
                <label htmlFor="kc-repeat">Repeat</label>
                <select id="kc-repeat" value={form.freq} onChange={(e) => set({ freq: e.target.value as Freq })}>
                  {PRESETS.map((p) => <option key={p.value} value={p.value}>{p.label}</option>)}
                </select>
                {form.freq === 'weekly' && (
                  <fieldset>
                    <legend>On</legend>
                    {WEEKDAYS.map((d) => (
                      <label key={d} className="kc-check">
                        <input type="checkbox" checked={d === fixed || form.weekdays.includes(d)} disabled={d === fixed} onChange={(e) => set({ weekdays: withFixed(e.target.checked ? [...form.weekdays, d] : form.weekdays.filter((x) => x !== d)) })} /> {d}
                      </label>
                    ))}
                  </fieldset>
                )}
              </>
            )
          )}
          {scope === 'this' && event && form.freq === 'custom' && <p className="kc-hint">Repeats: <span>Custom (edit on your device)</span></p>}
          {organizes && scope === 'this' && <p className="kc-hint">To change who is invited, choose All events: guests are the same for every event.</p>}
          {organizes && scope === 'all' && (
            <>
              <label htmlFor="kc-invite">People</label>
              {people.length > 0 && (
                <ul className="kc-people">
                  {people.map((p) => (
                    <li key={p.email}>
                      <span title={p.email}>{p.email}</span> <span className="kc-hint">{answerText(p.status)}</span>
                      {statusOf(p.email)}
                      {chatButton(p.email, true)}
                      <button type="button" className={`btn-ghost btn-danger btn-sm${chatty.some((e) => sameEmail(e, p.email)) ? '' : ' kc-push'}`} aria-label={`Remove ${p.email}`} onClick={() => setPeople(people.filter((x) => x !== p))}>Remove</button>
                    </li>
                  ))}
                </ul>
              )}
              <div className="kc-invite">
                <input id="kc-invite" list="kc-invite-people" inputMode="email" autoComplete="off" placeholder="name@example.com" maxLength={320} value={invitee} onChange={(e) => setInvitee(e.target.value)} onKeyDown={(e) => { if (e.key === 'Enter') { e.preventDefault(); invite(); } }} />
                <button type="button" className="btn-secondary" onClick={invite}>Invite</button>
                <datalist id="kc-invite-people">
                  {suggestions.map((p) => <option key={p.email} value={p.email}>{statuses[p.email.toLowerCase()] ? `${p.name} · ${statusText(statuses[p.email.toLowerCase()])}` : p.name}</option>)}
                </datalist>
              </div>
              <FreeBusyStrip emails={people.map((p) => p.email)} start={form.start} end={form.end} allDay={form.allDay} />
            </>
          )}
          {G && !event && !ownCalendar && guests.length > 0 && (
            <div className="kc-late" role="note">
              <p><strong>Guests belong to an event in your own calendar.</strong> Choose one of yours, or go on without {guests.map(shownText).join(', ')}.</p>
              <button type="button" className="btn-secondary btn-sm" onClick={() => { setGuests([]); setInvitee(''); }}>Remove guests</button>
            </div>
          )}
          {canInvite && G && (scope === 'this' ? <>
            {had.length > 0 && event?.invite && <G.OneDate event={event} />}
            <p className="kc-hint">To {had.length > 0 ? 'change who is invited' : 'add guests'}, choose All events: guests are invited to every date.</p>
          </>
            : <G.People guests={guests} onChange={setGuests} address={invitee} onAddress={setInvitee} me={me} event={event} invitations={invitations} dirty={dirty || guestsChanged} onSent={setSent} onDone={onDone} />)}
          {canMeet && scope === 'all' && (
            <>
              <label className="kc-check"><input type="checkbox" role="switch" checked={meeting} onChange={(e) => setMeetingChoice(e.target.checked)} /> Video meeting</label>
              <p className="kc-hint">{guestsText(event)}</p>
            </>
          )}
          <div className="modal-actions">
            {event && <button type="button" className="btn-danger push-start" disabled={busy} onClick={remove}>{had.length > 0 ? (choose && scope === 'this' ? 'Cancel this date…' : 'Cancel event…') : 'Delete'}</button>}
            <button type="button" className="btn-secondary" onClick={onClose}>{had.length > 0 ? 'Close' : 'Cancel'}</button>
            <button type="submit" disabled={busy}>{withGuests ? 'Save…' : 'Save'}</button>
          </div>
        </form>
      )}
    </dialog>
  );
}
