Fixed

- Hosted: when KyIdentity is restored from a backup, every sign-in ends, but a browser now keeps its calendar key for
  the next one. Before, it deleted a key that may have been the last one to open the calendar. A sign-out, a removed
  or disabled account and every other end of a sign-in still delete it. The update includes a migration.
