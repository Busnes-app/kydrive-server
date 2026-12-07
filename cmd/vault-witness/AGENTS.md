# Vault witness command

## Purpose
Runs the independent HTTPS witness over a private, durable SQLite database.

## Local Contracts
- Initialize a database explicitly (`-initialize`, plus `-restored` when replacing a witness
  with a new key alongside a KyDrive capsule restore). Serving requires an existing private
  database, a dedicated signing key, a pinned KyDrive publisher key, a rollback marker outside
  `-state-dir` and TLS. `-restore` is the only way past a rollback refusal and the one-time
  upgrade to the marker. The marker's directory is owner-only, not a link, and locked by one
  process; keep it on a volume the state's snapshots never include.
- Keep state and key material separate from KyDrive. The
  [vault runbook](../../docs/VAULT-INTEGRATION.md) owns operator setup and recovery boundaries.

## Verification
Run `go test -race ./internal/vault ./cmd/vault-witness`.
