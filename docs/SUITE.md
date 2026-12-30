# KyDrive in other suite apps

[KyPost](KYPOST.md) · [Permissions](PERMISSIONS.md) · [Security](../SECURITY.md)

This is KyDrive's durable copy of section I of the suite integration contract (wave 2,
2026-11-14). Both sides change together.

## The picker (removed)

The picker (`/pick`, `GET`/`POST /api/drive/pick`) is removed (whole-drive E2E decision 6 and
the owner's OQ4 answer (a)). Its link mode made organisation links, which are dropped, and its
copy mode fed KyPost's fetch route, which needed the server to read the file and is gone too.
All three answer 404. Attaching from KyDrive will come back through a signed client that
decrypts first. `drive_peer_picks` stays unused until a later schema version drops it.

## Suite groups

**Self-hosted only.** A hosted (multi-tenant) KyDrive makes no folders for groups: it doesn't read
the list, and it leaves out of everybody's list a group folder that already exists, without changing
or deleting it. Being in a group gives nobody access to anything there. It stores only encrypted files, a group folder has only editors, and only a manager
can encrypt a folder, so such a folder would never open. The multi-tenant polling below is built
and tested but not started (`suiteGroupsJob` in `cmd/server`).

KyDrive follows KyIdentity's suite group contract (KyIdentity `docs/SUITE-DIRECTORY.md`,
`GET /api/suite/groups`). Every 60 seconds, when KySignOn is configured, it reads the list with
its own client credentials and reconciles each group, keyed on its ID only, never its name or
slug:

- `active`: one shared workspace for the group (created on first sight, quota 1 GiB, named
  after the group, `Sales (2)` when the name is taken, deleted workspaces included), with a
  local group `suite-group:<id>` granted editor on it. The name follows renames. Members are
  exactly the listed subjects that have an active KyDrive account signed in through KyIdentity;
  others are added at a later poll after their first sign-in. KyDrive administrators and the
  local recovery account are never members, and nobody is made manager. Somebody for whom KyDrive is
  turned off for the moment stays in the group and is refused like everywhere else; once it is on again,
  the next poll takes out whoever left the group meanwhile.
- `archived`: members removed, then the workspace is deleted recoverably (Workspaces > Deleted
  workspaces): links and service tokens are revoked, files kept. Turning the group
  on again restores the same workspace.
- A group missing from the list, or a call that fails or is refused, changes nothing.

Suite group workspaces are kept even when empty and are never purged by the trash age.
Directory changes are audited as `suite_group.*` events with IDs and counts only.
Single-tenant installs still read the complete list each pass. An administrator's local
restore or deletion of a suite workspace is undone on the next single-tenant pass if
the directory still lists the opposite state. In multi mode the directory owns the
suite group's editor grant and an explicit archive; staff cannot override those two
settings locally.

### When KyIdentity cannot be reached

On a multi-tenant install, people who are signed in keep reading, uploading, moving and
deleting files for up to 24 hours after the last successful read of `GET /api/suite/orgs`, as
do linked computers and service tokens. After that every request for a customer org answers 503 until a
read succeeds. Nobody is signed out or unlinked, no local copy is removed, and everything
works again by itself.

- **Uploads go on up to the last storage ceiling KyIdentity gave the org**, for 24 hours after
  it last answered a storage report. The first uploads may wait about 10 seconds. An org that
  reaches that ceiling gets 413 until KyIdentity is back, even if its pool has room; around a
  new storage report it can get 503 first, for about 20 seconds (longer with over 500
  organizations). A lower
  or withdrawn ceiling KyDrive has already received holds. After the 24 hours anything that
  adds bytes answers 503 with `Retry-After`; an upload under way keeps what it sent and can
  complete once KyIdentity answers, within its 24-hour session.
- **A shared pool can be exceeded a little**, when another app is given room KyDrive's last
  ceiling still covers. The next answered report settles it.
- **Nobody can sign in anew**, and a hosted session still ends after 8 hours idle or 24 hours.
- **A suspension made in KyIdentity meanwhile is late**, by up to 24 hours. What KyDrive has
  already read (a disabled account, a suspended org) refuses at once.
- **Nothing is deleted for good after the first hour.** Emptying old trash, versions and vault
  trash, and purging deleted workspaces, orgs and members, pause until the next successful
  read, so an org suspended meanwhile keeps its content. Trash and versions people delete
  themselves still go at once.
- **The upload limit is 24 hours, up to 15 minutes less if KyIdentity gives a shorter grant**
  than its usual 15 minutes.
- **All of it goes by the database clock.** If that clock is set back by more than 5 minutes,
  KyDrive answers 503 until the next successful read or storage report, normally within about
  a minute. A smaller step makes the limits longer by as much.
- The log carries `ALERT suite orgs` from 10 minutes without a successful read.

The 24 hours hold once every replica runs a release that has them. Until then an older replica
stops uploads 15 minutes into an outage, and its reads shorten the limit to one hour for all.
Do not deploy or roll back during an outage: an older release takes the recorded time as it
is, and can go on emptying trash and purging for up to 24 hours after the last read. If you
must, stop every replica, run
`DELETE FROM server_settings WHERE key='orgs_fresh_until'` on the database, then start the
older release: customer orgs answer 503 until it has read them.

### Multi-tenant polling

Only the elected `scheduled-worker` reads the bulk `GET /api/suite/groups` feed, through
`suitedir.GroupChanges`. The first scan starts at `since=0`. The worker then resumes with
the last entry's `revision.id` cursor and the restore generation, including after elected
replica failover. A pass makes one request per page (500 groups per page, up to 30 requests
per 60-second pass), regardless of how many orgs have no changes. There is no fallback to
per-org HTTP reads.

Drive commits each page and its cursor together, then reconciles staged entries per group
once it successfully reaches the tail. A failed fetch or stage is retried at the same
cursor; a failed apply leaves the entry staged and other groups can still apply. A newer
entry replaces the older desired state, including the complete list of desired subjects.
During a backlog or outage, a previously applied grant can remain until reconciliation
catches up. Failed reads do not apply staged grants. Production load and removal latency
at the hosted cell's target size are **unproven**; the load rerun must measure both.

Only active, enabled orgs in served cells with a fresh mirror can apply entries. Entries can
arrive before the org mirror; they stay staged until the mirror admits the org or identifies
it as outside the cell. Never create a workspace or grant a membership across orgs. After
applying a group, keep only subjects with no local account; once a first sign-in creates the
account, an empty successful feed read can materialize that membership. Resolved ineligible
accounts are not retried from the cache. Erasure removes pending subjects and blocks replay.

On `409 org_resync_required` discard unapplied snapshots and unresolved subjects from the
old generation, then rescan from `since=0` with the new generation. This does not archive
or otherwise change a workspace solely because the group is absent from the feed. Only
explicit archived entries archive a workspace. `RESTORE.md` covers a restore of Drive itself.

## Deviations from the contract text

- The picker and fetch (I2) are removed (whole-drive E2E, OQ4 (a)): `/pick`,
  `/api/drive/pick` and `POST /api/suite/kypost/fetch` answer 404.
