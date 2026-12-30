import { useEffect, useRef, useState } from 'react';
import type { CalendarSession } from './calendarSession';
import type { CalendarAccountUser } from './calendarUnlock';

export function useCalendarUnlock(user: CalendarAccountUser | null, issuer?: string) {
  const [state, setState] = useState<'checking' | 'locked' | 'open' | 'unused' | 'ended' | 'unaddressed' | 'mismatch'>('checking');
  // 'ended': an export-only sign-in that was in use is over (its hour, a paid plan, another sign-in).
  const session = useRef<CalendarSession | null>(null);
  const id = user?.id;
  const email = user?.email;
  const exportOnly = user?.exportOnly;
  useEffect(() => {
    if (!__KY_HOSTED_WEB__) return;
    const restore = (event: PageTransitionEvent) => {
      // The cached document dropped its Wasm keys on pagehide. Start from the
      // current authenticated account, even if another tab changed it meanwhile.
      if (id && event.persisted) window.location.reload();
    };
    window.addEventListener('pageshow', restore);
    let cancelled = false, used = false;
    setState('checking');
    // StrictMode may unmount and remount once before the first paint. Claim the
    // single-use handoff only for the surviving mount.
    queueMicrotask(async () => {
      if (cancelled || !id) return;
      try {
        const [{ CalendarSession }, { unlockCalendar }] = await Promise.all([import('./calendarSession'), import('./calendarUnlock')]);
        if (cancelled) return;
        const current = new CalendarSession(() => { if (!cancelled) setState(used && exportOnly ? 'ended' : 'locked'); });
        session.current = current;
        if (!issuer) throw new Error('Calendar keyring is unavailable.');
        await unlockCalendar(current, { id, email: email ?? '', exportOnly }, issuer);
        if (!cancelled && !current.lifetime.signal.aborted) {
          used = true;
          setState('open');
        }
      } catch (error) {
        if (cancelled) return;
        used = error instanceof Error && error.name === 'CalendarNotSetUp';
        const name = error instanceof Error ? error.name : '';
        setState(used ? 'unused' : name === 'CalendarNoAddress' ? 'unaddressed' : name === 'CalendarKeyMismatch' ? 'mismatch' : 'locked');
      }
    });
    return () => {
      window.removeEventListener('pageshow', restore);
      cancelled = true;
      session.current?.close();
      session.current = null;
    };
  }, [id, email, exportOnly, issuer]);
  return {
    state, session,
    signOut: async () => {
      if (!__KY_HOSTED_WEB__) return;
      if (session.current) await session.current.revoke();
      else await (await import('./calendarSession')).forgetKey();
    },
  };
}
