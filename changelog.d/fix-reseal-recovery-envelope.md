Fixed

- **Encrypted files open again after KyIdentity made a new key for an account.** On the shared
  service, a browser keeps its key for up to 7 days after its sign-in ran out, or after KyIdentity
  ended it because of a restore. If KyIdentity comes back from a backup without a person's key,
  that browser opens the person's files after they sign in again, and offers **Save key again**, so
  that their other browsers can open them too. Signing out still deletes the key at once.
  Self-hosted servers behave as before. Adds a small table (`session_ends`).
