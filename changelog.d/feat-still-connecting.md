Changed

- **An encrypted workspace opens by itself after a server was busy.** When a server answers `429` while a person
  opens a workspace or a file, waits for their list of shared folders or looks for people, the page waits a little
  and starts that over, for about a minute. After 5 seconds of opening it says "Still connecting…". If it lasts
  longer, the page says that the server is busy and to try again in a minute. Before, the first such answer ended it.
