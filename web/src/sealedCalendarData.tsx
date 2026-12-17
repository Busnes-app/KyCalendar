import { useState } from 'react';
import { createPortal } from 'react-dom';
import { KeyRound, Users } from 'lucide-react';
import { ApiError, type CalendarInfo, type EventInfo } from './calendarApi';
import type { CalendarData } from './calendarData';
import { personalCalendars, type PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto, type Occurrence } from './calendarWasm';
import { syncPersonalItems, type ItemSnapshot, type PersonalItem } from './personalItems';
import { Modal } from './components/ui';
import { ShareCalendar } from './pages/ShareCalendar';
import { ConfirmKeyChange } from './pages/ConfirmKeyChange';

// The same cap the calendar routes answer with, so one range never lays out without bound.
const MAX_INSTANCES = 5000;
const EXPAND_BATCH = 32;
const COLORS_KEY = 'kycalendar.calendarColors';
export const UNREADABLE_TITLE = "Can't be opened here";

/** Calendar colours are this browser's choice: the server keeps no plaintext colour. */
export function savedColors(): Record<string, string> {
  try {
    const v = JSON.parse(localStorage.getItem(COLORS_KEY) ?? '{}');
    return v && typeof v === 'object' && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v).filter((e): e is [string, string] => typeof e[1] === 'string' && /^#[0-9a-f]{6}$/i.test(e[1])))
      : {};
  } catch {
    return {};
  }
}

export function toCalendarInfo(c: PersonalCalendar, colors: Record<string, string>): CalendarInfo {
  return {
    id: c.id, name: c.name, color: colors[c.id] ?? '', description: '', kind: 'personal',
    role: c.readOnly ? 'reader' : 'owner', components: c.components,
  };
}

/** One instance as the views show it. A placeholder keeps its time (the skeleton is readable)
 * but never its content, and nothing here is editable yet. */
export function toEventInfo(calendarID: string, item: PersonalItem, o: Occurrence): EventInfo {
  const start = o.all_day ? o.first_date! : new Date(o.start_ms!).toISOString();
  const end = o.all_day ? o.end_date! : new Date(o.end_ms!).toISOString();
  return {
    calendar_id: calendarID, uid: item.wire.uid || item.name, recurrence_id: o.recurrence_id, etag: item.etag,
    title: item.unreadable ? UNREADABLE_TITLE : item.title,
    description: item.unreadable ? 'This event can\'t be opened in this browser. It may have been added by another app; it stays as it is.' : item.notes,
    start, end, series_start: start, series_end: end, all_day: o.all_day, recurring: !!o.recurrence_id, repeat: { freq: '' },
    floating: o.floating, unknown_zone: o.unknown_zone, partial: o.partial, editable: false,
  };
}

// One source per session, so the cache outlives the page's remounts (another tab, Settings).
const sources = new WeakMap<CalendarSession, CalendarData>();

/** The session's hosted calendar source, made once. */
export function sealedCalendarDataFor(session: CalendarSession): CalendarData {
  let data = sources.get(session);
  if (!data) sources.set(session, (data = sealedCalendarData(session)));
  return data;
}

/** The hosted calendar: sealed personal collections opened in this browser. Items are cached per
 * collection and brought up to date through its change list, so paging a view fetches only what
 * changed; the cache dies with the session. */
