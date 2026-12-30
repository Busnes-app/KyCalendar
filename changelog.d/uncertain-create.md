Fixed

- Hosted: an event or task whose save was answered by a server or proxy error is no longer added twice when it is
  saved again. The page counts it as saved only if the entry on the server is exactly the one it sent.
