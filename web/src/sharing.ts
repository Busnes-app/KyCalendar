/** Whether the user can share a calendar of their own with more people, or give somebody more access. Whom one
 * is shared with already is shown, lowered and stopped either way, and one somebody else shared opens either way.
 * Hosted sharing stays off until all of these have shipped in this browser:
 *  1. the owner can stop a share here (done);
 *  2. every entry in a shared calendar carries its writer's signature, checked against the grant
 *     that applied before it is shown;
 *  3. the browser keeps the newest grant record it saw of each calendar and refuses older ones.
 * `sharing.test.ts` holds it off until then. */
export const SHARING: boolean = false;
