function cookieValue(name: string): string {
  const prefix = `${encodeURIComponent(name)}=`;
  const item = document.cookie.split('; ').find((part) => part.startsWith(prefix));
  return item ? decodeURIComponent(item.slice(prefix.length)) : '';
}

export async function secureFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  const csrf = cookieValue('ky_csrf');
  if (csrf) headers.set('X-CSRF-Token', csrf);
  const response = await fetch(input, { ...init, headers });
  if (__KY_HOSTED_WEB__ && response.status === 401) {
    const body = await response.clone().json().catch(() => null);
    if (body?.code === 'session_revoked') window.dispatchEvent(new Event('ky-calendar-session-revoked'));
  }
  return response;
}

/**
 * Sign-in posts need a CSRF token before any session exists: GET /api/auth/me hands a
 * signed-out browser one, bound to its pre-session cookie. Fetch it when the cookie is gone.
 */
export async function ensureCSRF(): Promise<void> {
  if (!cookieValue('ky_csrf')) await fetch('/api/auth/me');
}
