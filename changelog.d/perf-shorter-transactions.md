Changed

- **Deleting many files for good is much faster on PostgreSQL,** and holds nobody else up: a folder from
  the trash, a deleted workspace, an encrypted folder, trashing and restoring a folder, and what a deleted
  account or organization leaves. The number of questions to the database no longer grows with the files.
- **Saving an encrypted file no longer fails for a moment while the organization's storage is being counted.**
  The server waits for the answer, up to 11 seconds, as it already did for other files.
- **A deleted account's files are handed on and deleted in steps.** Each shared item goes to its new
  owner whole, in a step of its own, and an interrupted run is continued by the next. The activity log gets
  a line for each item and for each 1,000 deleted files. If the new owner shares, moves or deletes the folder with
  the first items meanwhile, the next ones go into a new folder that only they see.
- A computer or browser that is removed while its encrypted save still waits saves nothing any more.
