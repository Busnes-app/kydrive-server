Fixed

- **The page for people who can only download goes on by itself.** Somebody who signed in to take
  their files out and whose organization works again shortly after, for example because its plan was
  paid, stayed on that page until they signed out. The server already ended that sign-in; the page
  now notices that within a minute or two and signs in again as usual. A download that is running
  then stops and says that the sign-in ended; signed in again and started again, it goes on where it
  was. After signing out in another tab, the page says so and does not sign in again by itself.
