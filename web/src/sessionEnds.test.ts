import { afterEach, expect, it, vi } from 'vitest';
import { secureFetch } from './api';

afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

it.each([
  ['session_revoked', ['revoked']],
  ['session_restored', ['restored']],
  ['unauthorized', []],
])('a 401 with the code %s tells the open calendar %j', async (code, told) => {
  vi.stubGlobal('__KY_HOSTED_WEB__', true);
  vi.spyOn(globalThis, 'fetch').mockResolvedValue(Response.json({ code }, { status: 401 }));
  const heard: string[] = [];
  const ends = ['revoked', 'restored'].map(how => ['ky-calendar-session-' + how, () => { heard.push(how); }] as const);
  for (const [name, hear] of ends) window.addEventListener(name, hear);
  await secureFetch('/api/e2ee/v1/calendars');
  for (const [name, hear] of ends) window.removeEventListener(name, hear);
  expect(heard).toEqual(told);
});
