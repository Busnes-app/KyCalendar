function cookieValue(name: string): string {
  const prefix = `${encodeURIComponent(name)}=`;
  const item = document.cookie.split('; ').find((part) => part.startsWith(prefix));
  return item ? decodeURIComponent(item.slice(prefix.length)) : '';
}

/** The server was updated while this page was open and takes nothing more that this page signs. An error and not a
 * banner over the page: a form keeps what was typed and shows this in its own dialog. */
export class ReloadRequired extends Error {
  constructor() {
    super("Calendar was updated, so this wasn't saved. Copy anything you typed, then reload this page.");
  }
}

export async function secureFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  const csrf = cookieValue('ky_csrf');
  if (csrf) headers.set('X-CSRF-Token', csrf);
  const response = await fetch(input, { ...init, headers });
  if (__KY_HOSTED_WEB__ && response.status === 401) {
    const body = await response.clone().json().catch(() => null);
    if (body?.code === 'session_revoked') window.dispatchEvent(new Event('ky-calendar-session-revoked'));
    if (body?.code === 'reload_required') throw new ReloadRequired();
  }
  if (__KY_HOSTED_WEB__ && await refusedAs(response, 'session_restored')) window.dispatchEvent(new Event('ky-calendar-session-restored'));
  await announceOrgNotActive(response);
  return response;
}

/** The sign-in is kept, but refused while the organisation isn't active or has the app off for the person. */
export const ORG_NOT_ACTIVE = 'ky-calendar-org-not-active';

/** Whether a key that had to go may still be in this browser (`detail`): the page says so until it is gone. */
export const KEY_LEFT = 'ky-calendar-key-left';

/** Whether this browser failed to store the newest record of a shared calendar (`detail`, grantMarks.ts). */
export const GRANT_UNSAVED = 'ky-calendar-grant-unsaved';

export async function refusedAs(response: Response, code: string): Promise<boolean> {
  return response.status === 403 && (await response.clone().json().catch(() => null))?.code === code;
}

export const orgNotActive = (response: Response) => refusedAs(response, 'org_not_active');

/** Shows the page of a stopped organisation if that is what the response says. */
export async function announceOrgNotActive(response: Response): Promise<void> {
  if (__KY_HOSTED_WEB__ && await orgNotActive(response)) window.dispatchEvent(new Event(ORG_NOT_ACTIVE));
}

/**
 * Ends this browser's session: true once the server ended it (or it had already ended), false
 * while it still works (a 503 or no answer). Sign-out keeps its CSRF check: a page that lost its
 * ky_csrf cookie reads GET /api/auth/me once, which re-issues it, and tries once more.
 */
export async function endServerSession(): Promise<boolean> {
  const post = () => secureFetch('/api/auth/logout', { method: 'POST' });
  // A 401 may come from something in front of the app: signed out only if /me says so explicitly.
  const signedOut = async () => {
    const me = await fetch('/api/auth/me');
    return me.ok && (await me.json().catch(() => null))?.authenticated === false;
  };
  try {
    let res = await post();
    if (res.status === 401) return await signedOut();
    if (res.status === 403 && (await res.clone().json().catch(() => null))?.code === 'csrf_failed') {
      const me = await fetch('/api/auth/me');
      if (!me.ok) return false;
      if ((await me.json().catch(() => null))?.authenticated === false) return true;
      res = await post();
      if (res.status === 401) return await signedOut();
    }
    return res.ok;
  } catch {
    return false;
  }
}

/**
 * Sign-in posts need a CSRF token before any session exists: GET /api/auth/me hands a
 * signed-out browser one, bound to its pre-session cookie. Fetch it when the cookie is gone.
 */
export async function ensureCSRF(): Promise<void> {
  if (!cookieValue('ky_csrf')) await fetch('/api/auth/me');
}
