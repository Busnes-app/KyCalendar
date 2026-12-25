import { Fragment, useEffect, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { CalendarPlus, Pencil, Plus, RefreshCw, Rss, Trash2, Upload } from 'lucide-react';
import { calendarColors, nextColor } from '../calendarColors';
import { MoreMenu } from './MoreMenu';
import { Modal } from './ui';
import {
  ApiError, HOLDS, MAX_IMPORT_BYTES, browserDateOrder, browserZone, canAddEvents, holdsOf, type CalendarInfo, type Holds, type ImportResult,
} from '../calendarApi';
import { CalendarOptions } from './CalendarOptions';
import { names } from '../brand';
import { useCalendarData } from '../calendarData';

interface Props {
  calendars: CalendarInfo[];
  hidden: Set<string>;
  onToggle: (id: string) => void;
  onChanged: () => void;
}

const canManage = (c: CalendarInfo) => c.role === 'owner' || c.role === 'manager';

const rtf = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });
export function ago(iso: string, now = Date.now()): string {
  const s = Math.round((Date.parse(iso) - now) / 1000);
  for (const [unit, size] of [['day', 86_400], ['hour', 3_600], ['minute', 60]] as const) {
    if (Math.abs(s) >= size) return rtf.format(Math.round(s / size), unit);
  }
  return 'just now';
}

// SubscriptionForm subscribes to an ICS link, or replaces the link of `calendar`.
function SubscriptionForm({ calendar, color, onSaved, onCancel }: { calendar?: CalendarInfo; color: string; onSaved: () => void; onCancel: () => void }) {
  const data = useCalendarData();
  const [form, setForm] = useState({ url: '', name: '', color });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const id = calendar ? `link-${calendar.id}` : 'kc-sub';
  const ref = useRef<HTMLFormElement>(null);
  // Its trigger disappears when it opens: take focus, and show the form from its heading down.
  useEffect(() => {
    ref.current?.querySelector('input')?.focus({ preventScroll: true });
    ref.current?.scrollIntoView({ block: 'nearest' });
  }, []);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setError(null);
    setBusy(true);
    try {
      await (calendar ? data.updateSubscriptionLink!(calendar.id, form.url) : data.subscribeCalendar!(form.url, form.name, form.color));
      onSaved();
    } catch (err) {
      setError(err instanceof Error && err.message ? err.message : 'Could not load the link');
    } finally {
      setBusy(false);
    }
  }

  return (
    <form ref={ref} className={calendar ? 'kc-form kc-cal-edit' : 'kc-form'} aria-label={calendar ? `Change link of ${calendar.name}` : 'Subscribe to a calendar'} onSubmit={submit}>
      {error && <p role="alert">{error}</p>}
      <label htmlFor={`${id}-url`}>Link</label>
      <input id={`${id}-url`} type="url" placeholder="https:// or webcal://" value={form.url} required onChange={(e) => setForm({ ...form, url: e.target.value })} />
      {!calendar && (
        <>
          <p className="kc-hint">In Outlook: Settings → Calendar → Shared calendars → Publish a calendar, choose “Can view all details”, then copy the ICS link.</p>
          <label htmlFor={`${id}-name`}>Name</label>
          <input id={`${id}-name`} value={form.name} maxLength={255} required onChange={(e) => setForm({ ...form, name: e.target.value })} />
          <label htmlFor={`${id}-color`}>Colour</label>
          <input id={`${id}-color`} type="color" value={form.color} onChange={(e) => setForm({ ...form, color: e.target.value })} />
        </>
      )}
      <p className="kc-hint">{data.subscriptionHint ?? `Anyone with the link can read this calendar. Events are read-only here, and anything you connect to ${names.calendar}, your AI agent included, can see them.`}</p>
      {calendar ? (
        <div className="kc-actions">
          <button type="submit" className="btn-sm" disabled={busy}>Save link</button>
          <button type="button" className="btn-ghost btn-sm" onClick={onCancel}>Cancel</button>
        </div>
      ) : (
        <div className="modal-actions">
          <button type="button" className="btn-secondary" onClick={onCancel}>Cancel</button>
          <button type="submit" disabled={busy}>Subscribe</button>
        </div>
      )}
    </form>
  );
}

