Changed

- **After a hosted database was restored, files saved after the backup stay in storage until an
  operator releases them.** The restored database does not name them, so the hourly clean-up took them
  for leftovers. `fence-restored-database` now holds that clean-up, and the server says so in its log
  once an hour. `kydrive-server release-file-clean-up -confirm … -restore-id … -reason …` lets it go on
  (docs/RESTORE.md, step 7). Until then the status of an erasure says what its date waits for.
