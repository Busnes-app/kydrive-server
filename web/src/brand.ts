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

/** The sign-in and About line. The Krotri build is only ever run by busnes.app LLC, so it always
 * shows the operator line; a Ky build shows it when the install says so (its line is the same). */
export const brandLine = (operated: boolean) => operated || profile === 'krotri' ? brand.strings.operatorLine : brand.strings.technologyLine;

/** Whom a person asks for help, for the end of a sentence. */
export const askForHelp = profile === 'ky' ? 'tell your administrator' : `please contact ${brand.suite} support`;
