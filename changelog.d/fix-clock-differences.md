Changed

- **A two-step reset in KyIdentity allows for clock differences.** Each KyIdentity server goes by its
  own clock, so the time of a reset (`ky_event_at`) and of a sign-in can differ by a few seconds.
  KyDrive now also ends what was signed in or linked up to 10 seconds after the reset. At most, the
  person signs in once more; synced files stay. With an older KyIdentity, which sends no time, nothing
  changes.
