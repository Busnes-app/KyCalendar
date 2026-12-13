import { useEffect, useRef, useState } from 'react';
import type { CalendarSession } from './calendarSession';
import type { CalendarAccountUser } from './calendarUnlock';

export function useCalendarUnlock(user: CalendarAccountUser | null, issuer?: string) {
  const [state, setState] = useState<'checking' | 'locked' | 'open'>('checking');
  const session = useRef<CalendarSession | null>(null);
  const id = user?.id;
  const role = user?.role;
  const email = user?.email;
  useEffect(() => {
    if (!__KY_HOSTED_WEB__) return;
    let cancelled = false;
    setState('checking');
    // StrictMode may unmount and remount once before the first paint. Claim the
    // single-use handoff only for the surviving mount.
    queueMicrotask(async () => {
      if (cancelled || !id || !role) return;
      try {
        const [{ CalendarSession }, { unlockCalendar }] = await Promise.all([import('./calendarSession'), import('./calendarUnlock')]);
        if (cancelled) return;
        const current = new CalendarSession(() => { if (!cancelled) setState('locked'); });
        session.current = current;
        if (!issuer) throw new Error('Calendar keyring is unavailable.');
        await unlockCalendar(current, { id, role, email: email ?? '' }, issuer);
        if (!cancelled && !current.lifetime.signal.aborted) setState('open');
      } catch {
        if (!cancelled) setState('locked');
      }
    });
    return () => {
      cancelled = true;
      session.current?.close();
      session.current = null;
    };
  }, [id, role, email, issuer]);
  return {
    state, session,
    signOut: async () => { await session.current?.revoke(); },
  };
}
