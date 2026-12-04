# Public links

End-to-end encrypted share links (whole-drive E2E decision 6, "Guest links A"). The owner's
browser encrypts a copy of one file, its name inside, to a fresh key and uploads only the
ciphertext. The link is `/s/<id>#<key>`: the key sits in the URL fragment, which browsers never
send, so the server never sees it or the plaintext.

The server stores, per link: its ID, org, owner account, the ciphertext blob (sealed at rest
like every blob, under the org key in multi-tenant mode), size, creation, expiry, revocation
(time, by, reason, and the strike that caused it), the download limit and count. It stores no
file name, file or vault ID, or digest. Code: `internal/drive/publiclinks.go` (drive schema 46),
`internal/api/public_links.go`.

## Limits (server-enforced)

| Limit | Value |
|---|---|
| Lifetime | default 7 days, 1 to 30 (`expires_in_days`); more is 400 |
| Downloads | default 100, 1 to 100 (`max_downloads`); more is 400 |
| Size | 1 byte to `KYDRIVE_MAX_FILE_SIZE` (413 above) |
| Quota | the ciphertext counts against the owner's My files quota (single-tenant) or the org pool (multi-tenant) from creation until the blob is released |
| Uploads in progress | 8 per account |
| Bandwidth | 20 GB (20 000 000 000 bytes) of anonymous downloads per account per calendar month (UTC), across all its links. Each download reserves the link's whole size when it starts (there are no Range requests), so an interrupted download still counts. A download that would pass the cap is refused |
| Warm-up | multi-tenant only: none until 7 days after the org's first completed payment; none at all while no payment is recorded. Single-tenant has no warm-up |

The first payment is `drive_orgs.first_payment_completed_at` (Unix seconds), named after
KyIdentity's stored field (KyIdentity PR #384). It is write-once (`drive.RecordFirstPayment`:
positive, not in the future, the first value kept). **KyIdentity must add KyDrive to that
field's audience in `/api/suite/orgs`, and ky-primitives' `suitedir.Org` must decode it,**
before `ApplyOrgs` can record it; until then every hosted org is refused with
`payment_required`. The field must come from KyIdentity's top-level org entry, never from
`quotas`, which org administrators can edit.

A link ends when it expires, reaches its download limit, is revoked, or its owner stops being
an active principal (deactivated, org suspended or not served). A password change, reset or
directory deactivation revokes every link the account made, as for guest links. The hourly
retention pass (`SweepPublicLinks`, from `RunRetention` in `startJobs`) drops uploads that
expired (24 hours) or were revoked before completing, and releases the blob of links that
expired, were exhausted or were revoked other than by a strike. A strike-revoked link keeps its
blob until it expires, so a counter-notice can restore it. Released rows stay a year for the
owner's list and staff, then go. Org purge and a member's erasure delete links, usage and
strikes and remove the blobs; a capsule restore deletes every link (a bearer grant), leaving
the blobs to the orphan sweep.

## Owner routes

Signed-in browser session only (cookie and CSRF header; a Bearer credential never reaches
these paths). Dedicated installer administrators are refused.

| Method and path | Body | Answer |
|---|---|---|
| `GET /api/public-links/status` | | `{allowed, reason?, until?, warnings: [Strike]}`. `reason`: `payment_required`, `warm_up` (`until`), `suspended` (`until`), `closed` |
| `POST /api/public-links/warnings/{strike}/acknowledge` | | 204; 404 if not the caller's |
| `POST /api/public-links` | `{size, expires_in_days?, max_downloads?}` | 201 `{link: PublicLink, path: "/s/<id>", upload: "/api/public-links/<id>/upload", chunk_limit}`. Needs a fresh step-up (403 `step_up_required`, as guest links). Sharing off: 403 `{error, code: "public_links_off", reason, until}`. Quota: 413 (`reason` in multi-tenant mode). Unknown fields: 400 |
| `GET /api/public-links/{id}/upload` | | `PublicLink` while uploading, else 404 |
| `PUT /api/public-links/{id}/upload` | raw chunk, `Content-Range: bytes start-end/total` (`total` = size, at most 64 MiB a chunk) | 204 with `Upload-Offset`; 409 with `Upload-Offset` to resume from |
| `POST /api/public-links/{id}/complete` | | 201 `PublicLink` (`status: "active"`) |
| `GET /api/public-links` | | `[PublicLink]`, newest first |
| `DELETE /api/public-links/{id}` | | 204; 404 if not the caller's or already revoked |

