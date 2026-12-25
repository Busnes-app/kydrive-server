Changed

- **`missing-files` finds content that is only partly there,** and not only what is gone: a copy that was cut
  off prints `wrong size`. It also counts, for each organization, the stored files that the database doesn't
  name, as after a restore from a backup that is older than the files. Its last lines changed
  (`docs/RESTORE.md`, "Finding and bringing back missing file content").
