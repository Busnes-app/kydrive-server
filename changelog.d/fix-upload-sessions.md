Changed

- **Turning on encryption for a workspace cancels its unfinished uploads.** What was already sent of them is
  deleted at once, and the app uploads the file again, encrypted. Whatever isn't encrypted is refused there
  with `409` as before, now with the code `workspace_encrypted`, and a file sent in one request is refused
  before it is read. On a server that stores only encrypted files, people can again cancel an upload of their
  own that is left from before.
