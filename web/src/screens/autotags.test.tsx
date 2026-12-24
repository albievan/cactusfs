import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { describe, expect, it } from 'vitest';

import { fakeApi, json, noContent } from '../test/fakeApi';
import {
  AUTOMATIC_TAG_KEYS,
  emptyRow,
  isAutomaticTag,
  MOST_UPLOAD_TAGS,
  uploadTagsProblem,
  type TagRow,
} from '../ui/tags';
import { ObjectTags } from './ObjectTags';
import { UploadTags } from './UploadTags';

// The tags CactusFS gives an upload itself (ADR-0054): the console says
// what the server does with them, and decides nothing.

const AUTOMATIC = [
  { key: 'filetype', value: 'image' },
  { key: 'original_clientuploadip', value: '192.0.2.7' },
  { key: 'original_filepath', value: 'Holiday/beach.png' },
  { key: 'original_filename', value: 'beach.png' },
];

describe('the keys of the automatic tags', () => {
  it('are the contract’s, recognised in any case, and leave six for an upload', () => {
    expect(AUTOMATIC_TAG_KEYS).toEqual(['original_filepath', 'original_clientuploadip', 'filetype', 'original_filename']);
    expect(isAutomaticTag('FileType')).toBe(true);
    expect(isAutomaticTag('original_filename')).toBe(true);
    expect(isAutomaticTag('Original_FileName')).toBe(true);
    expect(isAutomaticTag('original_name')).toBe(false);
    expect(MOST_UPLOAD_TAGS).toBe(6);
  });

  it('are said in words when an upload gives one, or more than six tags', () => {
    expect(uploadTagsProblem([{ key: 'stage', value: 'a' }])).toBeNull();
    expect(uploadTagsProblem([{ key: 'Filetype', value: 'pdf' }])).toBe(
      'The tag Filetype is set by CactusFS: remove it, or the server refuses the upload.',
    );
    expect(uploadTagsProblem([{ key: 'original_filename', value: 'a.png' }])).toBe(
      'The tag original_filename is set by CactusFS: remove it, or the server refuses the upload.',
    );
    const seven = Array.from({ length: 7 }, (_, i) => ({ key: `k${String(i)}`, value: '' }));
    expect(uploadTagsProblem(seven)).toBe(
      'An upload gives at most 6 tags of its own, not 7: 4 of the 10 are set by CactusFS.',
    );
    expect(uploadTagsProblem(seven.slice(1))).toBeNull();
  });
});

function Upload({ initial }: { initial: TagRow[] }) {
  const [rows, setRows] = useState(initial);
  return (
    <UploadTags bucket="photos" rows={rows} onRows={setRows} active={false} onRequired={() => undefined} disabled={false} />
  );
}

describe('the tags of an upload', () => {
  it('say that CactusFS adds four, and a reserved key typed, in words', () => {
    fakeApi();
    render(<Upload initial={[{ ...emptyRow('filetype'), value: 'pdf' }]} />);
    expect(
      screen.getByText(/at most 6\. CactusFS adds original_filepath, original_clientuploadip, filetype, original_filename itself/),
    ).toBeDefined();
    expect(screen.getByText(/The tag filetype is set by CactusFS/)).toBeDefined();
  });

  it('say so when original_filename is typed', () => {
    fakeApi();
    render(<Upload initial={[{ ...emptyRow('Original_Filename'), value: 'a.png' }]} />);
    expect(screen.getByText(/The tag Original_Filename is set by CactusFS/)).toBeDefined();
  });

  it('say nothing of tags of their own', () => {
    fakeApi();
    render(<Upload initial={[{ ...emptyRow('stage'), value: 'draft' }]} />);
    expect(screen.queryByText(/is set by CactusFS/)).toBeNull();
  });
});

describe('the tags of an object', () => {
  it('shows those CactusFS set read-only, edits only the others, and keeps them when the others are removed', async () => {
    const api = fakeApi({
      'GET /buckets/photos/object/tags': () =>
        json(200, { version_id: 'null', tags: [...AUTOMATIC, { key: 'stage', value: 'draft' }] }),
      'GET /tags': () => json(200, { definitions: [] }),
      'DELETE /buckets/photos/object/tags': () => noContent(),
    });
    render(<ObjectTags bucket="photos" objectKey="beach.png" />);

    expect(await screen.findByText('Holiday/beach.png')).toBeDefined();
    expect(screen.getAllByText('(set by CactusFS)')).toHaveLength(4);
    expect(screen.getByText('original_filename').nextElementSibling?.textContent).toBe('beach.png (set by CactusFS)');
    const stage = screen.getByText('draft').closest('dd');
    expect(stage?.textContent).toBe('draft');

    fireEvent.click(screen.getByRole('button', { name: 'Edit tags' }));
    const group = await screen.findByRole('group', { name: 'Tags of beach.png' });
    // Only the object's own tag is in the editor.
    const keys = [...group.querySelectorAll('input')].map((input) => input.value);
    expect(keys).toContain('stage');
    expect(keys).not.toContain('filetype');
    expect(keys).not.toContain('original_filename');
    expect(screen.getByText(/4 of this one's are set by CactusFS and kept, which leaves 6/)).toBeDefined();

    fireEvent.click(screen.getByRole('button', { name: 'Remove tags' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, remove tags' }));
    await waitFor(() => {
      expect(api.callsTo('DELETE', '/buckets/photos/object/tags')).toHaveLength(1);
    });
    expect(await screen.findByText('Removed every tag of this object but those set by CactusFS.')).toBeDefined();
    expect(screen.getByText('Holiday/beach.png')).toBeDefined();
    expect(screen.queryByText('draft')).toBeNull();
  });

  it('offers no row past the room the automatic tags leave', async () => {
    const own = Array.from({ length: 5 }, (_, i) => ({ key: `k${String(i)}`, value: 'v' }));
    fakeApi({
      'GET /buckets/photos/object/tags': () => json(200, { version_id: 'null', tags: [...AUTOMATIC, ...own] }),
      'GET /tags': () => json(200, { definitions: [] }),
    });
    render(<ObjectTags bucket="photos" objectKey="beach.png" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Edit tags' }));
    const add = await screen.findByRole('button', { name: 'Add a tag' });
    expect((add as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(add);
    expect((screen.getByRole('button', { name: 'Add a tag' }) as HTMLButtonElement).disabled).toBe(true);
  });
});
