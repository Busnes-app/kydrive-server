Changed

- **A long encrypted upload in the browser slows down instead of failing when a server limits it.** While
  something is being saved, a request that KyDrive answers with `429`, or KyIdentity's device record with `429` or
  `503`, waits and is sent again. If that lasts longer than about a minute, the file's row says that it is not
  safely saved yet, and the upload goes on by itself. KyDrive's `429` for encrypted workspaces now carries
  `Retry-After`. One device may make 4,800 requests a minute, about 100 small files (before, 1,200), and one
  address 24,000 on each replica (before, 6,000). An organization may make
  30,000 (before, 60,000), which protects the database that all of them share.
