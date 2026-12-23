import React, { useEffect, useState } from 'react';
import { AlertCircle, CalendarCheck } from 'lucide-react';
import { ThemeSwitcher } from '../components/ThemeSwitcher';
import { JSON_HEADERS, failure, send } from '../admin';
import { ensureCSRF } from '../api';
import { LegalFooter } from '../components/LegalFooter';
import { ZoneNotice } from '../components/ZoneNotice';

export interface Slot {
  start: string;
  end: string;
}

interface Page {
  host: string;
  title: string;
  duration_min: number;
  slots: Slot[];
  // Hosted only: what the browser seals the visitor's details to (EE14).
  seal?: unknown;
}

interface Booking {
  status: 'held' | 'confirmed' | 'expired' | 'cancelled';
  host: string;
  title: string;
  start: string;
  end: string;
  slots?: Slot[];
  // Hosted manage only: the booker copy and where to re-seal its mail.
  org_id?: string;
  cell?: string;
  copy?: string;
}

const visitorZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
const dayLabel = (iso: string) => new Date(iso).toLocaleDateString(undefined, { weekday: 'long', day: 'numeric', month: 'long' });
const timeLabel = (iso: string) => new Date(iso).toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
const whenLabel = (s: Slot) => `${dayLabel(s.start)}, ${timeLabel(s.start)} – ${timeLabel(s.end)}`;

// A visitor opening a mailed link has no CSRF token yet: fetch one first.
const post = async (path: string, body: unknown) => {
  await ensureCSRF().catch(() => {});
  return send(path, { method: 'POST', headers: JSON_HEADERS, body: JSON.stringify(body) });
};

/** The link's ID and token, from its fragment: the server never sees them in a URL. A hosted
 * manage link adds the copy key, which never leaves the browser. */
export function linkFromHash(hash: string): { id: string; token: string; copyKey?: string } | null {
  const m = /^#([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{32})\.([0-9a-f]{64})(?:\.([A-Za-z0-9_-]{43}))?$/.exec(hash);
  return m ? { id: m[1], token: m[2], ...(m[3] ? { copyKey: m[3] } : {}) } : null;
}

/** The fields a request may carry: never the copy key. */
const credentials = (link: { id: string; token: string }) => ({ id: link.id, token: link.token });

/** Slots grouped by the visitor's local day, in order. */
export function byDay(slots: Slot[]): [string, Slot[]][] {
  const days = new Map<string, Slot[]>();
  for (const s of slots) {
    const d = dayLabel(s.start);
    days.set(d, [...(days.get(d) ?? []), s]);
  }
  return [...days.entries()];
}

function Shell({ children }: { children: React.ReactNode }) {
  return (
    <main className="ky-auth auth-page book-public">
      <div className="ky-auth-theme">
        <ThemeSwitcher />
      </div>
      <div className="ky-auth-body">{children}</div>
      <LegalFooter />
    </main>
  );
}

function Head({ title, host, sub }: { title: string; host: string; sub?: string }) {
  return (
    <div className="ky-auth-brand">
      <h1>{title}</h1>
      <p>with {host}{sub ? ` · ${sub}` : ''}</p>
    </div>
  );
}

function Problem({ text }: { text: string }) {
  return (
    <div role="alert" className="alert alert-error auth-error">
      <AlertCircle size={16} aria-hidden="true" />
      <span>{text}</span>
    </div>
  );
}

/** Day buttons, then the chosen day's times: one day at a time keeps a month of slots short. */
function SlotPicker({ slots, onPick }: { slots: Slot[]; onPick: (s: Slot) => void }) {
  const days = byDay(slots);
  const [open, setOpen] = useState(0);
  if (!days.length) return <p className="field-hint">No free times in the coming weeks. Try again later.</p>;
  const [day, list] = days[Math.min(open, days.length - 1)];
  return (
    <div className="book-days">
      <ZoneNotice />
      <p className="field-hint">Times are in your time zone, {visitorZone()}.</p>
      <div className="book-dayrow" role="group" aria-label="Days with free times">
        {days.map(([d], i) => (
          <button key={d} type="button" className="btn-secondary btn-sm" aria-pressed={d === day} onClick={() => setOpen(i)}>
            {new Date(days[i][1][0].start).toLocaleDateString(undefined, { weekday: 'short', day: 'numeric', month: 'short' })}
          </button>
        ))}
      </div>
      <section aria-label={day}>
        <h2>{day}</h2>
        <div className="book-slots">
          {list.map((s) => (
            <button key={s.start} type="button" className="btn-secondary btn-sm" onClick={() => onPick(s)}>{timeLabel(s.start)}</button>
          ))}
        </div>
      </section>
    </div>
  );
}