export function sealedCalendarData(session: CalendarSession): CalendarData {
  const signal = session.lifetime.signal;
  let collections: PersonalCalendar[] = [];
  // The newest sync per collection (queued one after another) and the last one that succeeded.
  const syncs = new Map<string, Promise<unknown>>();
  const good = new Map<string, ItemSnapshot>();
  const find = (id: string) => collections.find((c) => c.id === id);

  // One sync per collection at a time, each from the last good snapshot, so a failed sync costs
  // only itself: the next one still applies a delta.
  function sync(calendar: PersonalCalendar): Promise<ItemSnapshot> {
    const queued = syncs.get(calendar.id)?.catch(() => undefined) ?? Promise.resolve();
    const next = queued.then(async () => {
      const snapshot = await syncPersonalItems(calendar, session, signal, good.get(calendar.id));
      good.set(calendar.id, snapshot);
      return snapshot;
    });
    syncs.set(calendar.id, next);
    return next;
  }

  function RowActions({ calendar }: { calendar: CalendarInfo; onChanged: () => void }) {
    const [open, setOpen] = useState(false);
    const c = find(calendar.id);
    if (!c || c.unreadable || c.readOnly) return null;
    return (
      <>
        <button type="button" className="btn-ghost kc-icon" aria-label={`Share ${calendar.name}`} title="Share" onClick={() => setOpen(true)}>
          <Users size={14} aria-hidden="true" />
        </button>
        {open && createPortal(
          <Modal title={`Share ${calendar.name}`} closable onClose={() => setOpen(false)}>
            <ShareCalendar calendar={c} session={session} />
          </Modal>,
          document.body,
        )}
      </>
    );
  }

  // A collection this browser can't open says so; one kept closed by a member's unconfirmed key
  // change offers the confirmation (the owner compares the new safety number first).
  function RowNote({ calendar, onChanged }: { calendar: CalendarInfo; onChanged: () => void }) {
    const [open, setOpen] = useState(false);
    const c = find(calendar.id);
    if (!c?.unreadable) return null;
    const changed = c.changedMembers ?? [];
    if (changed.length === 0) return <div className="kc-sub"><span role="status">Can't be opened here right now. Nothing in it was changed.</span></div>;
    return (
      <div className="kc-sub">
        <span role="status">Closed until you confirm a member's new key.</span>
        <div className="kc-actions">
          <button type="button" className="btn-secondary btn-sm" onClick={() => setOpen(true)}>
            <KeyRound size={12} aria-hidden="true" />
            Review key change
          </button>
        </div>
        {open && createPortal(
          <Modal title="A member's key changed" closable onClose={() => setOpen(false)}>
            {changed.map((m) => (
              <ConfirmKeyChange key={m.account} session={session} member={m.account} head={m.head} name={m.email || m.account}
                safetyNumber={m.safetyNumber} onConfirmed={() => { setOpen(false); onChanged(); }} />
            ))}
          </Modal>,
          document.body,
        )}
      </div>
    );
  }

  return {
    async listCalendars() {
      // The default calendar lists first, so it shows the accent like a self-hosted default.
      const rows = await personalCalendars(signal, () => session.guard());
      const first = session.identity?.defaultCalendarID;
      collections = [...rows.filter((c) => c.id === first), ...rows.filter((c) => c.id !== first)];
      const colors = savedColors();
      return collections.map((c) => toCalendarInfo(c, colors));
    },
    async listEvents(start, end, tz, ids) {
      const out: EventInfo[] = [];
      let laidOut = 0, failed = 0;
      for (const id of ids) {
        const c = find(id);
        if (!c || c.unreadable || !c.components.includes('VEVENT')) continue;
        const { items } = await sync(c);
        const events = [...items.values()].filter((item) => item.wire.component === 'VEVENT' && item.wire.skeleton);
        // Each Wasm call waits on the browser's service-worker check, so a batch overlaps those
        // waits; results still land in item order.
        for (let i = 0; i < events.length; i += EXPAND_BATCH) {
          const batch = events.slice(i, i + EXPAND_BATCH);
          // A skeleton that doesn't lay out (a damaged record) has no time to show it at.
          const expanded = await Promise.all(batch.map((item) => calendarCrypto.expandSkeleton(item.wire.skeleton, start, end, tz)
            .then((o) => { laidOut++; return o; }, () => { failed++; return []; })));
          batch.forEach((item, k) => { for (const o of expanded[k]) out.push(toEventInfo(c.id, item, o)); });
          if (out.length > MAX_INSTANCES) throw new ApiError(422, 'too_many_instances', 'Too many events in this range; choose a shorter range');
        }
      }
      // When nothing lays out the fault is not one record's (the zone, the engine): say so rather
      // than show an empty calendar.
      if (failed > 0 && laidOut === 0) throw new ApiError(0, 'layout_failed', "Events couldn't be shown in this browser. Reload the page to try again.");
      await session.guard();
      return out;
    },
    // Tasks on sealed lists come with the Tasks page.
    listTasks: async () => [],
    tasksPage: false,
    RowActions,
    RowNote,
  };
}
