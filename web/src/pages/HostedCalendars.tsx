import '../styles/hosted-calendars.css';
import { useEffect, useState } from 'react';
import { PersonalItems } from './PersonalItems';
import { ShareCalendar } from './ShareCalendar';
import { ConfirmKeyChange } from './ConfirmKeyChange';
import { createCollection, personalCalendars, type ItemKind, type PersonalCalendar } from '../calendarAccount';
import type { CalendarSession } from '../calendarSession';
import { LegalFooter } from '../components/LegalFooter';

export function HostedCalendars({ session, signOut }: { session: CalendarSession; signOut: () => Promise<void> }) {
  const [collections, setCollections] = useState<PersonalCalendar[]>();
  // The selection is an ID: the calendar itself always comes from the latest list, so a refresh
  // updates it in place and a late confirmation never replaces what the owner moved to.
  const [selectedID, setSelectedID] = useState<string>();
  const [revision, setRevision] = useState(0);
  const [draft, setDraft] = useState<{ id: string; name: string; kind: ItemKind }>();
  const [saving, setSaving] = useState(false);
  const [createError, setCreateError] = useState(false);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    const signal = AbortSignal.any([session.lifetime.signal, controller.signal]);
    void personalCalendars(signal, () => session.guard()).then(rows => {
      if (!signal.aborted) setCollections(rows);
    }).catch(() => { if (!signal.aborted) setFailed(true); });
    return () => controller.abort();
  }, [session, revision]);

  const selected = collections?.find(c => c.id === selectedID);

  async function create() {
    if (!draft || saving) return;
    setSaving(true);
    setCreateError(false);
    try {
      await createCollection(session, draft.id, draft.name, draft.kind);
      setDraft(undefined);
    } catch {
      if (!session.lifetime.signal.aborted) setCreateError(true);
    } finally {
      if (!session.lifetime.signal.aborted) { setSaving(false); setRevision(n => n + 1); }
    }
  }
  return <main className="personal-calendars stack">
    <header><h1>My calendars</h1><button type="button" onClick={() => void signOut()}>Sign out</button></header>
    {failed ? <p role="alert">Your calendar collections could not be opened.</p> :
      !collections ? <p role="status">Opening calendars…</p> :
      <nav aria-label="Personal collections"><ul>{collections.map(c => <li key={c.id}><button type="button" aria-pressed={selectedID === c.id} onClick={() => setSelectedID(c.id)}>{c.name}</button>{c.id === session.identity?.defaultCalendarID && <small> (default)</small>}</li>)}</ul></nav>}
    {collections && !draft && <div className="personal-actions">
      <button type="button" onClick={() => { setCreateError(false); setDraft({ id: crypto.randomUUID(), kind: 'VEVENT', name: '' }); }}>New calendar</button>
      <button type="button" onClick={() => { setCreateError(false); setDraft({ id: crypto.randomUUID(), kind: 'VTODO', name: '' }); }}>New task list</button>
    </div>}
    {draft && <form onSubmit={e => { e.preventDefault(); void create(); }}>
      <fieldset className="card stack" disabled={saving}>
        <legend>{draft.kind === 'VEVENT' ? 'New calendar' : 'New task list'}</legend>
        <label className="field">Name<input required maxLength={200} value={draft.name} onChange={e => setDraft({ ...draft, name: e.target.value })} /></label>
        {createError && <p role="alert">Creation could not be confirmed. Check your collections before retrying.</p>}
        <div className="personal-actions"><button type="submit">Create</button><button type="button" onClick={() => setDraft(undefined)}>Cancel</button></div>
      </fieldset>
    </form>}
    {selected && (selected.unreadable ? (selected.changedMembers?.length
      ? <section className="stack" aria-label="Key changes">
        <p role="status">This calendar stays closed until you confirm a member's new key.</p>
        {selected.changedMembers.map(m => <ConfirmKeyChange key={m.account} session={session} member={m.account} head={m.head} name={m.email || m.account}
          safetyNumber={m.safetyNumber} onConfirmed={() => setRevision(n => n + 1)} />)}
      </section>
      : <p role="status">This calendar can't be opened here right now. Nothing in it was changed.</p>) : <>
      <PersonalItems key={selected.id} calendar={selected} session={session} />
      {!selected.readOnly && <ShareCalendar key={'share-' + selected.id} calendar={selected} session={session} onMembersChanged={() => setRevision(n => n + 1)} />}
    </>)}
    <details><summary>My safety number</summary><p>{session.identity?.safetyNumber}</p></details>
    <LegalFooter />
  </main>;
}
