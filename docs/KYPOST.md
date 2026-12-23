# KyPost: saving files from mail

[Permissions](PERMISSIONS.md) · [Security](../SECURITY.md)

KyPost saves mail attachments into a person's My files. KyDrive is the resource owner: it decides whether a
person allows it and what KyPost may do. This is section C of the suite integration contract
(wave 1, 2026-11-14) and sections I2, J and K (wave 2); this file is KyDrive's durable copy. Both sides change together.

## Removed under whole-drive E2E (28 Nov 2026)

These needed the KyDrive server to read file bytes or to hand out organisation links, which
whole-drive end-to-end encryption rules out (decisions doc, decision 6 and the owner's OQ4
answer (a)). Their routes answer 404, and KyPost must stop calling them:

- **Section C, the link route** (`POST /api/suite/kypost/links`, event `kypost.drive.link`),
  both audiences: organisation links are dropped (decision 6), and a guest link the server
  makes cannot carry the file key.
- **Section K, guest links through KyPost**: the `audience:"guest"` link, the person's
  KyPost guest-link switch (`guest_policy`, `guest_links` on `/api/drive/kypost`; PUT takes
  only `enabled`) and status' `guest_links` and `guest_max_days`.
- **Section I2, fetch** (`POST /api/suite/kypost/fetch`, event `kypost.drive.fetch`): the
  server can no longer read the file. Attaching from KyDrive will need a signed client that
  decrypts first.
- **Section J, Email a link** from a file's menu in KyDrive: it made an organisation link. Its
  replacement is a guest link the person's own client makes, with the key in the URL
  fragment; it comes with the encrypted tree.

The picker went too ([SUITE.md](SUITE.md)): its link mode made organisation links and its
copy mode fed fetch. `drive_peer_guest`, `drive_peer_picks` and `drive_link_users` stay unused until a later schema version drops them; `drive_links` keeps
guest links.

## Pairing

KyDrive and KyPost share one secret, the pair secret, and every server-to-server request is
signed with `ky-primitives/syncauth` v1 under it.

- **From the environment:** `KYDRIVE_KYPOST_URL` (`https://host`, nothing else) and
  `KYDRIVE_KYPOST_SECRET_FILE` (a private file holding at least 32 bytes). Either without the
  other, or a bad value, fails startup.
- **Otherwise from KyIdentity:** `suitedir.Peer(ctx, "kypost")` with KyDrive's own sign-in
  client (`KY_KYSIGNON_ISSUER`, `_CLIENT_ID`, `_SECRET`), once at startup (5 s), then hourly;
  a failure retries from one minute, doubling to an hour. KyIdentity answering `no_peer` or
  refusing the client unlinks at once; an unreachable KyIdentity keeps the current link. A
  signature that fails under a KyIdentity link asks KyIdentity again, at most once a minute,
  since the secret may have rotated.
- The secret lives in memory only and is never logged. **Server settings → System → KyPost**
  shows whether KyPost is connected, how, its address, or why not.
- KyDrive never calls KyPost, so it makes no outbound request to it and has no
  `KYDRIVE_KYPOST_ALLOW_PRIVATE` (see Deviations).

## The switch

**Settings → Files → Let KyPost save my mail attachments**, shown while KyPost is paired. It
is on by default when KyIdentity paired the apps and off when the environment did; a stored
choice wins. Off, every route below answers 409 `sharing_off` (status answers
`"enabled":false`), including uploads with tickets issued earlier. The switch is read again
inside the transaction that publishes a file, so an upload still streaming
when it is turned off publishes nothing; its staged bytes and ticket are removed. The same
check refuses a write once the pairing it came under has ended or changed address or secret
(404 `kypost_off`). Each ticket also records a keyed fingerprint of the pairing that issued
it (HMAC under the pair secret of source and address, never the secret); after a rotation or
re-pairing an old ticket answers 404 `kypost_off` and is removed with any staged bytes.

