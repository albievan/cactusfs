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

/** A node whose sub-buckets are those of `tree`; the paths in `denied` are refused with 403. */
function node(tree = TREE, { denied = [] as string[] } = {}): FakeApi {
  return fakeApi({ 'GET /buckets/catalogue/subbucket-pages': pages(tree, denied) });
}

/** The reads of pages so far, with the parent each was of. */
function readsOf(api: FakeApi): Call[] {
  return api.callsTo('GET', '/buckets/catalogue/subbucket-pages');
}

interface HarnessProps {
  initial?: string;
  /** The deployment's depth, as the caller read it; undefined when it could not be. */
  maxDepth?: number;
  onChoose?: (path: string) => void;
  pageSize?: number;
}

/** The tree as a form keeps it: the path chosen is the value shown. */
function Harness({ initial = '', onChoose, pageSize, maxDepth = 15 }: HarnessProps) {
  const [value, setValue] = useState(initial);
  return (
    <SubBucketTree
      bucket="catalogue"
      value={value}
      label="Target sub-bucket"
      crumbsLabel="Where the copies go"
      tail="<item>/<GUID>.<ext>"
      pageSize={pageSize}
      maxDepth={maxDepth}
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
  it('is all closed at first, the bucket its root and chosen, and reads nothing', async () => {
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
    await new Promise((resolve) => setTimeout(resolve, 20));
    // The depth is the caller's to read, once (Transformations reads it).
    expect(api.calls).toHaveLength(0);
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
    expect(await within(tree()).findByText('No sub-bucket of bucket catalogue you may see begins with q.')).toBeDefined();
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

  it('never asks for an object: it reads only the pages of sub-buckets', async () => {
    const api = node(TREE);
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
      expect(call.path).toBe('/buckets/catalogue/subbucket-pages');
      expect(call.path).not.toMatch(/object/);
    }
  });

  it('shows a node at the deployment’s depth, and does not let it be chosen, saying why', async () => {
    const chosen = vi.fn();
    node(TREE);
    render(<Harness onChoose={chosen} maxDepth={2} />);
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

  it('lets the API decide when the depth could not be read', async () => {
    const chosen = vi.fn();
    node(TREE);
    render(
      <SubBucketTree bucket="catalogue" value="" label="Target sub-bucket" onChange={chosen} />,
    );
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

/** A request held by the fake API until the test answers it. */
interface Held {
  call: Call;
  answer: (response: Response) => void;
}

/**
 * A node whose answers are those of `tree`, except the requests `hold`
 * picks: those wait until the test answers them, as a slow node would.
 */
function slowNode(tree: Record<string, string[]>, hold: (call: Call) => boolean): { api: FakeApi; held: Held[] } {
  const held: Held[] = [];
  const answer = pages(tree);
  const api = fakeApi({
    'GET /buckets/catalogue/subbucket-pages': (call) =>
      hold(call)
        ? (new Promise<Response>((resolve) => {
            held.push({ call, answer: resolve });
          }) as unknown as Response)
        : answer(call),
  });
  return { api, held };
}

/** Lets the answers given so far be taken in. */
async function settle() {
  await new Promise((resolve) => setTimeout(resolve, 20));
}

function summaries(parent: string, names: string[]) {
  return names.map((name) => ({ name, path: parent === '' ? name : `${parent}/${name}`, created_at: CREATED }));
}

function filterOf(where: string): HTMLElement {
  return screen.getByRole('searchbox', { name: `Filter the sub-buckets of ${where}` });
}

describe('the tree of sub-buckets, when answers are slow, late or refused', () => {
  const FOUR = { ...TREE, '': ['a', 'b', 'c', 'ca'] };

  it('drops a Load more answered after the filter changed', async () => {
    const { held } = slowNode(FOUR, (call) => call.query.get('start_after') === 'b' && !call.query.has('prefix'));
    render(<Harness pageSize={2} />);
    toggle('catalogue');
    fireEvent.click(item(await nameOfMore()).querySelector('.sbt-row') ?? tree());
    await waitFor(() => {
      expect(held).toHaveLength(1);
    });

    fireEvent.change(filterOf('bucket catalogue'), { target: { value: 'c' } });
    expect(await within(tree()).findByRole('treeitem', { name: 'ca' })).toBeDefined();
    held[0]?.answer(json(200, { items: summaries('', ['zz']) }));
    await settle();
    expect(within(tree()).queryByRole('treeitem', { name: 'zz' })).toBeNull();
    expect(within(tree()).getByRole('treeitem', { name: 'c' })).toBeDefined();
  });

  it('drops a Load more that failed after the filter changed', async () => {
    const { held } = slowNode(FOUR, (call) => call.query.get('start_after') === 'b' && !call.query.has('prefix'));
    render(<Harness pageSize={2} />);
    toggle('catalogue');
    fireEvent.click(item(await nameOfMore()).querySelector('.sbt-row') ?? tree());
    await waitFor(() => {
      expect(held).toHaveLength(1);
    });
    fireEvent.change(filterOf('bucket catalogue'), { target: { value: 'c' } });
    await within(tree()).findByRole('treeitem', { name: 'ca' });
    held[0]?.answer(refusal(500, 'InternalError', 'Internal error'));
    await settle();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it("keeps a later filter's answer when an earlier one's comes after it", async () => {
    const { held } = slowNode(FOUR, (call) => call.query.get('prefix') === 'a');
    render(<Harness pageSize={2} />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: /^Load more/ });

    fireEvent.change(filterOf('bucket catalogue'), { target: { value: 'a' } });
    await waitFor(() => {
      expect(held).toHaveLength(1);
    });
    fireEvent.change(filterOf('bucket catalogue'), { target: { value: 'c' } });
    expect(await within(tree()).findByRole('treeitem', { name: 'ca' })).toBeDefined();
    held[0]?.answer(json(200, { items: summaries('', ['a']) }));
    await settle();
    expect(within(tree()).queryByRole('treeitem', { name: 'a' })).toBeNull();
    expect(within(tree()).getByRole('treeitem', { name: 'ca' })).toBeDefined();
  });

  it("keeps a later filter's answer when an earlier one fails after it", async () => {
    const { held } = slowNode(FOUR, (call) => call.query.get('prefix') === 'a');
    render(<Harness pageSize={2} />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: /^Load more/ });
    fireEvent.change(filterOf('bucket catalogue'), { target: { value: 'a' } });
    await waitFor(() => {
      expect(held).toHaveLength(1);
    });
    fireEvent.change(filterOf('bucket catalogue'), { target: { value: 'c' } });
    await within(tree()).findByRole('treeitem', { name: 'ca' });
    held[0]?.answer(refusal(503, 'Unavailable', 'Unavailable'));
    await settle();
    expect(within(tree()).queryByText(/could not be read/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  });

  it('says that a nested level could not be read (503), and reads it again when asked', async () => {
    let refuse = true;
    const answer = pages(TREE);
    fakeApi({
      'GET /buckets/catalogue/subbucket-pages': (call) => {
        if (call.query.get('parent') === 'a' && refuse) {
          refuse = false;
          return refusal(503, 'Unavailable', 'Unavailable');
        }
        return answer(call);
      },
    });
    render(<Harness />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    choose('a');

    expect(await within(item('a')).findByText('The sub-buckets of a could not be read.')).toBeDefined();
    const why = document.getElementById(item('a').getAttribute('aria-describedby') ?? '');
    expect(why?.textContent).toBe('The sub-buckets of a could not be read.');
    expect((await screen.findByRole('alert')).textContent).toContain('metadata level 12');
    // The way to read it again is outside the tree, whose groups hold only treeitems.
    const again = screen.getByRole('button', { name: 'Try again' });
    expect(tree().contains(again)).toBe(false);
    fireEvent.click(again);
    expect(await within(tree()).findByRole('treeitem', { name: 'x' })).toBeDefined();
    expect(item('a').hasAttribute('aria-describedby')).toBe(false);
  });

  it('says that a node of an older release answered a nested level, rather than show the first level inside it', async () => {
    let older = true;
    const answer = pages(TREE);
    fakeApi({
      'GET /buckets/catalogue/subbucket-pages': (call) => {
        if (call.query.get('parent') === 'a' && older) {
          // A release before nesting ignores `parent`, lists the first level and names no path.
          older = false;
          return json(200, { items: TREE['']?.map((name) => ({ name, created_at: CREATED })) });
        }
        return answer(call);
      },
    });
    render(<Harness />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    choose('a');

    expect(await within(item('a')).findByText('The sub-buckets of a could not be read.')).toBeDefined();
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('older release');
    expect(alert.textContent).toContain('metadata level 12');
    // No phantom a/a, a/b or a/c: the first level is not shown inside a.
    expect(within(item('a')).queryAllByRole('treeitem')).toHaveLength(0);
    expect(within(tree()).getAllByRole('treeitem', { name: 'b' })).toHaveLength(1);
    expect(crumbs()).toBe('catalogue › a › <item>/<GUID>.<ext>');

    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await within(item('a')).findByRole('treeitem', { name: 'x' })).toBeDefined();
    expect(within(item('a')).queryByRole('treeitem', { name: 'b' })).toBeNull();
  });

  it('goes on down a saved path once a level that failed is read again', async () => {
    let refuse = true;
    const answer = pages(TREE);
    const api = fakeApi({
      'GET /buckets/catalogue/subbucket-pages': (call) => {
        if (!call.query.has('parent') && refuse) {
          refuse = false;
          return refusal(503, 'Unavailable', 'Unavailable');
        }
        return answer(call);
      },
    });
    render(<Harness initial="a/x" />);
    expect(await within(item('catalogue')).findByText('The sub-buckets of bucket catalogue could not be read.')).toBeDefined();
    expect(readsOf(api)).toHaveLength(1);

    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    const x = await within(tree()).findByRole('treeitem', { name: 'x' });
    expect(x.getAttribute('aria-selected')).toBe('true');
    expect(item('a').getAttribute('aria-expanded')).toBe('true');
    await waitFor(() => {
      expect(readsOf(api).map((call) => call.query.get('parent'))).toEqual([null, null, 'a', 'a/x']);
    });
    expect(within(tree()).queryByText('Loading…')).toBeNull();
  });

  it('reads a level left unread when a saved path could not be followed, once it is opened', async () => {
    // The root is refused: nothing below it is marked as being read, so
    // opening by hand after the root is read again reads it.
    let refuse = true;
    const answer = pages(TREE);
    fakeApi({
      'GET /buckets/catalogue/subbucket-pages': (call) => {
        if (call.query.get('prefix') === 'c' && refuse) {
          refuse = false;
          return refusal(500, 'InternalError', 'Internal error');
        }
        return answer(call);
      },
    });
    // c is beyond the first page and cannot be found by its name: the walk ends at the bucket.
    render(<Harness initial="c/z" pageSize={2} />);
    await within(tree()).findByRole('treeitem', { name: 'b' });
    await settle();
    expect(within(tree()).queryByRole('treeitem', { name: 'c' })).toBeNull();
    fireEvent.click(item('Load more sub-buckets of bucket catalogue').querySelector('.sbt-row') ?? tree());
    await within(tree()).findByRole('treeitem', { name: 'c' });
    toggle('c');
    expect(await within(tree()).findByRole('treeitem', { name: 'z' })).toBeDefined();
  });

  it('gives up every read in flight when it goes, the search for a saved sub-bucket included', async () => {
    const first = slowNode(TREE, () => true);
    const view = render(<Harness />);
    toggle('catalogue');
    await waitFor(() => {
      expect(first.held).toHaveLength(1);
    });
    view.unmount();
    expect(first.held[0]?.call.signal.aborted).toBe(true);

    const second = slowNode({ ...TREE, '': ['a', 'b', 'c'] }, (call) => call.query.get('prefix') === 'c');
    const again = render(<Harness initial="c/z" pageSize={2} />);
    await waitFor(() => {
      expect(second.held).toHaveLength(1);
    });
    again.unmount();
    expect(second.held[0]?.call.signal.aborted).toBe(true);
  });
});

describe('the tree of sub-buckets, further', () => {
  it('says to assistive technology what it learns of the level the keyboard is in', async () => {
    node(TREE, { denied: ['c'] });
    render(<Harness />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'c' });
    choose('c');
    const said = screen.getByRole('status', { name: 'Sub-buckets of the place in the tree' });
    await waitFor(() => {
      expect(said.textContent).toBe('You may not see the sub-buckets of c.');
    });
    expect(document.getElementById(item('c').getAttribute('aria-describedby') ?? '')?.textContent).toBe(
      'You may not see the sub-buckets of c.',
    );
  });

  it('goes to a node by the first letters of its name, and opens the siblings of one with *', async () => {
    node({ ...TREE, '': ['alpha', 'beta', 'bravo', 'c'], alpha: ['x'], beta: [], bravo: ['q'] });
    render(<Harness />);
    item('catalogue').focus();
    press('ArrowRight');
    await within(tree()).findByRole('treeitem', { name: 'alpha' });

    // A letter goes to the next name beginning with it, the same letter again to the one after.
    const pauseTyping = () => new Promise((resolve) => setTimeout(resolve, 600));
    press('b');
    expect(focusedName()).toBe('beta');
    press('b');
    expect(focusedName()).toBe('bravo');
    // After a pause, a new search.
    await pauseTyping();
    press('c');
    expect(focusedName()).toBe('c');
    // Letters typed together are one name's beginning.
    await pauseTyping();
    press('Home');
    press('b');
    press('r');
    expect(focusedName()).toBe('bravo');

    press('*');
    expect(await within(tree()).findByRole('treeitem', { name: 'x' })).toBeDefined();
    expect(await within(tree()).findByRole('treeitem', { name: 'q' })).toBeDefined();
    expect(item('alpha').getAttribute('aria-expanded')).toBe('true');
    expect(item('bravo').getAttribute('aria-expanded')).toBe('true');
    await waitFor(() => {
      expect(item('beta').hasAttribute('aria-expanded')).toBe(false);
    });
  });

  it('is marked disabled, and chooses nothing, while disabled', async () => {
    node();
    const chosen = vi.fn();
    render(<SubBucketTree bucket="catalogue" value="" label="Target sub-bucket" disabled onChange={chosen} />);
    expect(tree().getAttribute('aria-disabled')).toBe('true');
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    choose('a');
    expect(chosen).not.toHaveBeenCalled();
  });

  it('shows a node at the deepest level a sub-bucket can have without a toggle, and never lists inside it', async () => {
    const chain = Array.from({ length: 15 }, (_, index) => `l${String(index + 1)}`);
    const deep: Record<string, string[]> = { '': ['l1'] };
    for (let index = 0; index < chain.length; index += 1) {
      const below = chain[index + 1];
      deep[chain.slice(0, index + 1).join('/')] = below === undefined ? [] : [below];
    }
    const api = node(deep);
    render(<Harness initial={chain.slice(0, 14).join('/')} />);
    const last = await within(tree()).findByRole('treeitem', { name: 'l15' });
    expect(last.hasAttribute('aria-expanded')).toBe(false);
    expect(last.querySelector('.bi-caret-right-fill')).toBeNull();
    choose('l15');
    last.focus();
    fireEvent.keyDown(last, { key: 'ArrowRight' });
    await settle();
    expect(readsOf(api).every((call) => (call.query.get('parent') ?? '').split('/').length <= 14)).toBe(true);
    expect(last.getAttribute('aria-selected')).toBe('false');
  });

  it('starts afresh for another bucket', async () => {
    fakeApi({
      'GET /buckets/catalogue/subbucket-pages': pages(TREE),
      'GET /buckets/archive/subbucket-pages': pages({ '': ['old'], old: [] }),
    });
    const onChange = vi.fn();
    const view = render(<SubBucketTree bucket="catalogue" value="" label="Target sub-bucket" onChange={onChange} />);
    toggle('catalogue');
    await within(tree()).findByRole('treeitem', { name: 'a' });
    view.rerender(<SubBucketTree bucket="archive" value="" label="Target sub-bucket" onChange={onChange} />);
    expect(within(tree()).getAllByRole('treeitem')).toHaveLength(1);
    expect(item('archive').getAttribute('aria-expanded')).toBe('false');
    toggle('archive');
    expect(await within(tree()).findByRole('treeitem', { name: 'old' })).toBeDefined();
  });

  it('gives the keyboard to the level when Load more brought nothing and nothing follows', async () => {
    fakeApi({
      'GET /buckets/catalogue/subbucket-pages': (call) =>
        call.query.has('start_after')
          ? json(200, { items: [] })
          : json(200, { items: summaries('', ['a', 'b']), next_start_after: 'b' }),
    });
    render(<Harness pageSize={2} />);
    item('catalogue').focus();
    press('ArrowRight');
    await within(tree()).findByRole('treeitem', { name: /^Load more/ });
    press('End');
    press('Enter');
    await waitFor(() => {
      expect(within(tree()).queryByRole('treeitem', { name: /^Load more/ })).toBeNull();
    });
    await waitFor(() => {
      expect(focusedName()).toBe('catalogue');
    });
  });
});

/** The name of the Load more row of the bucket's level, once it is shown. */
async function nameOfMore(): Promise<string> {
  const more = await within(tree()).findByRole('treeitem', { name: /^Load more/ });
  return more.getAttribute('aria-label') ?? '';
}
