import { afterEach, describe, expect, it } from 'vitest';
import { cleanup, render, screen } from '@testing-library/react';
import { profile } from '../brand';
import { AppHeader } from './AppHeader';
import { PersonalSettings } from '../pages/PersonalSettings';

afterEach(cleanup);

const everyday = { display_name: 'Ada Lovelace', username: 'ada', role: 'user', sso_provider: 'oidc' };
const admin = { display_name: 'Administrator', username: 'admin', role: 'admin', sso_provider: 'oidc' };

// `npm test` runs this file under both Ky and Krotri profiles.
describe(`user role display (${profile} profile)`, () => {
  it('hides the Everyday account role line in the sidebar footer only on Krotri', () => {
    const { container } = render(
      <AppHeader
        appName="KyDrive"
        activeTab="drive"
        onTabChange={() => {}}
        user={everyday}
        onLogout={() => {}}
        workspaces={[]}
        selectedWorkspace=""
        onWorkspaceSelect={() => {}}
      />,
    );
    expect(container.querySelector('.ky-user-name')?.textContent).toBe('Ada Lovelace');
    if (profile === 'krotri') {
      expect(container.querySelector('.ky-user-role')).toBeNull();
      expect(screen.queryByText(/everyday account/i)).toBeNull();
    } else {
      expect(container.querySelector('.ky-user-role')?.textContent).toBe('Everyday account');
    }
  });

  it('keeps the Administrator role line in the sidebar footer on both profiles', () => {
    const { container } = render(
      <AppHeader
        appName="KyDrive"
        activeTab="drive"
        onTabChange={() => {}}
        user={admin}
        onLogout={() => {}}
        workspaces={[]}
        selectedWorkspace=""
        onWorkspaceSelect={() => {}}
      />,
    );
    expect(container.querySelector('.ky-user-name')?.textContent).toBe('admin');
    expect(container.querySelector('.ky-user-role')?.textContent).toBe('Administrator');
  });

  it('applies the same rule to PersonalSettings', () => {
    const { container, rerender } = render(
      <PersonalSettings section="account" user={everyday} openInNewTab={false} onOpenInNewTabChange={() => {}} />,
    );
    const intro = () => container.querySelector('.settings-intro')?.textContent;
    if (profile === 'krotri') {
      expect(intro()).toBe('Signed in as Ada Lovelace (ada).');
      expect(screen.queryByText(/everyday account/i)).toBeNull();
    } else {
      expect(intro()).toBe('Signed in as Ada Lovelace (ada), an everyday account.');
    }

    rerender(<PersonalSettings section="account" user={admin} openInNewTab={false} onOpenInNewTabChange={() => {}} />);
    expect(intro()).toBe('Signed in as admin, an administrator.');
  });
});
