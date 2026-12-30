import { pendingHandoffKey } from './calendarLogin';
import { secureFetch } from './api';
import { withCalendarHandoff, type CalendarBinding } from './calendarHandoff';
import { CalendarKeyMismatch, CalendarNotSetUp, isCalendarSetUp, keyFits, openCalendarAccount } from './calendarAccount';
import { CalendarSession } from './calendarSession';
import { calendarXWing } from './calendarWasm';
import { captureFragment, loadCachedKek, restoreReturnHash, wipeSeed, type RawFragment } from './ky-ui/keyring';

let fragment: RawFragment | null = null;
export function captureCalendarHandoff() {
  fragment = captureFragment();
  if (fragment) restoreReturnHash();
}

export type CalendarAccountUser = { id: string; email: string; exportOnly?: boolean };

function parseBinding(row: unknown): CalendarBinding {
  if (!row || typeof row !== 'object' || !('handoff_expected' in row) || typeof row.handoff_expected !== 'boolean' ||
      !('delivered' in row) || typeof row.delivered !== 'boolean' ||
      ('export_only' in row && typeof row.export_only !== 'boolean') ||
      ('enrollment_cap_sealed' in row && typeof row.enrollment_cap_sealed !== 'string')) throw new Error('Invalid Calendar handoff.');
  for (const key of ['issuer', 'org_id', 'user_id', 'client_id', 'redirect_uri', 'code', 'nonce', 'keyring_pk']) {
    if (typeof Reflect.get(row, key) !== 'string' || !Reflect.get(row, key)) throw new Error('Invalid Calendar handoff.');
  }
  return row as CalendarBinding;
}

export async function unlockCalendar(session: CalendarSession, user: CalendarAccountUser, issuer: string) {
  const captured = fragment;
  fragment = null;
  const local = await session.start(user.id);
  const scope = [issuer, local.orgID, local.subject, 'kycalendar'];
  const expected = { issuer, orgId: local.orgID, subject: local.subject, redirectUri: location.origin + '/api/sso/kysignon/callback' };
  const account = { accountID: user.id, orgID: local.orgID, email: user.email };
  const signal = session.lifetime.signal;
  const existing = await session.store.getKek();
  if (existing && (existing.scope.length !== scope.length || existing.scope.some((part, i) => part !== scope[i]))) {
    await session.revoke();
    throw new Error('Calendar account changed. Sign in again.');
  }
  const openKept = async () => {
    const key = await loadCachedKek(session.store, scope);
    // Somebody with nothing to export would only come back here from another sign-in.
    if (!key && user.exportOnly && !(await isCalendarSetUp(signal))) throw new CalendarNotSetUp();
    if (!key) throw new Error('Sign in with your encryption key to unlock Calendar.');
    session.use(key);
    session.identity = await openCalendarAccount(account, key, undefined, signal, () => session.guard()).catch(error => {
      // Another browser stored the copy under a newer key, which the next sign-in brings.
      throw error instanceof CalendarKeyMismatch ? new Error('Sign in with your encryption key to unlock Calendar.') : error;
    });
  };
  const pending = sessionStorage.getItem(pendingHandoffKey) === '1';
  sessionStorage.removeItem(pendingHandoffKey);
  if (!captured && !pending) return await openKept();
  const reply = await secureFetch('/api/auth/sso/keyring-binding', {
    method: 'POST', signal, mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
  });
  signal.throwIfAborted();
  if (reply.ok) {
    const binding = parseBinding(await reply.json());
    // KyIdentity brings no key to an export for somebody who never had one.
    if (binding.export_only) {
      let setUp = false;
      try { setUp = await isCalendarSetUp(signal); } finally { if (!setUp) await wipeSeed(session.store, binding.keyring_pk); }
      if (!setUp) throw new CalendarNotSetUp();
    }
    if (!captured || !binding.handoff_expected || !(binding.delivered || binding.export_only)) {
      // Without a key from KyIdentity, the one this browser has may be the only one that opens the calendar.
      if (existing) {
        await wipeSeed(session.store, binding.keyring_pk);
        return await openKept();
      }
      await session.revoke();
      throw new Error('Calendar encryption key was not delivered.');
    }
    // People export from any browser, also a borrowed one. One that held no key of this account keeps
    // none: closing or reloading the page is enough to be rid of it.
    const keep = !binding.export_only || !!existing;
    // The new key takes the place of the one this browser has only once it opens the account's copy: that
    // copy may be sealed under a key KyIdentity no longer has, and then the old one is all there is.
    const held = existing && await loadCachedKek(session.store, scope);
    const store = session.handoffStore();
    await withCalendarHandoff(expected, binding, captured, calendarXWing, held ? { ...store, putKek: async () => {} } : store, async (key, cap, proof) => {
      if (proof.accountID !== user.id || proof.proofBinding !== local.proofBinding) {
        await session.revoke();
        throw new Error('Calendar session changed.');
      }
      if (held && !await keyFits(local.orgID, key, signal)) {
        session.use(held);
        session.identity = await openCalendarAccount(account, held, undefined, signal, () => session.guard());
        if (!binding.export_only) session.fresh = key;
        return;
      }
      if (held) await store.putKek(key);
      session.use(key, keep);
      session.identity = await openCalendarAccount(account, key, cap && { capability: cap, pk: binding.keyring_pk, code: binding.code },
        signal, () => session.guard());
    }, keep);
    return;
  }
  throw new Error('Calendar handoff expired. Sign in again.');
}
