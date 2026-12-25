Changed

- **An upload whose page was closed too early is finished the next time.** An upload saves the file
  and then puts it into its folder. A page that closed in between left the file in no folder, where
  nobody could find it. The browser now remembers, sealed, where the file belongs, and puts it there
  when the workspace is opened again in the same browser. If the folder is gone or the person may not
  write there any more, the page says so and offers another folder or to discard the file. It also
  says that the server deletes a file that is in no folder after 30 days. Signing out, here or by
  the server, forgets the place. If the page closed before all of the file was sent, it names the file and asks to
  choose it again.
