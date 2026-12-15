import { secureFetch } from './api';
import type { ItemKind, PersonalCalendar } from './calendarAccount';
import type { CalendarSession } from './calendarSession';
import { calendarCrypto } from './calendarWasm';

type ItemWire = { uid: string; component: ItemKind; skeleton: string; sealed: string };
export type PersonalItem = {
  name: string; etag: string; partsVersion: number; wire: ItemWire;
  title: string; notes: string; date: string;
  // Set when this browser cannot open the item (a server-added part, an older key, or a
  // damaged record). It is shown as a placeholder and never edited here.
  unreadable?: true;
};
export type ItemDraft = { title: string; notes: string; start: string; end: string };

function segment(value: unknown): string {
  if (typeof value !== 'string' || !value || value === '.' || value === '..' || value.includes('/')) {
    throw new Error('Invalid Calendar identifier.');
  }
  return encodeURIComponent(value);
}

function collection(calendar: PersonalCalendar) {
  return '/api/e2ee/v1/calendars/' + segment(calendar.id);
}

async function get(url: string, signal: AbortSignal) {
  const r = await secureFetch(url, { signal, mode: 'same-origin', cache: 'no-store', redirect: 'error' });
  if (!r.ok) throw new Error('Could not read Calendar items.');
  return r.json();
}

export async function listPersonalItems(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal) {
  const path = collection(calendar);
  const names = new Set<string>();
  let after = '';
  for (;;) {
    await session.guard();
    const page = await get(path + '/objects?limit=128&after=' + encodeURIComponent(after), signal);
    if (!Array.isArray(page?.names) || page.names.length > 128 || typeof page.has_more !== 'boolean' ||
        (page.has_more && page.names.length === 0)) throw new Error('Invalid object listing.');
    for (const name of page.names) {
      segment(name);
      if (names.has(name)) throw new Error('Invalid object cursor.');
      names.add(name);
      after = name;
    }
    if (!page.has_more) break;
  }
  const items: PersonalItem[] = [];
  for (const name of names) {
    await session.guard();
    const obj = await get(path + '/objects/' + segment(name), signal);
    await session.guard();
    signal.throwIfAborted();
    try {
      if (obj.name !== name || !calendar.components.includes(obj.component) || typeof obj.etag !== 'string' || !obj.etag ||
          !Number.isSafeInteger(obj.parts_version) || obj.parts_version < 0 || typeof obj.uid !== 'string' || !obj.uid ||
          typeof obj.skeleton !== 'string' || typeof obj.sealed !== 'string' || !obj.sealed) throw new Error('Invalid sealed item.');
      const wire: ItemWire = { uid: obj.uid, component: obj.component, skeleton: obj.skeleton, sealed: obj.sealed };
      const view = await calendarCrypto.readPersonalItem(calendar.snapshot, wire);
      items.push({ ...view, name, wire, etag: obj.etag, partsVersion: obj.parts_version });
    } catch (error) {
      // One item this browser can't open must not hide the rest.
      if (signal.aborted) throw error;
      items.push({ name, unreadable: true, etag: '', partsVersion: 0, title: '', notes: '', date: '',
        wire: { uid: '', component: calendar.components[0], skeleton: '', sealed: '' } });
    }
  }
  await session.guard();
  signal.throwIfAborted();
  return items;
}

function encode(bytes: Uint8Array) {
  let text = '';
  for (let i = 0; i < bytes.length; i += 8192) text += String.fromCharCode(...bytes.subarray(i, i + 8192));
  return btoa(text);
}

export async function savePersonalItem(calendar: PersonalCalendar, session: CalendarSession, signal: AbortSignal,
    kind: ItemKind, uid: string, draft: ItemDraft, prior?: PersonalItem) {
  if (calendar.readOnly || calendar.unreadable || prior?.unreadable || !calendar.components.includes(kind)) throw new Error('Calendar is read-only.');
  await session.guard();
  signal.throwIfAborted();
  const wire = prior?.wire ?? { uid, component: kind };
  const name = prior?.name ?? wire.uid + '.ics';
  const sealed = await calendarCrypto.writePersonalItem(calendar.snapshot, wire, draft);
  await session.guard();
  signal.throwIfAborted();
  const response = await secureFetch(collection(calendar) + '/objects/' + segment(name), {
    method: 'PUT', signal, cache: 'no-store', mode: 'same-origin', redirect: 'error',
    headers: { 'Content-Type': 'application/json', ...(prior ? { 'If-Match': prior.etag } : { 'If-None-Match': '*' }) },
    body: JSON.stringify({ skeleton: sealed.skeleton, sealed: encode(sealed.sealed), expect_parts_version: prior?.partsVersion }),
  });
  if (response.status === 409 || response.status === 412) throw new Error('This item changed. Reopen the calendar before saving.');
  if (!response.ok) throw new Error('Calendar could not confirm the save. Reopen the calendar to check it.');
}
