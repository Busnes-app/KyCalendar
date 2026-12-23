import { expect, it } from 'vitest';
import { SHARING } from './sharing';

// Change this only together with the conditions listed in sharing.ts.
it('hosted sharing stays off', () => {
  expect(SHARING).toBe(false);
});
