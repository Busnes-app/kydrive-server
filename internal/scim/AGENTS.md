# SCIM

## Purpose
Adapts the `elimity-com/scim` RFC 7643/7644 server to the local user and group stores for enterprise provisioning from Okta, Azure AD / Microsoft Entra ID, OneLogin, and KySignOn.

## Ownership
Owns local persistence adapters and bearer authentication; the library owns `/scim/v2/Users`, `/scim/v2/Groups`, discovery endpoints, schema validation, filter/PATCH parsing, pagination, and SCIM error serialization.

## Local Contracts
- Content-Type for all SCIM endpoints must be `application/scim+json`.
- Requests must be authenticated with the configured bearer token.
- User de-provisioning via `PATCH` with `active: false` updates user status to `inactive`; user attributes may be named plainly or by their full core-schema URN (`urn:ietf:params:scim:schemas:core:2.0:User:active`), as a path or a value key (`TestSCIMPatchAcceptsSchemaURNPaths`). A `PATCH` or `PUT` without a boolean `active` changes no status (`DirectoryUser.KeepStatus`, decided in the write, not from an earlier read): a paused account stays paused with what it holds, a disabled one disabled (`TestSCIMEditKeepsAPausedAccountPaused`). Only an explicit `active` lifts or ends a pause; SCIM itself never pauses.
- SCIM protocol models and parsing must come from `github.com/elimity-com/scim`; do not add parallel local request/response implementations.

- KyIdentity is the directory authority. Support exact, bounded `externalId` lookup for Users/Groups and replayable PUT membership replacement. External identifiers are immutable; filter attributes must not fall back to substring search.
- User writes go through `store.ApplyDirectoryUser`/`DeleteDirectoryUser`: usernames are validated (`store.ErrInvalidUsername` is `invalidValue`), and disabling revokes sessions and MFA challenges in the same transaction. Reads (`GET /Users`, `userName eq`) return only `sso_provider='scim'` accounts; local and sign-on accounts are invisible.
- Incoming directory roles cannot elevate application administration or replace an explicit operator role grant. Offboarding still disables an application administrator. SCIM user operations cannot modify a local break-glass account. Membership updates use the store’s atomic replacement. `scim.user.create` audits the opaque `user.ID`, never plaintext usernames.

## Verification
- `go test -v ./internal/scim/...`

## Child DOX Index
None.
