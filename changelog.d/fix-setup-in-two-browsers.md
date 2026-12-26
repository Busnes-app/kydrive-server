Fixed

- **Setting up encryption in two browsers or two tabs at once ends with one key.** The browser that came second
  kept a key that the server refused, also after a reload, until its site data was cleared. It now sets that key
  aside and opens the account's: by itself on a hosted server, else with the recovery key. Two tabs of one
  browser make one key between them.
