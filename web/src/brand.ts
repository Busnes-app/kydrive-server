// Display names and the brand line, from ky-ui's brand.json (vite.config.ts swaps in
// brand-krotri.json for KY_BRAND=krotri). The display name never comes from KY_APP_NAME: that
// is the KyRecovery capsule identity and stays "KyDrive".
import brand from './ky-ui/brand.json';

/** The build profile: Ky for every public build, Krotri for the private hosted build. */
export const profile: 'ky' | 'krotri' = __KY_BRAND__;

export const names = {
  drive: brand.products.kydrive.name,
  mail: brand.products.kypost.name,
  account: brand.products.kyidentity.name,
};

/** Said in the settings: whose code a browser runs, and how the phone apps differ. */
export const TRUST_TEXT = [brand.strings.browserTrustLine, brand.strings.phoneAppsLine, brand.strings.phoneSignInLine]
  .filter(Boolean)
  .join(' ');

/** Whom a person asks for help, as part of a sentence: a Krotri build is only ever run by its operator. */
export const askForHelp = brand.suite === 'Ky' ? 'tell your administrator' : `contact ${brand.suite} support`;

/** The sign-in and About line. The Krotri build is only ever run by busnes.app LLC, so it always
 * shows the operator line; a Ky build shows it when the install says so (its line is the same). */
export const brandLine = (operated: boolean) => operated || profile === 'krotri' ? brand.strings.operatorLine : brand.strings.technologyLine;
