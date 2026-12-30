import { useEffect, useRef, useState } from 'react';
import { names } from '../brand';
import { startCalendarLogin } from '../calendarLogin';
import type { CalendarSession } from '../calendarSession';

// Set while the sign-in is confirmed for it: the page that comes back stores the key without another click, once.
const KEY = 'ky-calendar-store-again';

function takeMark() {
  try {
    const set = sessionStorage.getItem(KEY) === '1';
    sessionStorage.removeItem(KEY);
    return set;
  } catch { return false; }
}

/** Only this browser's kept key opens the calendar, and the new one from this sign-in doesn't yet (`session.fresh`). */
export function StoreKeyAgain({ session, issuer }: { session: CalendarSession; issuer?: string }) {
  const [state, setState] = useState<'offer' | 'busy' | 'failed' | 'stored'>('offer');
  const running = useRef(false);

  async function store(confirm: boolean) {
    if (running.current) return;
    running.current = true;
    setState('busy');
    const { signal } = session.lifetime;
    try {
      if (await session.storeAgain() === 'stored') { setState('stored'); return; }
      if (!confirm) throw new Error('The sign-in was not confirmed.');
      sessionStorage.setItem(KEY, '1');
      await startCalendarLogin(issuer, '/', true, false, signal);
    } catch {
      takeMark();
      running.current = false;
      if (!signal.aborted) setState('failed');
    }
  }

  useEffect(() => { if (takeMark()) void store(false); }, []);

  if (state === 'stored') return <p className="zone-notice" role="status">Your key is stored. Your calendar now opens wherever you sign in.</p>;
  return (
    <div className="zone-notice" role="group" aria-label="Encryption key">
      <p><strong>Your new encryption key doesn’t open your calendar yet.</strong> This browser still has the old one. Store your key again, and your calendar opens wherever you sign in. Don’t sign out here before that: signing out removes the old key.</p>
      {state === 'failed' && <p role="alert">Your encryption key could not be stored again. This browser still has it. Try again.</p>}
      <button type="button" className="btn-secondary btn-sm" aria-disabled={state === 'busy'} onClick={() => void store(true)}>
        {state === 'busy' ? 'Storing your key…' : 'Store my key again'}
      </button>
    </div>
  );
}

/** Settings → Account: another sign-in that brings the key of now and leaves the one this browser has where it is. */
export function NewKey({ issuer }: { issuer?: string }) {
  const [state, setState] = useState<'idle' | 'busy' | 'failed'>('idle');
  const attempt = useRef<AbortController | null>(null);
  useEffect(() => () => attempt.current?.abort(), []);

  async function start() {
    if (attempt.current) return;
    const controller = new AbortController();
    attempt.current = controller;
    setState('busy');
    try { await startCalendarLogin(issuer, '/', true, false, controller.signal); }
    catch {
      attempt.current = null;
      if (!controller.signal.aborted) setState('failed');
    }
  }

  return (
    <div className="card">
      <h2 className="section-title">Encryption key</h2>
      <p className="field-hint">If your calendar opens here but not in another browser, get your new key from {names.account}. Don’t sign out first: signing out removes the key this browser has.</p>
      {state === 'failed' && <p role="alert">Sign-in could not start. Try again.</p>}
      <button type="button" className="btn-secondary btn-sm" aria-disabled={state === 'busy'} onClick={() => void start()}>
        {state === 'busy' ? 'Starting sign-in…' : 'Get my new key'}
      </button>
    </div>
  );
}
