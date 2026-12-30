Changed

- The browser's signature on a request to the sealed calendar API now covers all of it: address, query,
  preconditions and body. The server takes only this form, and a hosted server takes no change to a sealed
  calendar from a session without it. Pages that were open during the update have to be reloaded before they
  can save. No migration.
