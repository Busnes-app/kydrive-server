# Vault staging gateway

## Purpose
Own the fail-closed CryptPad transport and its isolated Compose deployment.

## Local Contracts
- Netflux rules target the pinned relay version. Unknown commands, room targets, peer messages
  and raw relay HTTP routes are refused. A room lease authorizes the connection and each frame.
  Renewal requires the same binding, device, principal and edit role.
- Checkpoint uploads use an edit lease and a signed blob reservation. Forward the body
  only after KyDrive admits its byte charge. KyDrive owns persistence and publication.
- Blobs are fetched by canonical ID after KyDrive confirms the signed binding. The gateway never
  forwards client credentials upstream. Its public traffic uses TLS. Only the gateway joins both
  the edge and the internal relay networks.
- Room history is charged by measurement (decision 9A): the gateway's own relay session reads
  `GET_FILE_SIZE` and reports it to KyDrive signed with the relay admin key, and deletes the
  rooms KyDrive retires with admin `REMOVE_DOCUMENT`. Edit checks carry the org's bytes admitted
  and not yet covered by a measurement, reserved before the check. Never expose that session or its commands to clients.
- Stage with synthetic data. The runbook owns the installed-client and release gates.

## Verification
CI runs `node --test deploy/vault-gateway/*.test.mjs`; set `KY_TEST_RELAY` to run `relay.test.mjs` against the pinned relay. Run the staging acceptance in `../../docs/VAULT-INTEGRATION.md`.
