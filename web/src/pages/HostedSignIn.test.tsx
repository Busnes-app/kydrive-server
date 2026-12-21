import React from 'react';
import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { HostedSignIn } from './HostedSignIn';
import { profile } from '../brand';

afterEach(() => {
  cleanup();
  history.replaceState(null, '', '/');
});

it('starts hosted SSO once without rendering any prompt and retains the route', () => {
  history.replaceState(null, '', '/?view=files#/settings/devices');
  const begin = vi.fn();
  render(<React.StrictMode><HostedSignIn signedOut={false} begin={begin} /></React.StrictMode>);
  expect(begin).toHaveBeenCalledTimes(1);
  expect(begin).toHaveBeenCalledWith('/api/sso/kysignon/login?web=1&return=%2F%3Fview%3Dfiles%23%2Fsettings%2Fdevices');
  expect(screen.queryByRole('textbox')).toBeNull();
  expect(screen.queryByLabelText('Password')).toBeNull();
  expect(screen.queryByRole('button')).toBeNull();
});

it('does not restart automatically after a refused callback or a recent redirect', () => {
  history.replaceState(null, '', '/login?return=%2Fwhiteboard.html%3Ffile%3Dtest&sso_failed=1');
  const begin = vi.fn();
  render(<HostedSignIn signedOut={false} begin={begin} />);
  expect(begin).not.toHaveBeenCalled();
  expect(screen.getByRole('heading', { name: 'Couldn’t sign in' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
  expect(begin).toHaveBeenCalledExactlyOnceWith('/api/sso/kysignon/login?web=1&return=%2Fwhiteboard.html%3Ffile%3Dtest&retry=1');
});

it('does not re-enter SSO automatically on deliberate sign-out', () => {
  const begin = vi.fn();
  render(<HostedSignIn signedOut begin={begin} />);
  expect(begin).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Sign in again' }));
  expect(begin).toHaveBeenCalledExactlyOnceWith('/api/sso/kysignon/login?web=1&return=%2F&retry=1');
});

it('ends the signed-out page with the legal footer, with the notice in the hosted build', () => {
  const { container } = render(<HostedSignIn signedOut begin={vi.fn()} />);
  const footer = container.querySelector('main.ky-auth > .ky-legal-footer:last-child');
  expect(footer).not.toBeNull();
  const krotri = profile === 'krotri';
  expect(footer?.querySelector('.ky-legal-line')?.textContent).toBe(krotri ? 'Krotri, built on Ky\u00a0Technologies.' : 'Built on Ky Technologies.');
  expect([...footer!.querySelectorAll('a')].map(a => a.textContent)).toEqual(krotri ? ['EULA', 'Privacy Policy'] : []);
  expect(screen.queryByRole('note')?.textContent ?? null).toBe(krotri ? "Code not verified: you're trusting Krotri's server for this page." : null);
});
