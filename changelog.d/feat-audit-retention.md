Added

- **A period for audit records.** `KYDRIVE_AUDIT_RETENTION`, for example `8760h`, deletes audit records
  and activity older than that, hourly and in small steps. The newest activity entry stays,
  and requests to close an account stay for at least a year. Without the setting nothing is deleted, as before
  (`docs/DEPLOYMENT.md`, "How long audit records are kept").
