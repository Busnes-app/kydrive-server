// Zentri.me display names and the brand line, from ky-ui's brand.json. The display name never
// comes from KY_APP_NAME: that is the KyRecovery capsule identity and stays "KyDrive".
import brand from './ky-ui/brand.json';

export const names = {
  drive: brand.products.kydrive.name,
  mail: brand.products.kypost.name,
  account: brand.products.kyidentity.name,
};

/** The sign-in and About line; only an install busnes.app LLC operates names the operator. */
export const brandLine = (operated: boolean) => operated ? brand.strings.operatorLine : brand.strings.technologyLine;
