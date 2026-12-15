import { useEffect, useState, useRef } from 'react';
import type { ItemKind, PersonalCalendar } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';
import { listPersonalItems, savePersonalItem, type PersonalItem, type ItemDraft } from '../personalItems';

const emptyDraft = { title: '', notes: '', start: '', end: '' };
const maxFieldBytes = 2048;

/** A field's size as an edit patch stores it (skeleton.MaxPatchValue): UTF-8 after iCalendar
 * escaping, where comma, semicolon, backslash and newline each take two bytes. */
export function patchBytes(text: string) {
  return new TextEncoder().encode(text).length + (text.match(/[,;\\\n]/g)?.length ?? 0);
}
type Editor = { uid: string; kind: ItemKind; prior?: PersonalItem; draft: ItemDraft };

export function PersonalItems({ calendar, session }: { calendar: PersonalCalendar; session: CalendarSession }) {
  const [items, setItems] = useState<PersonalItem[]>();
  const [editor, setEditor] = useState<Editor>();
  const [message, setMessage] = useState('');
  const [refresh, setRefresh] = useState(0);
  const [saving, setSaving] = useState(false);
  const lifetime = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    const signal = AbortSignal.any([session.lifetime.signal, controller.signal]);
    setItems(undefined);
    void listPersonalItems(calendar, session, signal).then(rows => {
      if (!signal.aborted) setItems(rows);
    }).catch(() => { if (!signal.aborted) setMessage('Calendar could not open these items.'); });
    return () => controller.abort();
  }, [calendar, session, refresh]);

  function edit(kind: ItemKind, prior?: PersonalItem) {
    setMessage('');
    setEditor({ uid: prior?.wire.uid ?? crypto.randomUUID(), kind, prior, draft: { ...emptyDraft, title: prior?.title ?? '', notes: prior?.notes ?? '' } });
  }

  function field(key: keyof ItemDraft, value: string) {
    setEditor(current => current && ({ ...current, draft: { ...current.draft, [key]: value } }));
  }

  async function save() {
    if (!editor || saving || !lifetime.current) return;
    const signal = AbortSignal.any([session.lifetime.signal, lifetime.current.signal]);
    setSaving(true);
    setMessage('');
    try {
      const draft = { ...editor.draft };
      if (patchBytes(draft.title) > maxFieldBytes || patchBytes(draft.notes) > maxFieldBytes) throw new Error('This text is too long to save. Shorten it and try again.');
      if (!editor.prior && editor.kind === 'VEVENT') {
        draft.start = new Date(draft.start).toISOString();
        draft.end = new Date(draft.end).toISOString();
        if (draft.end <= draft.start) throw new Error('End time must follow start time.');
      }
      await savePersonalItem(calendar, session, signal, editor.kind, editor.uid, draft, editor.prior);
      if (!signal.aborted) {
        setEditor(undefined);
        setRefresh(n => n + 1);
      }
    } catch (error) {
      if (!signal.aborted) setMessage(error instanceof Error ? error.message : 'Save failed.');
    } finally { if (!signal.aborted) setSaving(false); }
  }

  return <section className="stack" aria-label={calendar.name}>
    <h2>{calendar.name}</h2>
    {message && <div><p role="alert">{message}</p><button type="button" onClick={() => {
      setEditor(undefined); setMessage(''); setRefresh(n => n + 1);
    }}>Reload items</button></div>}
    {!items && !message && <p role="status">Opening items…</p>}
    {items?.length === 0 && <p>No items yet.</p>}
    {items && !editor && !calendar.readOnly && calendar.components.map(kind =>
      <button key={kind} type="button" onClick={() => edit(kind)}>{kind === 'VTODO' ? 'New task' : 'New event'}</button>)}
    {editor && <form onSubmit={e => { e.preventDefault(); void save(); }}>
      <fieldset className="card stack" disabled={saving}><legend>{editor.prior ? 'Edit' : 'New'} {editor.kind === 'VTODO' ? 'task' : 'event'}</legend>
        <label className="field">Title<input required maxLength={400} value={editor.draft.title} onChange={e => field('title', e.target.value)} /></label>
        <label className="field">Notes<textarea maxLength={1000} value={editor.draft.notes} onChange={e => field('notes', e.target.value)} /></label>
        {!editor.prior && (editor.kind === 'VEVENT' ? <>
          <label className="field">Starts<input type="datetime-local" required value={editor.draft.start} onChange={e => field('start', e.target.value)} /></label>
          <label className="field">Ends<input type="datetime-local" required value={editor.draft.end} onChange={e => field('end', e.target.value)} /></label>
        </> : <label className="field">Due date<input type="date" value={editor.draft.start} onChange={e => field('start', e.target.value)} /></label>)}
        <div className="personal-actions"><button type="submit">Save</button><button type="button" onClick={() => setEditor(undefined)}>Cancel</button></div>
      </fieldset>
    </form>}
    {items?.map(item => item.unreadable ? <article className="card" key={item.name}><p>This item can't be opened here. It may have been added by another app; it stays as it is.</p></article> :
      <article className="card" key={item.name}><h3>{item.title}</h3>{item.date && <p><time dateTime={item.date}>{item.date.endsWith('Z') ? new Date(item.date).toLocaleString() : item.date}</time></p>}
      {item.notes && <p>{item.notes}</p>}{!calendar.readOnly && !editor &&
        <button type="button" aria-label={'Edit ' + item.title} onClick={() => edit(item.wire.component, item)}>Edit</button>}
    </article>)}
  </section>;
}
