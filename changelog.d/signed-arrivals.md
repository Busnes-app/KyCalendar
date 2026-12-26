Added

- Hosted web app: answers and cancellations that arrive by ordinary mail can be filed without a question.
  Krotri Mail signs how it checked the sender of an arriving calendar message, and the browser checks that
  signature with a key from its own build. If the sender's address is proven, an answer from a guest outside
  counts as *answered by mail*, and a cancellation crosses out the event or the one date; the event names who
  cancelled, and *Undo* takes it back. New and changed invitations still wait for the member. Without such keys,
  as on self-hosted servers, everything waits as before. `kycalendar-kypost-keys` makes, checks and renews these
  keys too (`docs/KYPOST-SEALED-SCHEDULING.md`, section 1). Migration 70 adds one column. Pages that were
  open before the update need a reload.
