Fixed

- **A sign-out sent by KyIdentity no longer fails when PostgreSQL interrupts one of its reads.** KyDrive
  now reads again. Before, it answered with an error, and the rest of the sign-out waited until
  KyIdentity sent it again. New requests from that sign-in were already refused in the meantime.
