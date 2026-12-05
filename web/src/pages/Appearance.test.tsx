import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { profile } from '../brand';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

// theme.ts applies the saved choice on import, so each case imports it afresh.
async function page(saved: string | null) {
  vi.resetModules();
  localStorage.clear();
  if (saved !== null) localStorage.setItem('ky_theme', saved);
  const { Appearance } = await import('./Appearance');
  render(<Appearance />);
}
const root = document.documentElement;
// The build's brand pair (ky-launch#11): Busnes in Ky builds, Heather in Krotri builds, which
// is also the default, following the OS. `npm test` runs this file for both profiles.
const krotri = profile === 'krotri';
const BRAND = krotri ? 'Heather' : 'Busnes';
const OTHER = krotri ? 'busnes-light' : 'heather-light';
const brandLight = krotri ? 'heather-light' : 'busnes-light';
const radio = (pair: string, mode: RegExp) =>
  within(screen.getByRole('group', { name: pair })).getByRole('radio', { name: mode }) as HTMLInputElement;

describe('Appearance', () => {
  beforeEach(() => { delete root.dataset.theme; root.removeAttribute('style'); });

  it('offers the build brand pair and five suite pairs, the brand pair following the OS by default', async () => {
    await page(null);
    expect(screen.getByRole('group', { name: 'Theme' })).toBeTruthy();
    for (const pair of [BRAND, 'Matter', 'Keystone', 'Forest', 'Damson', 'Nord']) {
      expect(within(screen.getByRole('group', { name: pair })).getAllByRole('radio').map(r => r.closest('label')?.textContent)).toEqual(['Match system', 'Light', 'Dark']);
    }
    expect(screen.queryByRole('group', { name: krotri ? 'Busnes' : 'Heather' })).toBeNull();
    expect(screen.getAllByRole('radio')).toHaveLength(18);
    expect(screen.getAllByRole('radio').filter(r => (r as HTMLInputElement).checked)).toEqual([radio(BRAND, /^Match system/)]);
    expect(root.dataset.theme).toBe(brandLight);
    expect(localStorage.getItem('ky_theme')).toBeNull();
    expect(document.querySelector('.ky-appearance [style]')).toBeNull();
    // Only the selected segment carries the check mark.
    expect(document.querySelectorAll('.appearance-mode svg')).toHaveLength(1);
    expect(radio(BRAND, /^Match system/).closest('label')?.querySelector('svg')).toBeTruthy();
  });

  it('keeps an earlier saved half ID as a fixed mode and applies its palette', async () => {
    await page('nord');
    expect(radio('Nord', /^Dark/).checked).toBe(true);
    expect(root.dataset.theme).toBe('nord');
    expect(root.style.getPropertyValue('--line-strong')).toBe('#5e81ac');
    expect(localStorage.getItem('ky_theme')).toBe('nord');
  });

  it('saves a fixed half, then a pair following the OS, then the brand light half', async () => {
    await page(null);
    fireEvent.click(radio('Keystone', /^Dark/));
    expect(localStorage.getItem('ky_theme')).toBe('keystone-dark');
    expect(root.dataset.theme).toBe('keystone-dark');
    expect(root.style.getPropertyValue('--bg')).toBe('#13141f');
    fireEvent.click(radio('Keystone', /^Match system/));
    expect(localStorage.getItem('ky_theme')).toBe('keystone-pair');
    expect(root.dataset.theme).toBe('keystone-light');
    expect(radio('Keystone', /^Match system/).checked).toBe(true);
    fireEvent.click(radio(BRAND, /^Light/));
    expect(localStorage.getItem('ky_theme')).toBe(brandLight);
    expect(root.dataset.theme).toBe(brandLight);
    // Busnes is the base palette: no inline colours. Heather is a named theme.
    expect(root.style.getPropertyValue('--bg') === '').toBe(!krotri);
    expect(root.style.colorScheme).toBe('light');
  });

  it('moves a retired saved choice to its replacement once: patina is Damson Dark', async () => {
    await page('patina');
    expect(radio('Damson', /^Dark/).checked).toBe(true);
    expect(localStorage.getItem('ky_theme')).toBe('damson-dark');
    expect(root.style.getPropertyValue('--ink-strong')).toBe('#f2f0f7');
    cleanup();
    await page('ocean-pair');
    expect(radio('Keystone', /^Match system/).checked).toBe(true);
    expect(localStorage.getItem('ky_theme')).toBe('keystone-pair');
    cleanup();
    await page('Paper Clean');
    expect(radio('Nord', /^Light/).checked).toBe(true);
    expect(root.style.getPropertyValue('--bg')).toBe('#eceff4');
  });

  it('resets a removed saved ID, or the other brand\'s theme, to the brand pair following the OS', async () => {
    for (const saved of ['sky', OTHER]) {
      await page(saved);
      expect(radio(BRAND, /^Match system/).checked).toBe(true);
      expect(root.dataset.theme).toBe(brandLight);
      cleanup();
    }
  });

  it('re-resolves a saved pair when the OS scheme changes', async () => {
    const media = Object.assign(new EventTarget(), { matches: false });
    vi.stubGlobal('matchMedia', () => media);
    await page('forest-pair');
    expect(radio('Forest', /^Match system/).checked).toBe(true);
    expect(root.dataset.theme).toBe('forest-light');
    media.matches = true;
    media.dispatchEvent(new Event('change'));
    expect(root.dataset.theme).toBe('forest');
    expect(root.style.getPropertyValue('--bg')).toBe('#142018');
    expect(localStorage.getItem('ky_theme')).toBe('forest-pair');
  });
});
