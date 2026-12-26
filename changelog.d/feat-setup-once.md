Changed

- **Setting up encryption is one step on the server.** The page sent the account's key first and its recovery
  key after it; when the second request didn't arrive, the account had a key without a recovery key until that
  browser came back. `POST /api/vault-recovery` with a `register` record now also enrols the account's key if it
  has none, so the server holds both or neither, and the page sends only that request. Clients that send
  `PUT /api/vault-keys` first work as before.
