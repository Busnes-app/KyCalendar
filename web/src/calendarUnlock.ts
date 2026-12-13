import { pendingHandoffKey } from './calendarLogin';
import { secureFetch } from './api';
import { withCalendarHandoff, type CalendarBinding } from './calendarHandoff';
import { openCalendarAccount } from './calendarAccount';
import { CalendarSession } from './calendarSession';
import { calendarXWing } from './calendarWasm';
import { captureFragment, loadCachedKek, restoreReturnHash, type RawFragment } from './ky-ui/keyring';

let fragment: RawFragment | null = null;
export function captureCalendarHandoff() {
  fragment = captureFragment();
  if (fragment) restoreReturnHash();
}

export type CalendarAccountUser = { id: string; email: string; role: string };

function parseBinding(row: unknown): CalendarBinding {
  if (!row || typeof row !== 'object' || !('handoff_expected' in row) || typeof row.handoff_expected !== 'boolean' ||
      !('delivered' in row) || typeof row.delivered !== 'boolean' ||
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
  const account = { accountID: user.id, orgID: local.orgID, email: user.email, signingAdmin: user.role === 'signing_admin' };
  const signal = session.lifetime.signal;
  const existing = await session.store.getKek();
  if (existing && (existing.scope.length !== scope.length || existing.scope.some((part, i) => part !== scope[i]))) {
    await session.revoke();
    throw new Error('Calendar account changed. Sign in again.');
  }
  const pending = sessionStorage.getItem(pendingHandoffKey) === '1';
  sessionStorage.removeItem(pendingHandoffKey);
  if (!captured && !pending) {
    const key = await loadCachedKek(session.store, scope);
    if (!key) throw new Error('Sign in with your encryption key to unlock Calendar.');
    session.use(key);
    await openCalendarAccount(account, key, undefined, signal, () => session.guard());
    return;
  }
  const reply = await secureFetch('/api/auth/sso/keyring-binding', {
    method: 'POST', signal, mode: 'same-origin', credentials: 'same-origin', cache: 'no-store', redirect: 'error',
  });
  signal.throwIfAborted();
  if (reply.ok) {
    const binding = parseBinding(await reply.json());
    if (!captured || !binding.handoff_expected || !binding.delivered) {
      await session.revoke();
      throw new Error('Calendar encryption key was not delivered.');
    }
    await withCalendarHandoff(expected, binding, captured, calendarXWing, session.handoffStore(), async (key, cap, proof) => {
      if (proof.accountID !== user.id || proof.proofBinding !== local.proofBinding) {
        await session.revoke();
        throw new Error('Calendar session changed.');
      }
      session.use(key);
      await openCalendarAccount(account, key, cap && { capability: cap, pk: binding.keyring_pk, code: binding.code },
        signal, () => session.guard());
    });
    return;
  }
  throw new Error('Calendar handoff expired. Sign in again.');
}
