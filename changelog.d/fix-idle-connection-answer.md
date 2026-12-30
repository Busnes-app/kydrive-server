Fixed

- **A request that meets a closed database connection can be sent again.** When PostgreSQL had closed an idle
  connection (`idle_session_timeout`), the next request on it was answered with a general error. It is now
  answered as temporarily unavailable, so programs try again. Nothing had been saved by such a request.
