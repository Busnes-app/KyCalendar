import { expect, it } from 'vitest';
import { dayWords, keyTime } from './guestDates';

it('reads the start in a key: UTC, the reader\'s own time, or a whole day', () => {
  expect(keyTime('20261221T093000Z')).toBe(Date.UTC(2026, 11, 21, 9, 30));
  expect(keyTime('20261221T093000')).toBe(new Date(2026, 11, 21, 9, 30).getTime());
  expect(keyTime('20261221')).toBe(Date.UTC(2026, 11, 21));
  for (const bad of ['', 'x', '20261341', '2026-12-21', '20261221T0930']) expect(keyTime(bad)).toBeNaN();
});

it('names the day a date is on now, and a whole day the same everywhere', () => {
  expect(dayWords('20261221')).toBe('Dec 21, 2026');
  expect(dayWords('20261221', '2026-12-23')).toBe('Dec 23, 2026');
  expect(dayWords('20261221T120000Z')).toBe('Dec 21, 2026');
  expect(dayWords('20261221T120000Z', '2026-12-23T12:00:00Z')).toBe('Dec 23, 2026');
  expect(dayWords('x', 'nonsense')).toBe('One date');
});
