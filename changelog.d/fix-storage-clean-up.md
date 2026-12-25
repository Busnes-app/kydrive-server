Changed

- **Large uploads no longer fill the server's disk with S3 storage.** A file larger than 64 MiB was
  written to the local disk in full before it went to the bucket. It now goes there in 64 MiB parts
  while it is being saved, and what a killed server left behind is removed. Every installation with a
  bucket needs a lifecycle rule for incomplete multipart uploads, as before (`docs/DEPLOYMENT.md`).
  KyDrive no longer sends the S3 library's additional checksums, which some services refuse.
- **An encrypted file that never got its place is cleaned up.** If a browser is closed between the last
  two steps of an upload, the file is stored, but no folder shows it, and it counted as used storage
  for good. It is now deleted after 30 days in which it could have been placed, counted anew after a
  restore. Files from before this
  release stay. Database schema 64.
- **The trash of an encrypted workspace no longer lists files that were deleted at the trash age.** They
  stayed in the list and could be neither restored nor deleted.
- **Erasing a person finishes while their organization is suspended or KyDrive is turned off for it.** It
  waited until KyDrive was on again. It still waits while the organization's deletion is scheduled.
- **The witness routes ask which encrypted workspace a log belongs to** and pass on only its own logs. A page
  that was open during the update asks to be reloaded.
- **On PostgreSQL a request ends a database statement that takes longer than one minute** and answers `503`, so
  a stuck one gives its connection back. Personal exports, backups, background jobs, erasures, migrations and
  commands have no such limit.
- **A server that is shutting down waits for a public link's upload to be saved,** as for other uploads.
