Changed

- **A hosted server no longer links desktop apps or phones by QR code,** and refuses those linked earlier, until
  they have the complete protection against older states. Files on such a device stay where they are, and the
  person can still see and revoke it. The browser and phone apps that sign in and only read work as before, and
  so do servers you run yourself.
- **A linked computer waits while your organization or KyDrive is paused.** The server now tells it that the
  service is unavailable for the moment, also when the pause begins in the middle of a sync. Synced files stay
  where they are, and the sync goes on afterwards.
- **"My files" takes only an encrypted workspace its owner made.** The server refuses any other when a workspace is
  set up. The library for phone apps checks the same before it shows My files for the first time, and asks the
  person whether these are their files.
- **The notice about folders that could not be read completely** now says so for several folders too.
