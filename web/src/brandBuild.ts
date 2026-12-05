// Static brand text for the HTML entries and the install manifest, from ky-ui's generated
// brand-build.json. vite.config.ts applies it at build time with the build profile's product,
// so no page needs JS for its title.
import build from './ky-ui/brand-build.json' with { type: 'json' };

type Drive = typeof build.products.kydrive;

export const brandHtml = (html: string, drive: Drive = build.products.kydrive) => html.replaceAll('%KY_BRAND_TITLE%', drive.title);

export const brandManifest = (json: string, drive: Drive = build.products.kydrive) => JSON.stringify({ ...JSON.parse(json), ...drive.manifest }, null, 2) + '\n';
