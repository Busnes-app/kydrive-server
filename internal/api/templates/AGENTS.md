# Blank drawing template

## Purpose
Embedded starting bytes for new Excalidraw whiteboards.

## Ownership
The parent API package owns `driveNewDocument`, publication and authentication. This directory owns the blank template asset.

## Local Contracts
- Keep the template blank, without scripts, external resources or user metadata.
- `blank.excalidraw` is minimal standard Excalidraw scene JSON.
- Blank DOCX, XLSX, PPTX, Markdown and RTF templates went with Euro-Office (whole-drive E2E decision 10).
- Template bytes are published through normal workspace authorization, quotas and immutable versions.

## Work Guidance

## Verification
- `TestNewDocumentsUseWorkspacePermissions` exercises the template through the real API, refuses the removed kinds and rejects other workspace credentials.

## Child DOX Index
None.
