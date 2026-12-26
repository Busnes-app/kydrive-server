Fixed

- **A browser linked again keeps its own key when the server has no copy to restore.** On a hosted server a
  browser that had to be linked again showed an error if the account had no recovery key, or one from before the
  account key. It now goes on with the key it has, and registers a recovery key if there was none.
- **A recovery key that nobody confirmed is saved under the account key.** When a browser with a passphrase moved
  to a hosted account before its recovery key was confirmed, no other browser could restore from it. The browser
  now replaces that recovery key with a new one, which the account key opens.