## Where files go

Into the person's own My files, folder `Mail attachments`, made at its root on first use. It
is an ordinary folder: the person can rename or move it within My files and it stays KyPost's
folder; trashed or purged, the next upload makes a new one (a live root folder already named
`Mail attachments` is adopted; a file holding the name makes `Mail attachments (2)`). A name
already taken in it gets ` (2)`, ` (3)` before the extension, at the first byte and again at
completion if it was taken meanwhile. Saved files are ordinary files of that person:
encrypted at rest, versioned, in the change feed and quota, audited as theirs
(`kypost.file_saved`, with `peer=kypost` and the ticket ID).

## Signed routes

| Event type | Route |
|---|---|
| `kypost.drive.ticket` | `POST /api/suite/kypost/upload-tickets` |
| `kypost.drive.status` | `POST /api/suite/kypost/status` |

Every request is checked in this order; refusals are `{"error","code"}`:

| Status | Code | When |
|---|---|---|
| 429 | `rate_limited` | Over 600 signed requests a minute from one address (before any check), or the per-user limit below. `Retry-After` set. |
| 404 | `kypost_off` | Not paired. |
| 401 | `bad_signature` | Signature, timestamp (±5 minutes) or event type wrong, or a body over 64 KiB. |
| 200 | (`{"outcome":"duplicate"}`) | A verified replay of an event ID already accepted: not acted on again. |
| 400 | `bad_body` | Not JSON, or no `sub`/`issuer`. Multi-tenant: or no `org_id`. |
| 404 | `no_user` | `issuer` is not KyDrive's KyIdentity, or no active account is linked to `sub` (sign-in or SCIM), or it is a dedicated installer administrator. Multi-tenant: or the account is in another org than `org_id` (also audited as `tenancy.org_mismatch`, `entry=kypost`). |
| 403 | `org_not_active` | The account exists, but its organization is not active in KyDrive (suspended, deletion scheduled) or the app is turned off for it. It works again when the organization does, so keep the connection. An upload to a ticket gets the same answer. |
| 429 | `rate_limited` | Per user: tickets 60 a minute, status 120. |
| 409 | `sharing_off` | The person's switch is off (not for status). |

An event refused with 429 or a 5xx is forgotten by the replay guard, so KyPost's retry under
the same event ID is processed. Each verified request is audited with IDs only
(`kypost.ticket`, `kypost.status`; resource `event:<id>`, details `outcome=ok`
or `refused=<code>`). Unsigned refusals are not audited, so nobody can fill the audit log.

### Upload ticket

```json
{"sub":"…","issuer":"…","name":"report.pdf","size":7340032}
```

201:

```json
{"upload_url":"https://drive.example/api/suite/upload/<ticket>","expires":"2026-11-14T15:04:05Z","max_chunk":67108864}
```

The ticket is 256 random bits (43 base64url characters), stored as SHA-256 only, for one file
of exactly `size` bytes (0 allowed) named `name`, for that person, valid 15 minutes, at most 8
live per person. Refusals: 400 `bad_body` (name rules as for ordinary uploads, and the name
with ` (100)` added must still fit 255 bytes; size missing or negative), 413 `too_large`
(over `KYDRIVE_MAX_FILE_SIZE`), 507 `quota` (more than My files has free now), 429
`too_many_tickets`.

### Upload

`PUT <upload_url>` with the raw bytes. No cookie, no CSRF token, no signature: the ticket is
the credential. Up to `max_chunk` bytes in one request with `Content-Length` equal to `size`;
larger files in `Content-Range: bytes start-end/size` chunks of at most `max_chunk`, in
order, to the same URL. Each request's `Content-Length` must equal its range and is enforced
while streaming. The bytes go through KyDrive's ordinary resumable upload session, sealed on
disk as they arrive; the session expires with the ticket and the hourly sweep discards the
partial bytes.

