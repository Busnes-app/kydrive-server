Changed

- **Several people saving in one encrypted workspace no longer get in each other's way.** Each save needs the
  newest state of the workspace, so of two at the same moment one was refused and had to start again. The page
  now waits for its turn first; when that takes more than five seconds, it says how many come before it. With an
  older server, or when the server doesn't answer, it saves as before. What is refused all the same is tried
  up to eight times before the page says so. Most of an upload is sent
  before the turn, so a slow connection holds nobody up. Database schema 65.
