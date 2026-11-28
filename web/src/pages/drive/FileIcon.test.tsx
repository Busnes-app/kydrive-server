import { afterEach, describe, expect, it } from 'vitest';
import { cleanup, render } from '@testing-library/react';
import { FileIcon } from './FileIcon';

afterEach(cleanup);

describe('FileIcon', () => {
  it('shows a type icon and never asks the server for a thumbnail', () => {
    for (const name of ['Photo.JPG', 'notes.md', 'logo.svg', 'README']) {
      const { container } = render(<FileIcon file={{ name }} />);
      expect(container.querySelector('img')).toBeNull();
      expect(container.querySelector('svg.drive-file-icon')).not.toBeNull();
      cleanup();
    }
  });
});
