import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { useState } from 'react';
import { describe, expect, it, vi } from 'vitest';

import { fakeApi, json, refusal, type Call, type FakeApi, type Handler } from '../test/fakeApi';
import { SubBucketTree } from './SubBucketTree';

const CREATED = '2026-12-15T09:00:00Z';

/** The sub-buckets of bucket catalogue the tests begin with, by the path of the one they are in ("" for the bucket). */
const TREE: Record<string, string[]> = {
  '': ['a', 'b', 'c'],
  a: ['x', 'y'],
  'a/x': ['deep'],
  'a/x/deep': [],
  'a/y': [],
  b: [],
  c: ['z'],
  'c/z': [],
};

/**
 * Answers `GET /buckets/catalogue/subbucket-pages` as the API does: the
 * children of `parent` (the first level without it) whose names begin with
 * `prefix`, after `start_after`, at most `limit` of them, with
 * `next_start_after` when more follow. The paths in `denied` are refused
 * with 403, as for a caller who may see nothing of them.
 */
function pages(tree: Record<string, string[]>, denied: string[] = []): Handler {
  return (call) => {
    const parent = call.query.get('parent') ?? '';
    if (denied.includes(parent)) {
      return refusal(403, 'AccessDenied', 'Access denied');
    }
    const names = tree[parent];
    if (names === undefined) {
      return refusal(404, 'NoSuchSubBucket', 'No such sub-bucket');
    }
    const prefix = call.query.get('prefix') ?? '';
    const after = call.query.get('start_after');
    const limit = Number(call.query.get('limit') ?? '1000');
    const fit = names.filter((name) => name.startsWith(prefix) && (after === null || name > after)).sort();
    const page = fit.slice(0, limit);
    return json(200, {
      items: page.map((name) => ({ name, path: parent === '' ? name : `${parent}/${name}`, created_at: CREATED })),
      ...(fit.length > limit ? { next_start_after: page[page.length - 1] } : {}),
    });
  };
}

/** A node whose sub-buckets are those of `tree`, nesting at most `maxDepth` levels. */
function node(tree = TREE, { maxDepth = 15, denied = [] as string[] } = {}): FakeApi {
  return fakeApi({
    'GET /settings/sub-buckets': () => json(200, { max_depth: maxDepth }),
    'GET /buckets/catalogue/subbucket-pages': pages(tree, denied),
  });
}

/** The reads of pages so far, with the parent each was of. */
function readsOf(api: FakeApi): Call[] {
  return api.callsTo('GET', '/buckets/catalogue/subbucket-pages');
}

interface HarnessProps {
  initial?: string;
  onChoose?: (path: string) => void;
  pageSize?: number;
}

/** The tree as a form keeps it: the path chosen is the value shown. */
function Harness({ initial = '', onChoose, pageSize }: HarnessProps) {
  const [value, setValue] = useState(initial);
  return (
    <SubBucketTree
      bucket="catalogue"
      value={value}
      label="Target sub-bucket"
      crumbsLabel="Where the copies go"
      tail="<item>/<GUID>.<ext>"
      pageSize={pageSize}
      onChange={(path) => {
        onChoose?.(path);
        setValue(path);
      }}
    />
  );
}

function tree() {
  return screen.getByRole('tree', { name: 'Target sub-bucket' });
}

function item(name: string): HTMLElement {
  return within(tree()).getByRole('treeitem', { name });
}

/** Opens or closes a node with its toggle, as a mouse does. */
function toggle(name: string) {
  const toggler = item(name).querySelector(':scope > .sbt-row > .sbt-toggle');
  if (toggler === null) {
    throw new Error(`${name} has no toggle`);
  }
  fireEvent.click(toggler);
}

/** Chooses a node by its row, as a mouse does. */
function choose(name: string) {
  const row = item(name).querySelector(':scope > .sbt-row');
  if (row === null) {
    throw new Error(`${name} has no row`);
  }
  fireEvent.click(row);
}

function crumbs(): string {
  return screen.getByRole('navigation', { name: 'Where the copies go' }).textContent;
}

function press(key: string) {
  const at = document.activeElement;
  if (at === null) {
    throw new Error('nothing has the keyboard');
  }
  fireEvent.keyDown(at, { key });
}

