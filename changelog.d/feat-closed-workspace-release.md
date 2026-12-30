Added

- **The files of an encrypted workspace that stays closed after a restore can be saved**, on multi-tenant
  servers. If no browser saw the last changes of its members, nobody could open such a workspace again.
  Now staff can release it to one of its managers for at most 24 hours, after an administrator of the organisation
  confirmed the person. The manager reads the files as they were at the time of the backup, saves
  them and puts them into a new workspace. For everybody else it stays closed, and nobody can write to it.
  It needs a KyIdentity that answers whether both people are in order; without it nothing is released
  (`docs/RESTORE.md`, "Restoring a hosted database in place").
