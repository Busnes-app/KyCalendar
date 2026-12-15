import { expect, it } from 'vitest';
import { patchBytes } from './PersonalItems';

it('counts a field as the edit patch stores it', () => {
  expect(patchBytes('abc')).toBe(3);
  expect(patchBytes('日')).toBe(3);
  expect(patchBytes(',;\\\n')).toBe(8);
  expect(patchBytes(','.repeat(1024))).toBe(2048);
  expect(patchBytes(','.repeat(1025))).toBeGreaterThan(2048);
});
