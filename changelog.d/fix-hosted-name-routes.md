Changed

- **A server that stores only encrypted files takes no readable file or folder names either.** Making a
  folder, renaming, moving and copying through the routes for unencrypted workspaces are refused there with
  `403` and the code `e2e_only`, like uploads already are, and "Shared with me" no longer offers them. Encrypted
  workspaces keep their own way, where names are sealed before they leave the browser. Servers you run
  yourself are unchanged.