function focusedName(): string | null {
  return document.activeElement?.getAttribute('aria-label') ?? null;
}

describe('the tree of sub-buckets', () => {
  it('is all closed at first, the bucket its root and chosen, and reads nothing but the depth', async () => {
    const api = node();
    render(<Harness />);

    const root = item('catalogue');
    expect(root.getAttribute('aria-expanded')).toBe('false');
    expect(root.getAttribute('aria-selected')).toBe('true');
    expect(root.getAttribute('aria-level')).toBe('1');
    expect(root.getAttribute('tabindex')).toBe('0');
    expect(root.querySelector('.bi-caret-right-fill')).not.toBeNull();
    expect(root.querySelector('.bi-bucket')).not.toBeNull();
    expect(within(tree()).getAllByRole('treeitem')).toHaveLength(1);
    expect(within(tree()).queryByRole('group')).toBeNull();
    expect(crumbs()).toBe('catalogue › <item>/<GUID>.<ext>');
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/sub-buckets')).toHaveLength(1);
    });
    expect(readsOf(api)).toHaveLength(0);
  });

  it('reads the sub-buckets inside a node when it is opened or chosen, with its parent, and shows them closed', async () => {
    const api = node();
    const chosen = vi.fn();
    render(<Harness onChoose={chosen} />);

    toggle('catalogue');
    expect(await within(tree()).findByRole('treeitem', { name: 'a' })).toBeDefined();
    const [first] = readsOf(api);
    expect(first?.query.has('parent')).toBe(false);
    expect(first?.query.get('limit')).toBe('100');
    expect(item('catalogue').getAttribute('aria-expanded')).toBe('true');
    expect(item('catalogue').querySelector('.bi-caret-down-fill')).not.toBeNull();
    for (const name of ['a', 'b', 'c']) {
      expect(item(name).getAttribute('aria-expanded')).toBe('false');
      expect(item(name).getAttribute('aria-level')).toBe('2');
      expect(item(name).querySelector('.bi-folder')).not.toBeNull();
    }
    // Opening reads; nothing is chosen.
    expect(chosen).not.toHaveBeenCalled();

    // Choosing a node chooses it and reads what is inside it.
    choose('a');
    expect(chosen).toHaveBeenLastCalledWith('a');
    expect(await within(tree()).findByRole('treeitem', { name: 'x' })).toBeDefined();
    expect(readsOf(api)[1]?.query.get('parent')).toBe('a');
    expect(item('a').getAttribute('aria-selected')).toBe('true');
    expect(item('a').getAttribute('aria-expanded')).toBe('true');
    expect(item('a').querySelector('.bi-folder2-open')).not.toBeNull();
    expect(item('x').getAttribute('aria-level')).toBe('3');
    expect(crumbs()).toBe('catalogue › a › <item>/<GUID>.<ext>');

    // And down, as far as there are sub-buckets.
    choose('x');
    expect(await within(tree()).findByRole('treeitem', { name: 'deep' })).toBeDefined();
    expect(readsOf(api)[2]?.query.get('parent')).toBe('a/x');
    expect(crumbs()).toBe('catalogue › a › x › <item>/<GUID>.<ext>');

    // Closed and opened again, a level is not read again.
    toggle('a');
    expect(within(tree()).queryByRole('treeitem', { name: 'x' })).toBeNull();
    toggle('a');
    expect(item('x')).toBeDefined();
    expect(readsOf(api)).toHaveLength(3);
  });

  it('takes the toggle from a node whose read came back empty', async () => {
    node();
    render(<Harness />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'b' });

    toggle('b');
    await waitFor(() => {
      expect(item('b').hasAttribute('aria-expanded')).toBe(false);
    });
    expect(item('b').querySelector('.bi-caret-right-fill, .bi-caret-down-fill')).toBeNull();
    expect(item('b').querySelector('.bi-folder')).not.toBeNull();
    expect(within(item('b')).queryByRole('group')).toBeNull();
  });

  it('offers Load more and a filter for a level with more pages', async () => {
    const api = node();
    render(<Harness pageSize={2} />);
    toggle('catalogue');

    const more = await within(tree()).findByRole('treeitem', { name: 'Load more sub-buckets of bucket catalogue' });
    expect(within(tree()).queryByRole('treeitem', { name: 'c' })).toBeNull();
    expect(screen.getByRole('searchbox', { name: 'Filter the sub-buckets of bucket catalogue' })).toBeDefined();
    fireEvent.click(more.querySelector('.sbt-row') ?? more);

    expect(await within(tree()).findByRole('treeitem', { name: 'c' })).toBeDefined();
    expect(readsOf(api)[1]?.query.get('start_after')).toBe('b');
    expect(readsOf(api)[1]?.query.get('limit')).toBe('2');
    expect(within(tree()).queryByRole('treeitem', { name: /^Load more/ })).toBeNull();
    // The filter stays, for a level that had more than one page.
    expect(screen.getByRole('searchbox', { name: 'Filter the sub-buckets of bucket catalogue' })).toBeDefined();
    // A level of one page has neither.
    choose('a');
    await within(tree()).findByRole('treeitem', { name: 'x' });
    expect(screen.queryByRole('searchbox', { name: 'Filter the sub-buckets of a' })).toBeNull();
  });

  it('asks for the names that begin with what is typed in the filter of a level', async () => {
    const api = node({ ...TREE, '': ['a', 'b', 'c', 'ca', 'cb'] });
    render(<Harness pageSize={2} />);
    toggle('catalogue');
    const filter = await screen.findByRole('searchbox', { name: 'Filter the sub-buckets of bucket catalogue' });

    fireEvent.change(filter, { target: { value: 'c' } });
    await waitFor(() => {
      expect(within(tree()).queryByRole('treeitem', { name: 'a' })).toBeNull();
    });
    const asked = readsOf(api).filter((call) => call.query.get('prefix') === 'c');
    expect(asked).toHaveLength(1);
    expect(asked[0]?.query.has('start_after')).toBe(false);
    expect(item('c')).toBeDefined();
    expect(item('ca')).toBeDefined();
    // Two of three: the next page of the filtered level.
    fireEvent.click(item('Load more sub-buckets of bucket catalogue').querySelector('.sbt-row') ?? tree());
    expect(await within(tree()).findByRole('treeitem', { name: 'cb' })).toBeDefined();
    const last = readsOf(api).at(-1);
    expect(last?.query.get('prefix')).toBe('c');
    expect(last?.query.get('start_after')).toBe('ca');

    fireEvent.change(filter, { target: { value: 'q' } });
    expect(await screen.findByText('No sub-bucket of bucket catalogue you may see begins with q.')).toBeDefined();
    // Filtered to nothing is not a leaf: the level keeps its toggle.
    expect(item('catalogue').getAttribute('aria-expanded')).toBe('true');
  });

  it('is moved through with the keyboard, one row taking the Tab key', async () => {
    const chosen = vi.fn();
    node();
    render(<Harness onChoose={chosen} />);
    item('catalogue').focus();

    // Right opens a closed node, then goes to its first child.
    press('ArrowRight');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    expect(focusedName()).toBe('catalogue');
    press('ArrowRight');
    expect(focusedName()).toBe('a');
    press('ArrowDown');
    expect(focusedName()).toBe('b');
    press('ArrowDown');
    expect(focusedName()).toBe('c');
    press('ArrowDown');
    expect(focusedName()).toBe('c');
    press('ArrowUp');
    expect(focusedName()).toBe('b');
    press('Home');
    expect(focusedName()).toBe('catalogue');
    press('End');
    expect(focusedName()).toBe('c');
    // Only the row the keyboard is on is in the Tab order.
    expect(
      within(tree())
        .getAllByRole('treeitem')
        .filter((row) => row.getAttribute('tabindex') === '0')
        .map((row) => row.getAttribute('aria-label')),
    ).toEqual(['c']);

    // Enter chooses, and opens what is chosen.
    press('Home');
    press('ArrowDown');
    press('Enter');
    expect(chosen).toHaveBeenLastCalledWith('a');
    await within(tree()).findByRole('treeitem', { name: 'x' });
    expect(item('a').getAttribute('aria-expanded')).toBe('true');
    // Left closes an open node, then goes to its parent.
    press('ArrowLeft');
    expect(item('a').getAttribute('aria-expanded')).toBe('false');
    expect(focusedName()).toBe('a');
    press('ArrowLeft');
    expect(focusedName()).toBe('catalogue');
    // Space chooses too: the bucket itself.
    press(' ');
    expect(chosen).toHaveBeenLastCalledWith('');
    expect(item('catalogue').getAttribute('aria-selected')).toBe('true');
    expect(item('a').getAttribute('aria-selected')).toBe('false');
    // Right on a leaf does nothing.
    press('ArrowDown');
    press('ArrowDown');
    expect(focusedName()).toBe('b');
    press('Enter');
    await waitFor(() => {
      expect(item('b').hasAttribute('aria-expanded')).toBe(false);
    });
    press('ArrowRight');
    expect(focusedName()).toBe('b');
    // Left on a leaf goes to its parent.
    press('ArrowLeft');
    expect(focusedName()).toBe('catalogue');
  });

  it('reaches Load more with the keyboard, and Enter loads it, the keyboard going to what it brought', async () => {
    node();
    render(<Harness pageSize={2} />);
    item('catalogue').focus();
    press('ArrowRight');
    await within(tree()).findByRole('treeitem', { name: /^Load more/ });
    press('End');
    expect(focusedName()).toBe('Load more sub-buckets of bucket catalogue');
    press('Enter');
    await within(tree()).findByRole('treeitem', { name: 'c' });
    await waitFor(() => {
      expect(focusedName()).toBe('c');
    });
    // Typing in the filter is not moving in the tree.
    const filter = screen.getByRole('searchbox', { name: 'Filter the sub-buckets of bucket catalogue' });
    filter.focus();
    fireEvent.keyDown(filter, { key: 'Home' });
    expect(document.activeElement).toBe(filter);
  });

  it('carries the attributes of a WAI-ARIA tree', async () => {
    node();
    render(<Harness initial="a" />);
    await within(tree()).findByRole('treeitem', { name: 'x' });

    expect(tree().tagName).toBe('UL');
    const groups = within(tree()).getAllByRole('group');
    expect(groups).toHaveLength(2);
    for (const row of within(tree()).getAllByRole('treeitem')) {
      expect(row.getAttribute('aria-level')).toMatch(/^[1-3]$/);
      expect(row.getAttribute('aria-selected')).toBe(row.getAttribute('aria-label') === 'a' ? 'true' : 'false');
      expect(row.getAttribute('tabindex')).toBe(row.getAttribute('aria-label') === 'a' ? '0' : '-1');
    }
    // The chosen node's children sit in its group, a level down.
    expect(within(groups[1] ?? tree()).getAllByRole('treeitem').map((row) => row.getAttribute('aria-level'))).toEqual([
      '3',
      '3',
    ]);
    // Every icon is decoration.
    for (const icon of tree().querySelectorAll('i.bi')) {
      expect(icon.closest('[aria-hidden="true"]')).not.toBeNull();
    }
  });

  it('never asks for an object: it reads only the pages of sub-buckets and the depth', async () => {
    const api = node(TREE, { maxDepth: 15 });
    render(<Harness pageSize={2} />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    fireEvent.click(item('Load more sub-buckets of bucket catalogue').querySelector('.sbt-row') ?? tree());
    await within(tree()).findByRole('treeitem', { name: 'c' });
    choose('a');
    await within(tree()).findByRole('treeitem', { name: 'x' });
    choose('x');
    await within(tree()).findByRole('treeitem', { name: 'deep' });
    choose('deep');
    await waitFor(() => {
      expect(item('deep').hasAttribute('aria-expanded')).toBe(false);
    });
    choose('c');
    await within(tree()).findByRole('treeitem', { name: 'z' });

    expect(api.calls.length).toBeGreaterThan(5);
    for (const call of api.calls) {
      expect(call.method).toBe('GET');
      expect(['/settings/sub-buckets', '/buckets/catalogue/subbucket-pages']).toContain(call.path);
      expect(call.path).not.toMatch(/object/);
    }
  });

  it('shows a node at the deployment’s depth, and does not let it be chosen, saying why', async () => {
    const chosen = vi.fn();
    node(TREE, { maxDepth: 2 });
    render(<Harness onChoose={chosen} />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    choose('a');
    const x = await within(tree()).findByRole('treeitem', { name: 'x' });
    expect(chosen).toHaveBeenLastCalledWith('a');

    // x is at level 2: what is made inside it would be at 3.
    expect(within(x).getByText('too deep to choose')).toBeDefined();
    const why = document.getElementById(x.getAttribute('aria-describedby') ?? '');
    expect(why?.textContent).toBe(
      'a/x cannot be chosen: what is made inside it would be at level 3, deeper than the 2 levels this deployment allows.',
    );
    choose('x');
    expect(chosen).toHaveBeenCalledTimes(1);
    expect(item('a').getAttribute('aria-selected')).toBe('true');
    expect(x.getAttribute('aria-selected')).toBe('false');
    expect(screen.getByText(/^a\/x cannot be chosen/, { selector: 'p' })).toBeDefined();
    // Nor with the keyboard; it is still reached, and opened with its toggle.
    x.focus();
    fireEvent.keyDown(x, { key: 'Enter' });
    expect(chosen).toHaveBeenCalledTimes(1);
    toggle('x');
    expect(await within(tree()).findByRole('treeitem', { name: 'deep' })).toBeDefined();
    // a, at level 1, could be chosen; the bucket always can.
    expect(item('a').hasAttribute('aria-describedby')).toBe(false);
    expect(item('catalogue').hasAttribute('aria-describedby')).toBe(false);
  });

  it('lets the API decide when the depth cannot be read', async () => {
    const chosen = vi.fn();
    fakeApi({
      'GET /settings/sub-buckets': () => refusal(403, 'AccessDenied', 'Access denied'),
      'GET /buckets/catalogue/subbucket-pages': pages(TREE),
    });
    render(<Harness onChoose={chosen} />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    choose('a');
    await within(tree()).findByRole('treeitem', { name: 'x' });
    choose('x');
    expect(chosen).toHaveBeenLastCalledWith('a/x');
    expect(screen.queryByText('too deep to choose')).toBeNull();
  });

  it('says of a level the caller may not see (403) that they may not, and nothing more', async () => {
    node(TREE, { denied: ['c'] });
    render(<Harness />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'c' });
    choose('c');

    expect(await within(item('c')).findByText('You may not see the sub-buckets of c.')).toBeDefined();
    expect(item('c').getAttribute('aria-expanded')).toBe('true');
    expect(screen.queryByRole('alert')).toBeNull();
    expect(within(tree()).queryByRole('treeitem', { name: 'z' })).toBeNull();
  });

  it('shows a saved path opened, finding a sub-bucket on it that is beyond the first page by its name', async () => {
    const api = node();
    render(<Harness initial="c/z" pageSize={2} />);

    const z = await within(tree()).findByRole('treeitem', { name: 'z' });
    expect(z.getAttribute('aria-selected')).toBe('true');
    expect(z.getAttribute('tabindex')).toBe('0');
    expect(item('catalogue').getAttribute('aria-expanded')).toBe('true');
    expect(item('c').getAttribute('aria-expanded')).toBe('true');
    // c was found by its name, not by reading every page before it.
    const found = readsOf(api).find((call) => call.query.get('prefix') === 'c');
    expect(found?.query.get('limit')).toBe('1');
    expect(found?.query.has('parent')).toBe(false);
    expect(readsOf(api).some((call) => call.query.has('start_after'))).toBe(false);
    // Shown in its place among those read; Load more still reads what follows.
    expect(
      within(tree())
        .getAllByRole('treeitem')
        .filter((row) => row.getAttribute('aria-level') === '2')
        .map((row) => row.getAttribute('aria-label')),
    ).toEqual(['a', 'b', 'c', 'Load more sub-buckets of bucket catalogue']);
    expect(crumbs()).toBe('catalogue › c › z › <item>/<GUID>.<ext>');
    await waitFor(() => {
      expect(z.hasAttribute('aria-expanded')).toBe(false);
    });
  });
});
