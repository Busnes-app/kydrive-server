Fixed

- **People keep their group folders when KyDrive was turned off for a while.** On a server you run yourself, the
  regular reading of KyIdentity's groups took everybody out while the app was off, and put them back up to a
  minute after it was on again. They now stay in their groups and are refused as before while it is off. Whoever
  left a group meanwhile is taken out at the next reading, within a minute.
- **Whoever lost access to an encrypted workspace no longer gets its list of members.** Until a manager's browser took
  them out of it, the server still sent them that list, which holds the wrapped keys. Files were already refused.
