Fixed

- **People whose username is a long mail address can sign in.** KyDrive takes usernames of up to 254 characters from the directory, instead of 128. On PostgreSQL, a migration widens the column at the first start.
