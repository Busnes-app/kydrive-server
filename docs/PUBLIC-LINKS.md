# Public links

End-to-end encrypted share links (whole-drive E2E decision 6, "Guest links A"). The owner's
browser encrypts a copy of one file, its name inside, to a fresh key and uploads only the
ciphertext. The link is `/s/#<id>.<key>`: the ID and the key sit in the URL fragment, which
browsers never send, so the server never sees the key or the plaintext.

There are no public links from a folder that people share with each other ([People
folders](VAULT-INTEGRATION.md#people-folders)): the page offers none, so that taking somebody out of the
folder ends their access. The server cannot check this, because it never learns which file a link is a copy
of.

The server stores, per link: its ID, org, owner account, the ciphertext blob (sealed at rest
like every blob, under the org key in multi-tenant mode), size, creation, expiry, revocation
(time, by, reason, and the strike that caused it), the download limit and count. It stores no
file name, file or vault ID, or digest. Code: `internal/drive/publiclinks.go` (drive schema 47),
`internal/api/public_links.go`; the browser half is under [Browser](#browser).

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
positive, not in the future, the first value kept). The org poll records it in the transaction
that applies the org: from `external_send_since` when `external_send` is `ramp` or `plan`, two
top-level fields of an entry of `/api/suite/orgs`, never from `quotas`, which org administrators
can edit. A second later than this server's clock counts as now. Without the fields nothing changes,
and an org without a recorded payment is refused with `payment_required`.

KyDrive and KyIdentity may be updated in either order. The feed lists an org again only when it changes,
so KyDrive also reads the whole list from the start, beside the poll and without closing anything
(`readFirstPayments`, `internal/api/suite_orgs.go`): at its start, then every hour until one reading
told `external_send` for every org (`none` for one that has not paid). `first_payments_read` in
`server_settings` then ends it for all replicas; a poll that lists an org without the field starts it
again. `suitedir.Org` has no such fields yet; `paidOrgs` reads them from the same answer.

A link ends when it expires, reaches its download limit, is revoked, or its owner stops being
an active principal (deactivated, org suspended or disabled). A directory deactivation revokes
every link the account made, as for guest links. A changed or reset password, in KyIdentity or a
local one, and a two-step reset revoke none: the person only signs in again. If somebody else may
have used the account, look through its links and revoke what it didn't make. An upload that was under way
is finished by the owner, signed in again. After a restore of KyIdentity (`sign_in_again`) a link serves
nothing until the account is active again. The hourly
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
| `POST /api/public-links` | `{size, expires_in_days?, max_downloads?}` | 201 `{link: PublicLink, path: "/s/#<id>", upload: "/api/public-links/<id>/upload", chunk_limit}`. Needs a fresh step-up (403 `step_up_required`, as guest links). Sharing off: 403 `{error, code: "public_links_off", reason, until}`. Quota: 413 (`reason` in multi-tenant mode). Unknown fields: 400 |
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
is inactive, answers the same 404 `{"error":"Not found"}`. While the cell cannot vouch for the
link's org (its directory reading is stale, a restore replay is pending or the restore fence
does not serve), a link that would otherwise download answers 503 `{"code":"unavailable"}` with
`Retry-After` and nothing is downloaded or counted; it is not revoked and works again once the
reading is current. Every other link answers the same 404 as without a hold, so the 503 says
nothing a working link would not. Every response under
`/api/public/` and the share page path `/s/` carries `X-Robots-Tag: noindex, nofollow`,
`Cache-Control: no-store` and `Referrer-Policy: no-referrer` (`guestPath`). The page itself
(`/s/` HTML and its `<meta name="robots">`) is the browser half's.

## Browser

The link is `https://<drive>/s/#<id>.<key>`. `<key>` is the text of a fresh age hybrid
identity (ML-KEM-768 + X25519, `AGE-SECRET-KEY-PQ-1…`), one per link. The ciphertext is age,
to that identity's recipient, of an envelope: a 4-byte big-endian header length (1 to 4096),
the JSON header `{"name": "<file name>"}` (unknown fields ignored), then the file's bytes.
Code: `pkg/vaultclient/link.go` (`BeginLinkSeal`, `BeginLinkOpen`), exposed by the vault
WebAssembly (`cmd/vault-browser`) as `linkSealBegin`/`linkSealWrite`/`linkSealEnd` and
`linkOpenBegin`/`linkOpenWrite`/`linkOpenEnd`; these need no account or vault. Both stream in
bounded memory, and an opener returns the name and the last bytes only after age has
authenticated the whole ciphertext, final chunk included: a wrong key, a truncated, tampered or
extended ciphertext, or a bad header fails at the latest at End.

**Making a link** (`web/src/vault/PublicLinkDialog.tsx`, `links.ts`). An editor or manager of
an encrypted workspace sees Public link on a file only while `GET /api/public-links/status`
says `allowed`. The dialog takes the expiry (1 to 30 days, default 7) and the download limit
(1 to 100, default 100); then the browser decrypts the file (`VaultSession.download`), seals it
to a new link key, creates the link (step-up when asked), uploads the ciphertext in
`Content-Range` chunks of at most `min(8 MiB, chunk_limit)` (resuming from `Upload-Offset`),
completes it and shows the URL once with Copy. A failed upload revokes the half-made link.
The name, the key and the plaintext are in no request.

**Managing links** (Settings → Files, `web/src/vault/PublicLinks.tsx`): the account's links
(made, expiry, downloads, size, status) with Revoke, the reason sharing is off (`reason`,
`until`) and each unacknowledged strike warning with Acknowledge. The server keeps no names,
so the list has none.

**The share page** (`web/src/pages/SharePage.tsx`, the same `index.html`, served for `/s` and
`/s/` with the release CSP and SRI, `<meta name="robots" content="noindex,nofollow">`).
`main.tsx` reads the fragment and removes it from the address bar and history
(`history.replaceState`) before any request. The page sends only `<id>`, without credentials
or referrer: `GET /api/public/{id}` for size and expiry, then on Download
`GET /api/public/{id}/content`, decrypted by the WebAssembly and saved under the decrypted name
only after the whole download verified. Any 404 shows the same "This link is not available";
429 says to wait and 503 that the link is temporarily unavailable. `ReportSlot` is
the empty placeholder for the Report button below.


## Staff routes (copyright takedown)

Administrator class `orgAdmin`, except the look-up by link ID below: an administrator (on a multi-tenant install, of the staff org)
who names the customer org in `X-Ky-Org` (400 `org_required` without it); single-tenant
administrators act in the one org. A member is 403. An account or link in another org is 404,
as one that does not exist. Each GET is audited `staff.read`; each write is a drive event in the
customer org carrying the notice ID. A notice ID is 1 to 128 of `A-Z a-z 0-9 . _ : / # -`
(else 400). On a multi-tenant server the three `POST` routes also need a confirmation at KyIdentity from
the last five minutes (403 `step_up_required` without it).

| Method and path | Body | Answer, audit |
|---|---|---|
| `GET /api/staff/public-links?account=<user>` | | `[PublicLink]` with staff fields |
| `GET /api/staff/public-links/{id}` | | `PublicLink` with staff fields, `org_id` and `owner` |
| `GET /api/staff/public-strikes?account=<user>` | | `[Strike]`, removed ones included |
| `POST /api/staff/public-links/takedown` | `{link}` (one link), or `{account}` (all of them), `notice` | `{revoked: n}`; `public_link.takedown account= link= notice= revoked=` |
| `POST /api/staff/public-strikes` | `{account and/or link, notice}` | 201 `Strike`; `public_link.strike account= strike= step= link= notice= revoked=` |
| `POST /api/staff/public-strikes/{strike}/restore` | `{notice}` (the counter-notice) | `{restored: n}`; `public_link.strike_removed account= strike= notice= restored=` |

The look-up by link ID is for a report that names only the link. It takes no `X-Ky-Org` (one that is
sent is ignored) and searches every organisation; the answer's `org_id` is what the other staff
routes need. The read is audited `staff.read` in the link's organisation with `link=`, on a
single-tenant install too; if that record can't be written there is no answer. An unknown or
malformed ID, or a link of a deleted organisation, is 404, with no audit entry as no organisation's
data was read. Like every staff route it also answers while the organisation is suspended or held
because the directory reading is out of date: a report must not wait for either.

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
   operator reads the staff audit), **within a year**: where `KYDRIVE_AUDIT_RETENTION` is set, the
   record is deleted after a year, or after that period if it is longer. The strike stays, and
   sharing stays blocked.

Restore after a valid counter-notice removes the strike (it stops counting) and, unless another
strike still keeps sharing off, restores the unexpired links that strike revoked, except those
taken down or whose owner's credentials were revoked since: a takedown or a deactivation turns a strike-revoked link into a `takedown` or `credentials` one, revoked for
good (its blob is then released). A takedown's `revoked` count includes such links.
Removing a step-3 strike lifts `closed`, but a single-tenant account it deactivated stays
inactive until an administrator reactivates it, and the links of that account stay revoked.

## Report hook (reserved)

`POST /api/public/{id}/report` is reserved for the Report button (worker plover), which sends
the link key only with the reporter's consent. It is not implemented here and answers 404.
