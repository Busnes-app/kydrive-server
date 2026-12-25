Changed

- **`GET /api/drive/files/{id}` also answers `digest` and `modified`,** as the lists do, so an app can check a
  file that was shared by itself.
- **On a hosted (multi-tenant) KyDrive, being in a group gives no access.** Such a server doesn't follow
  KyIdentity's groups, so it no longer counts memberships an older version left. Self-hosted servers don't
  change.
