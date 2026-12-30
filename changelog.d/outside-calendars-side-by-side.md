Changed

- Outside calendars: the server now loads up to four links at the same time instead of one after another. One
  organization, or one person on a self-hosted server, gets at most two of the four places, also for links added
  or refreshed by hand, and a link has 15 seconds to answer, so slow links no longer delay the calendars of
  others. Several servers never load the same link twice. If all places are taken, adding or refreshing a link
  asks to try again in a minute, and the link isn't marked as failed. Adds database migration 73.
- Outside calendars: a new link can no longer be overwritten by a check of the old one that was still running, and
  is stored together with its events: if that fails, the old link stays with its own. While a calendar is being
  checked, a change of its link asks to try again in a minute.
- Outside calendars: organizations, on a self-hosted server people, also take turns when large calendars are stored,
  one at a time. A check that took so long that another server started over no longer stores its outcome over the
  newer one.
- Multi-tenant: a refresh of an outside calendar now writes only the entries that changed, so apps no longer
  fetch the whole calendar again after one change.
