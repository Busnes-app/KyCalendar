Added

- Multi-tenant: while an organisation is due for deletion, its members can sign in and export their
  calendars and tasks. The sign-in opens a page with the export and nothing else; it reads and changes nothing.
  In a browser that didn't hold the member's key before, the key stays in the open page only: closing the page is
  enough to leave nothing of it on a borrowed computer.
  The page names what is not in the file. A browser that signed in before is told that the organisation isn’t active
  here and offers to sign in again. Needs a KyIdentity that brings the existing key to such a sign-in; with
  an older one the page asks to sign in again. No migration and no configuration change.