const NEW = 'new';

// ImportForm adds the events of an Outlook or Google Calendar CSV to a calendar the user can add
// events to, or to a new one. A new calendar whose import fails is deleted again.
function ImportForm({ calendars, color, onImported, onClose }: { calendars: CalendarInfo[]; color: string; onImported: () => void; onClose: () => void }) {
  const data = useCalendarData();
  const targets = calendars.filter(canAddEvents);
  const [file, setFile] = useState<File | null>(null);
  const [target, setTarget] = useState(targets.find((c) => c.shared_by === undefined)?.id ?? NEW);
  const [form, setForm] = useState({ name: '', color });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<ImportResult | null>(null);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    if (!file) return;
    if (file.size > MAX_IMPORT_BYTES) {
      setError('The file is too large; the limit is 1 MiB.');
      return;
    }
    setError(null);
    setBusy(true);
    let created: CalendarInfo | null = null;
    try {
      if (target === NEW) {
        await data.checkImport?.(file, browserZone(), browserDateOrder());
        created = await data.createCalendar!({ name: form.name, color: form.color, components: HOLDS.events.components });
      }
      setResult(await data.importCSV!(created?.id ?? target, file, browserZone(), browserDateOrder()));
      onImported();
    } catch (err) {
      // Only a refusal (4xx) imported nothing. With no answer, or a 5xx from a proxy, the server
      // may have imported the file, so the new calendar stays.
      const refused = err instanceof ApiError && err.status >= 400 && err.status < 500;
      if (created && refused && data.deleteCalendar) await data.deleteCalendar(created.id).catch(() => undefined);
      if (created && (!refused || !data.deleteCalendar)) {
        onImported();
        setError(`The import may have finished. Check the calendar “${created.name}” before importing again.`);
      } else {
        setError(err instanceof Error && err.message ? err.message : 'Could not import the file');
      }
    } finally {
      setBusy(false);
    }
  }

  if (result) {
    const more = result.skipped_count - result.skipped.length;
    return (
      <div className="form">
        <div role="status">
          <p>
            Imported {result.imported} {result.imported === 1 ? 'event' : 'events'}.
            {result.duplicates > 0 && ` ${result.duplicates} already there.`}
            {result.skipped_count > 0 && ` ${result.skipped_count} ${result.skipped_count === 1 ? 'row' : 'rows'} skipped.`}
          </p>
          {result.skipped.length > 0 && (
            <ul className="kc-hint kc-skips">
              {result.skipped.map((s) => <li key={s.row}>Row {s.row}: {s.reason}</li>)}
              {more > 0 && <li>…and {more} more</li>}
            </ul>
          )}
        </div>
        {result.stopped && <p role="alert">{result.stopped}</p>}
        <div className="modal-actions">
          <button type="button" onClick={onClose}>Done</button>
        </div>
      </div>
    );
  }

  return (
    <form className="form" onSubmit={submit}>
      {error && <p role="alert">{error}</p>}
      <div className="field">
        <label htmlFor="kc-import-file">File</label>
        <input
          id="kc-import-file"
          type="file"
          accept={data.importsICS ? '.csv,text/csv,.ics,text/calendar' : '.csv,text/csv'}
          onChange={(e) => {
            const f = e.target.files?.[0] ?? null;
            setFile(f);
            if (f && !form.name) setForm({ ...form, name: f.name.replace(/\.(csv|ics)$/i, '').slice(0, 255) });
          }}
        />
        <p className="kc-hint">
          An Outlook export (File → Open &amp; Export → Import/Export → Export to a file → Comma Separated Values) or a CSV in Google Calendar's import format{data.importsICS && ', or an .ics calendar file'}, up to 1 MiB. Times are read in your time zone; rows already imported are skipped.
          {data.importsICS && ' The file is read in this browser; each event is encrypted before it is saved.'}
        </p>
      </div>
      <div className="field">
        <label htmlFor="kc-import-target">Add to</label>
        <select id="kc-import-target" value={target} onChange={(e) => setTarget(e.target.value)}>
          <CalendarOptions calendars={targets} />
          <option value={NEW}>New calendar…</option>
        </select>
      </div>
      {target === NEW && (
        <>
          <div className="field">
            <label htmlFor="kc-import-name">Name</label>
            <input id="kc-import-name" value={form.name} maxLength={255} required onChange={(e) => setForm({ ...form, name: e.target.value })} />
          </div>
          <div className="field">
            <label htmlFor="kc-import-color">Colour</label>
            <input id="kc-import-color" type="color" value={form.color} onChange={(e) => setForm({ ...form, color: e.target.value })} />
          </div>
        </>
      )}
      <div className="modal-actions">
        <button type="button" className="btn-secondary" onClick={onClose}>Cancel</button>
        <button type="submit" disabled={busy || !file}>{busy ? 'Importing…' : 'Import'}</button>
      </div>
    </form>
  );
}

