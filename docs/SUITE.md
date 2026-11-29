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

KyDrive follows KyIdentity's suite group contract (KyIdentity `docs/SUITE-DIRECTORY.md`,
`GET /api/suite/groups`). Every 60 seconds, when KySignOn is configured, it reads the list with
its own client credentials and reconciles each group, keyed on its ID only, never its name or
slug:

- `active`: one shared workspace for the group (created on first sight, quota 1 GiB, named
  after the group, `Sales (2)` when the name is taken, deleted workspaces included), with a
  local group `suite-group:<id>` granted editor on it. The name follows renames. Members are
  exactly the listed subjects that have an active KyDrive account signed in through KyIdentity;
  others are added at a later poll after their first sign-in. KyDrive administrators and the
  local recovery account are never members, and nobody is made manager.
- `archived`: members removed, then the workspace is deleted recoverably (Workspaces > Deleted
  workspaces): links, service tokens and open editors are revoked, files kept. Turning the group
  on again restores the same workspace.
- A group missing from the list, or a call that fails or is refused, changes nothing.

Suite group workspaces are kept for good: never purged by the trash age and never removed,
even empty. An administrator can restore an archived one from Deleted workspaces, but while
KyIdentity still lists the group as archived the next poll archives it again; likewise an
administrator's delete of an active one is undone at the next poll. Removal delay: a member
removed in KyIdentity loses access within one poll (60 s; longer past 30 orgs, below) plus one reconcile pass
(about a millisecond for one group in the tests). Each change is audited as a
`suite_group.*` drive event with IDs and counts only.

### Multi-tenant polling

KyIdentity has no read across orgs, so a multi-tenant install asks `GET /api/suite/groups`
once per org. Only the elected worker polls (`cmd/server` `startJobs`, the `scheduled-worker`
replica lock), so the load does not grow with replicas. Each 60 s pass asks at most 30 orgs
(`api.SuiteGroupsBudget`), in org ID order after the last one asked (`suite_groups_after` in
`server_settings`, so a new elected worker carries on where the last stopped), wrapping round.
KyIdentity's suite bucket refills 2 calls a second for all of KyDrive's suite calls; a pass
spends at most a quarter of a minute's refill and leaves the rest for the org, erasure and
storage reads. The cost: with more than 30 orgs, a member removed in KyIdentity loses access
within ceil(orgs / 30) minutes, not one (19 minutes at 560 orgs). Before this bound, every org
past about the 120th was refused (HTTP 429) on every pass and never reconciled, and the
refusals starved the org poll.

The endpoint below lifts the bound. It is KyDrive's request to KyIdentity, not yet built.

### Requested: `GET /api/suite/groups` across orgs (`since`/`cursor`)

- **Auth and limits:** as `GET /api/suite/groups` today (client credentials, suite rate
  bucket, `no-store`). Multi-tenant only; a single-tenant install answers `404 not_found` when
  `org_id` is absent and `since` is present, and keeps today's answer otherwise.
- **Request:** no `org_id`; `since=<revision>` (0 lists everything) or `cursor=<next>` from the
  previous page, never both; `limit` 1 to 500, default 100; `restore_generation=<value>` as
  `/api/suite/orgs` defines it, with the same `409 org_resync_required`.
- **Listed:** the caller's suite groups (same entries and rules as today, tombstones included),
  across every org `/api/suite/orgs` tells the caller about, as a full snapshot of each group
  that changed after `since`.
- **Revision:** one install-wide counter. A group's revision rises with every change that
  changes its entry for any caller: name, state, the group's app switches, the org's apps,
  and any change to the entry's `members` (a membership, an account's role, status or
  `effective_app_access`, an account erased). Missing one means a member who keeps access.
- **Response:** ordered by `revision`, then `id`; a full page carries `next`:

```json
{"groups": [{"org_id": "…", "id": "…", "name": "Sales", "slug": "sales", "state": "active",
             "members": ["sub-…"], "revision": 812}],
 "next": "812.…"}
```

- **KyDrive's use:** one call (or one per page) per pass from the elected worker. Each page is
  split by `org_id` and handed to `ReconcileSuiteGroups`, which already acts per group and
  never on absence. The cursor advances only after the page's groups are reconciled, so a
  failed or refused call changes nothing and the next pass asks again from the same place.
  An entry for an org the registry does not hold means KyIdentity listed an org it does not
  tell the caller about (KyDrive reads `/api/suite/orgs` first): it is skipped with an alert.
- **Client:** `ky-primitives/suitedir`, beside `Orgs` (same paging and cursor checks).

## Deviations from the contract text

- The picker and fetch (I2) are removed (whole-drive E2E, OQ4 (a)): `/pick`,
  `/api/drive/pick` and `POST /api/suite/kypost/fetch` answer 404.
