Changed

- The browser's signature on a request to the sealed calendar API now covers all of it: address, query,
  preconditions and body. The server takes only this form, and a hosted server takes no change to a sealed
  calendar from a session without it. The browser now signs changes to outside calendars there too: adding
  one, a new link, a refresh and unsubscribing. Changes to a member's booking pages need the signature too.
  Pages that were open during the update have to be reloaded before they can save. No migration.
