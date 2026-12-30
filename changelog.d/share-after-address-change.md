Fixed

- Hosted: somebody whose address changed after they set up Calendar is told so when they share a calendar, and
  nothing is shared. Until now the page said "Shared" and the other person couldn't open it. The server refuses such
  a share too (403 `address_changed`, or `owner_address_changed` to a manager of the calendar). Lowering and ending
  access, and deletion, work as before. A shared calendar that stays closed for this reason now says why. Self-hosted servers
  are unchanged. No migration.
- Hosted: a saved event with guests outside the organization, sent again after its mail had expired, is answered
  as stored instead of 422 `bad_kypost`.