| Status | Code / body | When |
|---|---|---|
| 201 | `{"file_id":"…","name":"report (2).pdf","size":7340032}` | The last bytes: the file is published and the ticket spent. If this answer is lost, send the same last request again: for 15 minutes after the save it gets the same answer while the file is still in the person's KyPost folder, and nothing is saved twice. |
| 204 | `Upload-Offset: <received>` | A chunk stored; send the next. |
| 403 | `bad_origin` | An `Origin` other than the paired KyPost's. |
| 404 | `kypost_off` / `not_found` | Not paired / ticket unknown, expired, or spent more than 15 minutes ago, or its file is saved and was since moved out of the folder or deleted. After a last request whose answer was lost, this can mean the file is saved: do not start again without asking the person. |
| 409 | `sharing_off` | The person's switch is off. |
| 409 | `conflict` | A chunk not at the received offset (`Upload-Offset` says where to resume). |
| 400 | `bad_range` / `size_mismatch` | A malformed range or one whose total is not `size` / a body that is not exactly its declared length. |
| 413 | `too_large` | A request over `max_chunk`. |
| 507 | `quota` | My files has no room at completion. |
| 429 | `rate_limited` | 240 a minute per address, 600 a minute per person. |

This one route answers CORS for exactly the paired KyPost origin: `Access-Control-Allow-Origin`
reflected, `Allow-Methods: PUT, OPTIONS`, `Allow-Headers: Content-Type, Content-Range`,
`Expose-Headers: Upload-Offset`, never credentials, `Vary: Origin`, `Referrer-Policy:
no-referrer`. KyDrive's global CORS and CSP are unchanged.

### Status

`{"sub":"…","issuer":"…"}` → 200
`{"enabled":true,"free_bytes":123,"max_file_bytes":123}`.
`free_bytes` is My files' free quota (0 while the switch is off); `max_file_bytes` is
`KYDRIVE_MAX_FILE_SIZE`.

## Viewing copies (removed)

Viewing copies are removed (whole-drive E2E decisions 6 and 10, 28 Nov 2026): they needed
Euro-Office to read the attachment on the server. `POST /api/suite/kypost/view-tickets`,
`PUT /api/suite/view/<ticket>`, `/view.html`, `/api/drive/view-copies/{id}/editor` and
`/close` and `GET /api/editor/view/{id}` answer 404, and status no longer carries `viewer`.
KyPost must stop offering **Open**. `drive_view_copies` stays unused until a later schema
version drops it.

## Multi-tenant mode

Only on a multi-tenant KyDrive, which startup still refuses (tenancy design, build plan step 6).
Every signed body carries the account's top-level `org_id`, as KyPost's `docs/KYDRIVE.md`
sends it, and KyDrive acts only for an account in that org (table above). The pair secret is
per pair, not per org, so the check limits a stolen secret to accounts whose subject and org it
can name together. A single-tenant KyDrive ignores `org_id`.

Tickets store files KyDrive can read, so a multi-tenant KyDrive answers both ticket routes,
`POST /api/suite/kypost/upload-tickets` and the upload, 403 `e2e_only` before any other check,
until KyPost encrypts attachments into a drop box (whole-drive E2E 6, KyPost A). Status still
answers.

## What KyPost can do with the pair secret

The routes act through a peer context (`internal/drive/access.go`). It holds no rank:
reading, listing, downloading, moving, trashing, purging, sharing,
links of any kind, credentials, settings and every shared workspace are refused, and
`peer_access_test.go` proves each refusal. It may only add new files directly in the person's
Mail attachments folder.

## Deviations from the contract text

- No `KYDRIVE_KYPOST_ALLOW_PRIVATE`: KyDrive makes no request to KyPost, so there is nothing
  for it to allow. KyIdentity's KyPost URL must still be `https://host`.
- The upload route's answers other than the final 201 are KyDrive's (table above):
  intermediate chunks answer 204 with `Upload-Offset`, exposed to the browser through CORS.