export function CalendarSidebar({ calendars, hidden, onToggle, onChanged }: Props) {
  const data = useCalendarData();
  const { RowActions, RowNote, SharedNote } = data;
  const [name, setName] = useState('');
  const [holds, setHolds] = useState<Holds>('events');
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<string | null>(null);
  const [draft, setDraft] = useState({ name: '', color: '' });
  const [error, setError] = useState<string | null>(null);
  const [subscribing, setSubscribing] = useState(false);
  const [relinking, setRelinking] = useState<string | null>(null);
  const [importing, setImporting] = useState(false);
  const addTrigger = useRef<HTMLButtonElement>(null);
  const colors = calendarColors(calendars);
  const colorOf = (c: CalendarInfo) => colors.get(c.id) ?? 'var(--ky-accent)';
  // A new calendar takes a colour none of the visible ones use.
  const fresh = () => nextColor([...colors.values()]);

  async function run(action: () => Promise<unknown>, failure: string) {
    setError(null);
    try {
      await action();
      setError(null);
      onChanged();
      return true;
    } catch (e) {
      setError(e instanceof Error && e.message ? e.message : failure);
      return false;
    }
  }

  // Closing any create dialog returns focus to the + that opened its menu, after the native
  // dialog's own close has restored focus to the (now hidden) menu item. The Modal closes in its
  // effect cleanup, which React runs before this effect in the same commit, so focus is back
  // before the next key press; waiting a frame let an early Escape miss the phone list.
  const [refocusing, setRefocusing] = useState(0);
  const refocus = () => setRefocusing((n) => n + 1);
  useEffect(() => { if (refocusing) addTrigger.current?.focus(); }, [refocusing]);
  const closeAdd = () => { setAdding(false); setName(''); refocus(); };
  const closeSubscribe = () => { setSubscribing(false); refocus(); };
  const closeImport = () => { setImporting(false); refocus(); };

  return (
    <aside className="kc-sidebar" aria-label="Calendars">
      <div className="kc-sidebar-head">
        <h2>Calendars</h2>
        {(data.createCalendar || data.subscribeCalendar) && <MoreMenu label="Add a calendar" icon={Plus} triggerRef={addTrigger}>
          {(close) => (
            <>
              {data.createCalendar && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); setAdding(true); }}>
                <CalendarPlus size={16} aria-hidden="true" />
                New calendar
              </button>}
              {data.subscribeCalendar && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); setSubscribing(true); }}>
                <Rss size={16} aria-hidden="true" />
                Subscribe to a calendar
              </button>}
              {data.importCSV && data.createCalendar && <button type="button" role="menuitem" className="app-menu-item" onClick={() => { close(); setImporting(true); }}>
                <Upload size={16} aria-hidden="true" />
                {data.importsICS ? 'Import a file' : 'Import a CSV file'}
              </button>}
            </>
          )}
        </MoreMenu>}
      </div>
      {error && !adding && <p role="alert">{error}</p>}
      {[calendars.filter((c) => c.shared_by === undefined), calendars.filter((c) => c.shared_by !== undefined)].map((group, shared) => (shared === 0 || group.length > 0) && <Fragment key={shared}>
      {shared === 1 && <h3 className="kc-group" id="kc-shared">Shared with you</h3>}
      <ul aria-labelledby={shared === 1 ? 'kc-shared' : undefined}>
        {group.map((c) => (
          <li key={c.id}>
            <div className="kc-cal-row">
              <label className="kc-cal-name">
                <input type="checkbox" aria-label={`Show ${c.name}`} checked={!hidden.has(c.id)} onChange={() => onToggle(c.id)} />
                <span className="kc-swatch" style={{ background: colorOf(c) }} aria-hidden="true" />
                <span title={c.name}><bdi>{c.name}</bdi></span>
              </label>
              <span className="kc-cal-actions">
                {RowActions && <RowActions calendar={c} onChanged={onChanged} />}
                {canManage(c) && data.patchCalendar && editing !== c.id && (
                  <button type="button" className="btn-ghost kc-icon" aria-label={`Edit ${c.name}`} title="Edit" onClick={() => { setEditing(c.id); setRelinking(null); setDraft({ name: c.name, color: colorOf(c) }); }}>
                    <Pencil size={14} aria-hidden="true" />
                  </button>
                )}
                {c.kind === 'personal' && c.role === 'owner' && data.deleteCalendar && (
                  <button
                    type="button"
                    className="btn-ghost btn-danger kc-icon"
                    aria-label={`Delete ${c.name}`}
                    title="Delete"
                    onClick={() => window.confirm(`Delete ${c.name} and every event in it?`) && void run(() => data.deleteCalendar!(c.id), 'Could not delete the calendar')}
                  >
                    <Trash2 size={14} aria-hidden="true" />
                  </button>
                )}
                {c.subscription && !data.deleteCalendar && data.unsubscribeCalendar && (
                  <button
                    type="button"
                    className="btn-ghost btn-danger kc-icon"
                    aria-label={`Unsubscribe from ${c.name}`}
                    title="Unsubscribe"
                    onClick={() => window.confirm(`Unsubscribe from ${c.name}? The calendar and its events are removed here. Its publisher keeps the original.`)
                      && void run(() => data.unsubscribeCalendar!(c.id), 'Could not unsubscribe')}
                  >
                    <Trash2 size={14} aria-hidden="true" />
                  </button>
                )}
              </span>
            </div>
            {!c.components.includes('VEVENT') && data.tasksPage && <div className="kc-sub"><a href="#/tasks">Tasks · open in Tasks</a></div>}
            {RowNote && <RowNote calendar={c} onChanged={onChanged} />}
            {c.subscription?.error && editing !== c.id && <div className="kc-sub"><span role="alert">{c.subscription.error}</span></div>}
            {editing === c.id && (
              <div className="kc-cal-edit">
                {c.subscription && (
                  <div className="kc-sub">
                    <span>Subscribed · {c.subscription.host}</span>
                    <span>{c.subscription.refreshed_at ? `Updated ${ago(c.subscription.refreshed_at)}` : 'Not yet updated'}</span>
                    {c.subscription.error && <span role="alert">{c.subscription.error}</span>}
                    {relinking !== c.id && (
                      <div className="kc-actions">
                        <button
                          type="button"
                          className="btn-secondary btn-sm"
                          aria-label={`Refresh ${c.name}`}
                          onClick={() => void run(() => data.refreshSubscription!(c.id).catch((e) => {
                            throw e instanceof ApiError && e.status === 429 ? new Error(`${c.name} was refreshed less than a minute ago; try again shortly.`) : e;
                          }), 'Could not refresh the calendar')}
                        >
                          <RefreshCw size={12} aria-hidden="true" />
                          Refresh
                        </button>
                        <button type="button" className="btn-ghost btn-sm" aria-label={`Change link of ${c.name}`} onClick={() => setRelinking(c.id)}>Change link</button>
                      </div>
                    )}
                  </div>
                )}
                {relinking === c.id && (
                  <SubscriptionForm calendar={c} color={colorOf(c)} onSaved={() => { setRelinking(null); onChanged(); }} onCancel={() => setRelinking(null)} />
                )}
                <form
                  className="kc-form"
                  onSubmit={async (e) => {
                    e.preventDefault();
                    // An unchanged colour is not sent, so a calendar keeps whatever it had stored.
                    if (await run(() => data.patchCalendar!(c.id, draft.color === colorOf(c) ? { name: draft.name } : draft), 'Could not save the calendar')) setEditing(null);
                  }}
                >
                  <label htmlFor={`name-${c.id}`}>Name</label>
                  <input id={`name-${c.id}`} value={draft.name} maxLength={255} required autoFocus onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
                  <label htmlFor={`color-${c.id}`}>Colour</label>
                  <input id={`color-${c.id}`} type="color" value={draft.color} onChange={(e) => setDraft({ ...draft, color: e.target.value })} />
                  <div className="kc-actions">
                    <button type="submit" className="btn-sm">Save</button>
                    <button type="button" className="btn-ghost btn-sm" onClick={() => setEditing(null)}>Cancel</button>
                  </div>
                </form>
              </div>
            )}
          </li>
        ))}
      </ul>
      </Fragment>)}
      {SharedNote && <SharedNote />}
      {/* Create dialogs render on the body: the list may sit in a closed phone disclosure. */}
      {adding && createPortal(
        <Modal title="New calendar" onClose={closeAdd}>
          <form
            className="form"
            onSubmit={async (e) => {
              e.preventDefault();
              if (await run(() => data.createCalendar!({ name, components: HOLDS[holds].components, color: fresh() }), 'Could not create the calendar')) closeAdd();
            }}
          >
            {error && <p role="alert">{error}</p>}
            <div className="field">
              <label htmlFor="kc-new-calendar">Name</label>
              <input id="kc-new-calendar" value={name} maxLength={255} required autoFocus onChange={(e) => setName(e.target.value)} />
            </div>
            <div className="field">
              <label htmlFor="kc-new-holds">Holds</label>
              <select id="kc-new-holds" value={holds} onChange={(e) => setHolds(holdsOf(e.target.value))}>
                {data.holds.map((k) => <option key={k} value={k}>{HOLDS[k].label}</option>)}
              </select>
            </div>
            <div className="modal-actions">
              <button type="button" className="btn-secondary" onClick={closeAdd}>Cancel</button>
              <button type="submit">Add calendar</button>
            </div>
          </form>
        </Modal>,
        document.body,
      )}
      {subscribing && createPortal(
        <Modal title="Subscribe to a calendar" onClose={closeSubscribe}>
          <SubscriptionForm color={fresh()} onSaved={() => { setSubscribing(false); onChanged(); refocus(); }} onCancel={closeSubscribe} />
        </Modal>,
        document.body,
      )}
      {importing && createPortal(
        <Modal title={data.importsICS ? 'Import a file' : 'Import a CSV file'} onClose={closeImport}>
          <ImportForm calendars={calendars} color={fresh()} onImported={onChanged} onClose={closeImport} />
        </Modal>,
        document.body,
      )}
    </aside>
  );
}