function Book({ slug }: { slug: string }) {
  const [page, setPage] = useState<Page | null>(null);
  const [error, setError] = useState('');
  const [slot, setSlot] = useState<Slot | null>(null);
  const [name, setName] = useState('');
  const [email, setEmail] = useState('');
  const [note, setNote] = useState('');
  const [busy, setBusy] = useState(false);
  const [sent, setSent] = useState('');
  const [manageLink, setManageLink] = useState('');

  const load = async () => {
    const res = await send(`/api/book/${encodeURIComponent(slug)}`);
    const p = res?.ok ? await res.json().catch(() => null) : null;
    if (p && Array.isArray(p.slots)) setPage(p);
    else setError(res?.status === 404 ? 'This booking page does not exist or is turned off.' : (await failure(res)).error ?? 'This page cannot load right now.');
  };
  useEffect(() => { void load(); }, [slug]);

  const hold = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!slot) return;
    setBusy(true);
    setError('');
    let body: unknown = { start: slot.start, name, email, note };
    let link = '';
    if (page?.seal) {
      // Hosted: name and note are sealed here; the server gets only ciphertext and the email.
      try {
        const { bookingCrypto } = await import('../calendarWasm');
        const sealed = await bookingCrypto.prepare({ seal: page.seal, start: slot.start, durationMinutes: page.duration_min, email, name, note });
        if ('unavailable' in sealed) throw new Error('unavailable');
        body = JSON.parse(sealed.hold);
        link = sealed.link;
      } catch (e) {
        setBusy(false);
        setError(e instanceof Error && e.message === 'unavailable' ? 'Booking from this page is not available yet.' : 'Your details could not be prepared. Try again.');
        return;
      }
    }
    const res = await post(`/api/book/${encodeURIComponent(slug)}/hold`, body);
    setBusy(false);
    if (res?.ok) {
      setSent(email);
      setManageLink(link);
      return;
    }
    const f = await failure(res);
    setError(f.error ?? 'The time could not be held. Try again.');
    if (f.code === 'slot_unavailable') {
      setSlot(null);
      void load();
    }
  };

  if (!page) return error ? <Problem text={error} /> : <p className="field-hint">Loading…</p>;
  return (
    <>
      <Head title={page.title} host={page.host} sub={`${page.duration_min} minutes`} />
      <div className="ky-auth-card">
        {sent ? (
          <div role="status" className="book-done">
            <CalendarCheck size={20} aria-hidden="true" />
            <h2>Check your email</h2>
            <p>We sent a link to {sent}. Open it within 15 minutes to confirm {slot && whenLabel(slot)}. Until then the time is held for you.</p>
            {manageLink && <p>To change or cancel later, keep this link: <a href={manageLink}>manage your booking</a>.</p>}
          </div>
        ) : slot ? (
          <form onSubmit={hold}>
            <h2>{whenLabel(slot)}</h2>
            {error && <Problem text={error} />}
            <div className="ky-auth-field">
              <label htmlFor="book-name">Your name</label>
              <input id="book-name" required maxLength={100} autoComplete="name" value={name} onChange={(e) => setName(e.target.value)} />
            </div>
            <div className="ky-auth-field">
              <label htmlFor="book-email">Your email</label>
              <input id="book-email" type="email" required maxLength={254} autoComplete="email" value={email} onChange={(e) => setEmail(e.target.value)} />
            </div>
            <div className="field">
              <label htmlFor="book-note">Anything to add? <span className="field-optional">(optional)</span></label>
              <textarea id="book-note" rows={3} maxLength={1000} value={note} onChange={(e) => setNote(e.target.value)} />
            </div>
            <p className="field-hint">We email you a link to confirm. Nothing is booked until you do.</p>
            {page.seal !== undefined && <p className="field-hint">Your name and note are encrypted in your browser before they are sent. This protects them if stored data is stolen; it does not protect them from a compromised server.</p>}
            <div className="form-actions">
              <button type="submit" disabled={busy}>Hold this time</button>
              <button type="button" className="btn-secondary" onClick={() => { setSlot(null); setError(''); }}>Back</button>
            </div>
          </form>
        ) : (
          <>
            {error && <Problem text={error} />}
            <SlotPicker slots={page.slots} onPick={setSlot} />
          </>
        )}
      </div>
    </>
  );
}

