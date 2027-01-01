# The run as a brand-new person

`newcomer.sh` takes two people who never used the service through it in Chromium, doing only what the
pages say: sign up, recovery address, passkey, Emergency Kit, one real thing in every app, an
invitation, mail and chat between the two, sign out, and everything again in a fresh browser.

    NEWCOMER_ID=https://id.example.test NEWCOMER_MAIL_DOMAIN=example.test \
    NEWCOMER_FIRST_CONTACT=… NEWCOMER_SECOND_CONTACT=… \
    NEWCOMER_TRIAL=https://billing.example.test/trial NEWCOMER_MEMBERS=https://billing.example.test/billing/members \
    e2e/suite/newcomer.sh

It prints PASS, FAIL, NOT RUN or SKIPPED for each step and writes `report.md`, `report.json` and a picture of
each step to `artifacts/newcomer-<time>/`. SKIPPED, with its reason, is only for what the service is
known not to offer; it is not a pass. Exit code: 0 every other step passed, 1 a step failed, 2 none
failed but some were not run. "Where a newcomer would get stuck" in the report lists what the run
noticed by itself; look through the pictures as well.

`newcomer.sh rehearse` runs the same script on a throwaway install of the commits in `apps.lock`.
The trial, the invitation page and Vault come from services outside this repository: without
`E2E_BILLING_COMPOSE` and `E2E_VAULT_COMPOSE` (see `AGENTS.md`) their steps are NOT RUN. With
`E2E_AGREEMENT=required` the trial page must ask for the agreement. The account setup never asks
in a rehearsal: only a hosted build of KyIdentity has documents.

## Before it starts

- The person at the terminal has permission to make two people on that service, and Docker.
- The trial page takes sign-ups without a card, with a plan of at least two people (`NEWCOMER_PLAN`,
  default `family`). Without a trial page, `NEWCOMER_START` takes a set-up link somebody else made.
- Two inboxes **outside** the service that the person can read now: `NEWCOMER_FIRST_CONTACT` gets a
  6-digit code, `NEWCOMER_SECOND_CONTACT` the invitation link. The run asks for each on the terminal;
  with `NEWCOMER_MAILPIT` it reads them from a test mail sink instead.
  Take real inboxes and open the mailed invitation link itself: that confirms the address. Without a
  test mail sink the run does not start before both are given.
- Where a page asks for the agreement to the service's documents, the run opens each document, ticks the
  box and notes it under "What was pressed"; where no box is there, it goes on and notes that. Once the
  service must ask, `NEWCOMER_AGREEMENT` makes a missing box a FAIL: `signup` for the trial page, `setup` for
  the account setup of a person who hasn't agreed yet, `required` for both.
- The two names before the @ are free. They are `try-<random>-first` and `-second`, unless
  `NEWCOMER_FIRST_LOCAL` and `NEWCOMER_SECOND_LOCAL` say otherwise.
- The run opens Mail first and waits there until the mailbox exists.
- Every app is on for new organizations, and nobody deploys during the run.
- For a service without Vault, `NEWCOMER_VAULT=no`; its steps are then NOT RUN.
- Vault offers a lock only to people with a master password, and these two have none:
  `first.vault-lock` and `second.vault-lock` are then SKIPPED. A lock that is offered must work.
- Give addresses and passwords (`NEWCOMER_FIRST_PASSWORD`, …; random when left out) in the environment,
  never in a file of this repository.

After a FAIL, `NEWCOMER_PARTS=second,together,again` goes on with the same two people from that part
(`first`, `second`, `together`, `again`).

## What it leaves behind

- On the service: one organization with two people, their mailboxes and keys, two mails, two chat
  messages, and for each person a file of 200 KB, an event, a notebook with a page and a login (with the first keys of their Vault); the
  trial sign-up; rows in the audit logs.
- In the two outside inboxes: the code, the invitation and any notices about the trial.
- Here: `artifacts/newcomer-<time>/` without addresses, passwords or keys, and the Docker image
  `kye2e/newcomer`. A run that reaches its end deletes the passwords, passkeys and browser profiles;
  one that was stopped keeps them in the Docker volume `newcomer-state`, so that it can go on.

## Cleaning up

1. Delete the organization the way the service deletes any other (its operator, or the holder in the
   account settings while the state is still here). That removes both people and their data in every
   app once the deletion period is over. An unpaid trial that nobody touches ends the same way by itself.
2. Delete the two mails from the outside inboxes.
3. `newcomer.sh forget`, then `docker image rm kye2e/newcomer`.
