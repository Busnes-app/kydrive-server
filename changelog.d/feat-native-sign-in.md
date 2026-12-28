Added

- **The server side of signing in to Drive on an Android phone**, for multi-tenant servers with
  encrypted workspaces. It is off unless `KY_ANDROID_ASSETLINKS_JSON` names the app, and the app that
  uses it comes later. The person signs in at KyIdentity in the browser and the phone gets a link that
  only reads. It opens files for a day after each sign-in, and signing out at KyIdentity ends that
  sooner. The phone is listed in Settings like any linked phone and can be unlinked there. Set it only
  when every replica runs this release: an older one refuses the phone.
