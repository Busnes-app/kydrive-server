Changed

- **A two-step reset in KyIdentity, or a changed or reset local KyDrive password, only asks the person to sign
  in again.** Their guest and public links and the links' contents stay; before, all were revoked. Linked
  computers and phones get the plain refusal of an expired link, keep their files and are linked again. If the
  account is disabled or deleted within a year, they hear of it, after a changed local password too. Sessions,
  waiting link codes and service tokens end as before. The same goes for an account that KyIdentity marks
  `sign_in_again` after its own restore: its links serve nothing until it is active again. Disabling or deleting
  an account still ends all of them.
- **A two-step reset goes by KyIdentity's time and counts once:** a sign-in, device or service token from after
  it stays, also when KyIdentity sends the reset again.
- An upload to a public link is only finished by an owner who is signed in.
