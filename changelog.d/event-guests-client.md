Added

- Multi-tenant, in the browser module: the second half of the groundwork for inviting colleagues, which no
  page uses yet. It plans and seals invitations, changes, cancellations and answers, opens the ones that
  arrive, and keeps for each guest what they were told and answered. The outbox route takes only answers
  now, whether or not invitations are on (else 422 `guests_route`): the rest is stored with its event. A person whose safety number was compared is remembered as such. Events with guests keep one more
  sealed field, which an older browser module refuses to open rather than lose; all other events keep their
  format. No migration and no configuration change.
