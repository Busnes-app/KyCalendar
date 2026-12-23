import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

const real = Intl.DateTimeFormat.prototype.resolvedOptions;
const zone = (timeZone: string) => {
  vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockImplementation(function (this: Intl.DateTimeFormat) { return { ...real.call(this), timeZone }; });
};
/** A visit: the page's modules start anew, the browser's storage stays. */
const visit = async () => {
  cleanup();
  vi.resetModules();
  const { ZoneNotice } = await import('./ZoneNotice');
  render(<><ZoneNotice /><ZoneNotice /></>);
};
const notices = () => screen.queryAllByRole('group', { name: 'Time zone' });
const press = (name: string) => fireEvent.click(screen.getAllByRole('button', { name })[0]);

beforeEach(() => localStorage.clear());
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.useRealTimers(); });

it('says nothing where the browser names a zone', async () => {
  zone('America/New_York');
  await visit();
  expect(notices()).toHaveLength(0);
});

it.each(['Atlantic/Reykjavik', 'UTC'])('asks once whether the time is right (%s); a yes closes every notice for good', async (name) => {
  zone(name);
  vi.useFakeTimers({ now: new Date(2026, 11, 23, 21, 10), toFake: ['Date'] });
  await visit();
  expect(notices().map((n) => n.textContent)).toEqual(Array(2).fill('It is 9:10 PM for this page. Is that right?YesNo'));
  press('Yes');
  expect(notices()).toHaveLength(0);
  await visit();
  expect(notices()).toHaveLength(0);
});

it('warns after a no, also on the next visit, until the browser names its zone or the person says it is right', async () => {
  zone('Atlantic/Reykjavik');
  await visit();
  press('No');
  for (const again of [false, true]) {
    if (again) await visit();
    for (const n of notices()) expect(n.textContent).toMatch(/Times here are wrong\..*add localhost to privacy\.resistFingerprinting\.exemptedDomains/);
    expect(notices()).toHaveLength(2);
  }
  zone('America/New_York');
  await visit();
  expect(notices()).toHaveLength(0);
  zone('Atlantic/Reykjavik');
  await visit();
  press('The time is right');
  await visit();
  expect(notices()).toHaveLength(0);
});

it('asks again on the next visit where nothing can be kept', async () => {
  zone('UTC');
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked'); });
  vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => { throw new Error('blocked'); });
  await visit();
  press('Yes');
  expect(notices()).toHaveLength(0);
  await visit();
  expect(notices()).toHaveLength(2);
});
