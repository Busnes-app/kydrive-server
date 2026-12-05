import { readChoice, saveChoice, watchChoice } from './ky-ui/theme';
import brandBuild from './ky-ui/brand-build.json';
import { profile } from './brand';
import { SYSTEM_THEME, applyThemeVariables, chooseTheme, findPair, findTheme, pairsForBrand, setServerDefaultTheme } from './ky-ui/themes';

// Explicit choices are local to this browser. The saved value is `system` (Busnes following the
// OS), a pair ID (that pair following the OS) or a half ID (a fixed mode). Only the build
// profile's brand pair is offered: Busnes in Ky builds, Heather in Krotri builds.
const KEY = 'ky_theme';
export const THEME_CHOICES = pairsForBrand(profile).map(pair => ({
  pair,
  choices: [
    { mode: 'system', label: 'Match system', value: pair.id === 'busnes-pair' ? SYSTEM_THEME.id : pair.id },
    { mode: 'light', label: 'Light', value: pair.light },
    { mode: 'dark', label: 'Dark', value: pair.dark },
  ],
}));
// ky-ui 0.17.0 replaced Ocean with Keystone and the Ky pair with Damson. A saved choice
// (ID, name or old alias) moves to its replacement once, so nobody lands on a missing theme.
export const RETIRED_THEMES: Readonly<Record<string, readonly string[]>> = {
  'keystone-light': ['white-cliffs', 'White Cliffs', 'Cliffs', 'Ocean Light'],
  'keystone-dark': ['ocean', 'Ocean', 'Ocean Dark'],
  'keystone-pair': ['ocean-pair'],
  'damson-light': ['polished-ky', 'Polished Ky', 'Ky Light'],
  'damson-dark': ['patina-ky', 'Patina Ky', 'patina', 'Patina Ky (base)', 'Ky Dark'],
  'damson-pair': ['ky-pair'],
};
let saved: string | null = null;
try { saved = readChoice(KEY); } catch { /* Storage is optional. */ }
const replacement = Object.keys(RETIRED_THEMES).find(id => saved !== null && RETIRED_THEMES[id].includes(saved));
if (replacement) try { saveChoice(KEY, replacement); } catch { /* Storage is optional. */ }
// The profile default (Krotri: Heather) applies until the user chooses; it is never saved.
setServerDefaultTheme(brandBuild.defaultTheme);
// A theme of the other brand counts as no choice: Heather in a Ky build, and Busnes, `system`
// (Busnes following the OS) included, in a Krotri build, which offers no Busnes card.
const offered = (value: unknown) => {
  const theme = findPair(value) ?? findTheme(value);
  const brand = theme?.id === SYSTEM_THEME.id ? 'ky' : theme && 'brand' in theme ? theme.brand : null;
  return !brand || brand === profile;
};

export function storedTheme(): string {
  let value: unknown = null;
  try { value = readChoice(KEY); } catch { /* Storage is optional. */ }
  return chooseTheme(offered(value) ? value : null);
}

const media = window.matchMedia?.('(prefers-color-scheme: dark)');
export function applyTheme(theme: string, persist = false) {
  const option = findTheme(theme);
  if (!option) return;
  const root = document.documentElement;
  const dark = media?.matches ?? false;
  const resolved = option.id === 'system' ? (dark ? 'busnes-dark' : 'busnes-light') : option.id;
  const named = applyThemeVariables(resolved, root);
  const scheme = named ?? (resolved === 'busnes-light' ? 'light' : 'dark');
  root.dataset.theme = resolved;
  root.dataset.scheme = scheme;
  root.style.colorScheme = scheme;
  // The base warning is a dark-theme amber; light named themes take a darker one.
  if (named === 'light') root.style.setProperty('--warning', '#a16207');
  else root.style.removeProperty('--warning');
  if (persist) try { saveChoice(KEY, findPair(theme)?.id ?? option.id); } catch { /* Storage is optional. */ }
  window.dispatchEvent(new Event('ky:theme'));
}

applyTheme(storedTheme());
watchChoice(KEY, () => applyTheme(storedTheme()));
