import { ensureCSRF, secureFetch } from './api';
import { calendarXWing } from './calendarWasm';
import { assertWorkerFree } from './hostedWorker';
import { assertAuthorizeUrl, beginHandoff, openKeyringStore, stashReturnTo, wipeSeed } from './ky-ui/keyring';

// The callback tab owns a one-use claim, including 'continue without key'
// returns with no fragment. An unrelated open tab must never consume it.
export const pendingHandoffKey = 'ky-calendar-claim-pending';

export async function startCalendarLogin(
  issuer: string | undefined, landing: string, stepUp: boolean, auto: boolean, signal: AbortSignal,
): Promise<void> {
  if (!issuer) throw new Error('Calendar keyring sign-in is unavailable.');
  const { origin: issuerOrigin, protocol } = new URL(issuer);
  if (protocol !== 'https:') throw new Error('Invalid Calendar issuer.');
  // Never persist an unclaimed handoff fragment as a UI deep link.
  if (/(?:#|&)kh(?:_pk|_kv|_rv)?=/.test(landing)) throw new Error('Restart Calendar sign-in.');
  const returnTo = stashReturnTo(landing);
  await assertWorkerFree();
  signal.throwIfAborted();
  const store = openKeyringStore('calendar');
  const pk = await beginHandoff({ adapter: calendarXWing, store });
  try {
    await ensureCSRF();
    signal.throwIfAborted();
    const response = await secureFetch('/api/sso/kysignon/login', {
      method: 'POST', mode: 'same-origin', credentials: 'same-origin', redirect: 'error', cache: 'no-store', signal,
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ keyring_pk: pk, return_to: returnTo, auto, step_up: stepUp }),
    });
    if (!response.ok) throw new Error('Calendar sign-in failed.');
    const row: unknown = await response.json();
    if (typeof row !== 'object' || !row || !('authorizeUrl' in row) || typeof row.authorizeUrl !== 'string') {
      throw new Error('Invalid Calendar sign-in response.');
    }
    const authorizeUrl = assertAuthorizeUrl(row.authorizeUrl, { issuerOrigin, keyringPk: pk });
    await assertWorkerFree();
    signal.throwIfAborted();
    sessionStorage.setItem(pendingHandoffKey, '1');
    location.replace(authorizeUrl);
  } catch (error) {
    await wipeSeed(store, pk);
    sessionStorage.removeItem(pendingHandoffKey);
    throw error;
  }
}