`PublicLink` is `{id, status, size, received, created_at, expires_at, max_downloads, downloads,
revoked_at?, revoke_reason?}`. `status` is `uploading`, `active`, `expired`, `exhausted` or
`revoked`; `revoke_reason` is `owner`, `takedown`, `strike` or `credentials`. Staff answers add
`revoked_by` and `strike`. Times are Unix seconds. IDs are 22 characters of base64url (128
random bits).

## Anonymous routes

No session or cookie is read; no CORS grant. 60 requests a minute per client address
(`public-link:` limiter window, never office-exempt), else 429 with `Retry-After`.

| Method and path | Answer |
|---|---|
| `GET /api/public/{id}` | `{size, expires_at}` |
| `GET /api/public/{id}/content` | the ciphertext, `application/octet-stream`, `Content-Disposition: attachment`, whole body only. Counts one download and reserves its bytes before the first byte. `HEAD` is 405, so it spends nothing |

An unknown, malformed, expired, revoked, exhausted or over-bandwidth link, or one whose owner
is inactive, answers the same 404 `{"error":"Not found"}`. Every response under
`/api/public/` and the share page path `/s/` carries `X-Robots-Tag: noindex, nofollow`,
`Cache-Control: no-store` and `Referrer-Policy: no-referrer` (`guestPath`). The page itself
(`/s/` HTML and its `<meta name="robots">`) is the browser half's.

## Staff routes (copyright takedown)

Administrator class `orgAdmin`: an administrator (on a multi-tenant install, of the staff org)
who names the customer org in `X-Ky-Org` (400 `org_required` without it); single-tenant
administrators act in the one org. A member is 403. An account or link in another org is 404,
as one that does not exist. Each GET is audited `staff.read`; each write is a drive event in the
customer org carrying the notice ID. A notice ID is 1 to 128 of `A-Z a-z 0-9 . _ : / # -`
(else 400).

| Method and path | Body | Answer, audit |
|---|---|---|
| `GET /api/staff/public-links?account=<user>` | | `[PublicLink]` with staff fields |
| `GET /api/staff/public-strikes?account=<user>` | | `[Strike]`, removed ones included |
| `POST /api/staff/public-links/takedown` | `{link}` (one link), or `{account}` (all of them), `notice` | `{revoked: n}`; `public_link.takedown account= link= notice= revoked=` |
| `POST /api/staff/public-strikes` | `{account and/or link, notice}` | 201 `Strike`; `public_link.strike account= strike= step= link= notice= revoked=` |
| `POST /api/staff/public-strikes/{strike}/restore` | `{notice}` (the counter-notice) | `{restored: n}`; `public_link.strike_removed account= strike= notice= restored=` |

`Strike` is `{id, account, notice, link?, step, created_at, created_by, acknowledged,
removed_at?, removed_by?, removed_notice?}`; the owner's warnings omit `account` and
`created_by`.

Repeat-infringer policy: three strikes in twelve months. The step of a new strike is one more
than the account's strikes of the last twelve months that no counter-notice removed, at most 3.

1. Revokes the named link (if any) and shows a warning in `/api/public-links/status` until the
   owner acknowledges it.
2. Revokes every link (uploads included) and refuses new ones for 30 days (`suspended`).
3. Revokes every link and refuses new ones for good (`closed`), and closes the account
   (EULA). Single-tenant: KyDrive deactivates it, ends its sessions and revokes its
   credentials (`account.closed`). Multi-tenant: KyDrive cannot close a KyIdentity account; it
   records `account.close_required account= strike= notice=` in the customer org's audit log
   and blocks sharing. **KyIdentity must act on that event** (it has no feed for it yet: an
   operator reads the staff audit).

Restore after a valid counter-notice removes the strike (it stops counting) and, unless another
strike still keeps sharing off, restores the unexpired links that strike revoked. Removing a
step-3 strike lifts `closed`, but a single-tenant account it deactivated stays inactive until an
administrator reactivates it.

## Report hook (reserved)

`POST /api/public/{id}/report` is reserved for the Report button (worker plover), which sends
the link key only with the reporter's consent. It is not implemented here and answers 404.
