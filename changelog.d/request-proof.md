Changed

- The browser's signature on a request to the sealed calendar API now covers all of it: address, query,
  preconditions and body. The server takes only this form. Pages that were open during the update have to be
  reloaded before they can save. No migration.