/** Loads the booking behind a mailed link. */
function useLinked(route: string) {
  const link = linkFromHash(location.hash);
  const [b, setB] = useState<Booking | null>(null);
  const [error, setError] = useState(link ? '' : 'This link is incomplete. Open it straight from the email.');
  const load = async () => {
    if (!link) return;
    const res = await post(route, credentials(link));
    const v = res?.ok ? await res.json().catch(() => null) : null;
    if (v?.status) setB(v);
    else setError((await failure(res)).error ?? 'This link cannot be opened right now.');
  };
  useEffect(() => { void load(); }, []);
  return { link, b, setB, error, setError, load };
}

function Confirm() {
  const { link, b, setB, error, setError } = useLinked('/api/book/confirm/view');
  const [busy, setBusy] = useState(false);
  const confirm = async () => {
    setBusy(true);
    const res = await post('/api/book/confirm', link && credentials(link));
    setBusy(false);
    const v = res?.ok ? await res.json().catch(() => null) : null;
    if (v?.status) setB(v);
    else setError((await failure(res)).error ?? 'The booking could not be confirmed. Try again.');
  };
  if (!b) return error ? <Problem text={error} /> : <p className="field-hint">Loading…</p>;
  return (
    <>
      <Head title={b.title} host={b.host} />
      <div className="ky-auth-card">
        <h2>{whenLabel(b)}</h2>
        {error && <Problem text={error} />}
        {b.status === 'held' && (
          <>
            <p>Confirm to book this time. You will get an invitation for your calendar.</p>
            <div className="form-actions">
              <button type="button" disabled={busy} onClick={() => void confirm()}>Confirm booking</button>
            </div>
          </>
        )}
        {b.status === 'confirmed' && <p role="status">Booked. Your invitation is on its way; it has a link to cancel or change the time.</p>}
        {b.status === 'expired' && <p role="alert">This hold has expired and the time was released. Book again from the booking page.</p>}
      </div>
    </>
  );
}

function Manage() {
  const { link, b, setB, error, setError } = useLinked('/api/book/manage');
  const [moving, setMoving] = useState(false);
  const [busy, setBusy] = useState(false);
  const act = async (path: string, extra: object = {}) => {
    if (!link) return;
    setBusy(true);
    setError('');
    let sealed = {};
    if (b?.copy !== undefined) {
      // Hosted: re-seal the booker copy for KyPost here. The copy key stays in the fragment.
      try {
        const { bookingCrypto } = await import('../calendarWasm');
        const r = await bookingCrypto.remail({ org: b.org_id, cell: b.cell, link: location.origin + location.pathname + location.hash, copy: b.copy });
        if ('unavailable' in r) throw new Error('unavailable');
        sealed = r;
      } catch {
        setBusy(false);
        setError('This booking cannot be changed from here right now.');
        return;
      }
    }
    const res = await post(path, { ...credentials(link), ...extra, ...sealed });
    setBusy(false);
    const v = res?.ok ? await res.json().catch(() => null) : null;
    if (v?.status) {
      // A reschedule's reply has no booker copy: keep it for the next change.
      setB((prev) => ({ ...prev, ...v, slots: prev?.slots }));
      setMoving(false);
    } else setError((await failure(res)).error ?? 'That did not work. Try again.');
  };
  if (!b) return error ? <Problem text={error} /> : <p className="field-hint">Loading…</p>;
  return (
    <>
      <Head title={b.title} host={b.host} />
      <div className="ky-auth-card">
        <h2>{whenLabel(b)}</h2>
        {error && <Problem text={error} />}
        {b.status === 'cancelled' && <p role="status">This booking is cancelled.</p>}
        {b.status === 'confirmed' && !moving && (
          <div className="form-actions">
            <button type="button" className="btn-secondary" disabled={busy} onClick={() => setMoving(true)}>Choose another time</button>
            <button
              type="button"
              className="btn-danger"
              disabled={busy}
              onClick={() => { if (window.confirm('Cancel this booking?')) void act('/api/book/manage/cancel'); }}
            >
              Cancel booking
            </button>
          </div>
        )}
        {b.status === 'confirmed' && moving && (
          <>
            <SlotPicker slots={b.slots ?? []} onPick={(s) => void act('/api/book/manage/reschedule', { start: s.start })} />
            <div className="form-actions">
              <button type="button" className="btn-secondary" onClick={() => setMoving(false)}>Keep this time</button>
            </div>
          </>
        )}
      </div>
    </>
  );
}

/** The public booking pages: /book/<slug>, /book/c (confirm) and /book/m (manage). No sign-in. */
export function BookingPublic({ path }: { path: string }) {
  const slug = path.slice('/book/'.length);
  return <Shell>{slug === 'c' ? <Confirm /> : slug === 'm' ? <Manage /> : <Book slug={slug} />}</Shell>;
}
