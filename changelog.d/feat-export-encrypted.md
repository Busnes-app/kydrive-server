Added

- **Download all my files.** The files view has a button that saves the newest version of every
  file, with its real name and folders, from every encrypted workspace that is ticked. Chrome and
  Edge on a computer save straight into a chosen folder; other browsers make zip files of about
  1 GiB, saved one at a time. A file that is too large for the browser (3.5 GiB without a folder,
  500 MiB on a phone) is named before the download starts. Each file is checked before it counts
  as saved; damaged or missing ones, and names that had to change for Windows, macOS or a zip,
  are in a list at the end that can be saved. A stopped download goes on where it was, unless the
  person signed out in between, and one
  that meets a limit of requests or an outage waits and goes on. When the sign-in ends, the dialog
  says so and offers a new one, and the files that are ready are still offered. The files are saved
  without encryption, and with the date of the download: encrypted files carry no other.
- **People can download their encrypted files after their organization stops.** On the shared
  service, a sign-in while a deletion is scheduled opened a zip file of My files; encrypted files
  could not be taken out. It now opens a page with **Download all my files**, which opens the
  encrypted workspaces the person may open and saves their files as above; a My files that is not
  encrypted keeps its zip file. The same page opens for a suspended organization while KyIdentity's
  list says its people may export (`export` in `/api/suite/orgs`; 30 days after a plan ends or is
  refunded, and while a payment is late). Nothing can be changed there: the browser is linked for
  reading only, and only until the sign-in ends, after one hour or when KyIdentity says that
  the organization is stopped. The page still checks the files
  against the person's other devices, and names the day on which the account is deleted when
  KyIdentity gives it. A folder that a restore closed is refused as a whole, with a text that says
  so. Database schema 63; needs a KyIdentity with the export sign-in for suspended organizations,
  which lets that sign-in read the record of the person's other devices.
- **Download all my files asks about a workspace it can't vouch for.** One this browser has
  nothing to compare with, or one restored without some changes, was left out with a note to open it
  first; the dialog now asks, and includes it after a yes. It asks the same way when a colleague has a
  new key, or when this browser has to be checked again.
- **The page opens its encrypted folders again after the browser closed its key store.** One failed
  opening of the store blocked them until a reload (ky-ui 0.22.1).
