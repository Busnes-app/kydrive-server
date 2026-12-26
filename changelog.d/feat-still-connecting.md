Changed

- **An encrypted workspace opens by itself after a server was busy.** While a person opens a workspace, a file or
  their list of shared folders, a request that a server answers with `429` waits and is sent again, for about a
  minute. After 5 seconds the page says "Still connecting…". If it lasts longer, the page says that the server is
  busy and to try again in a minute. Before, the first such answer ended it.
