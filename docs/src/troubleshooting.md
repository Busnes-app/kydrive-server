# Troubleshooting

- **SSO succeeds but files are inaccessible:** verify SCIM provisioning, exact subject/externalId binding and workspace grants.
- **Owner cannot administer:** directory provisioning does not grant application administration; verify the explicit directory-role grant.
- **Editor fails to save:** check the editor's authenticated HTTPS connection, configured origins and the user's current grants.
- **KyIdentity is down (hosted service):** signed-in people keep reading, uploading, moving and deleting files for up to 24 hours, with uploads limited to the storage last granted; nobody can sign in anew, and automatic emptying of trash and old versions pauses after an hour. After 24 hours KyDrive answers "temporarily unavailable" until KyIdentity is back. Stay signed in and linked: nothing is removed, and work resumes by itself.
- **"A change this device cancelled was saved anyway" (or "one of your devices"):** the encrypted workspace stays closed for this account, in every browser. Its files are still on the server, and nothing was deleted. Other members can still open it: ask one of them to download the files, and a manager to put them into a new workspace. An administrator can't lift the refusal or open the files, and another browser, clearing its data or resetting the device record doesn't help. If nobody else is a member, as with **My files**, there is no way yet to open it again: keep the browser's data and report it.
- **Quota is full:** retained versions and trash count too. Review retention deliberately; do not remove blobs or Restic snapshots behind the application.
- **Recovery restores metadata but files are missing:** restore the exact bound bulk snapshot using the runbook.
- **Assessing readiness:** verify live identity, HTTPS, editor, and restore flows on your target deployment. A local build or browser fixture does not establish production readiness.

When reporting a problem, include the product version, platform, failed task and a redacted error. Exclude pairing links, device secrets, recovery codes, custodian shares and private content.
