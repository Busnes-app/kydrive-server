Added

- **Hosted phone sign-ins can upload files and manage folders in their own encrypted My files workspace.** Phone links remain refused on shared encrypted workspaces, permanent purges, key/membership/recovery/editor routes, and plaintext routes. `pkg/vaultmobile` adds gomobile-bound encrypted `CreateFolder`, `RenameItem`, `MoveItem`, `SetTrashed`, and streaming resumable `UploadFile` under durable write intents and vault turns.
