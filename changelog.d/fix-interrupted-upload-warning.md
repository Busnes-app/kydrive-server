Fixed

- **An interrupted upload no longer looks like lost files.** When the connection was lost while an encrypted
  workspace was being checked, opening a folder could say that its files are older than this device has seen,
  although nothing was wrong. It now says that the check did not finish. The warning still appears when the
  server really shows an older state.
