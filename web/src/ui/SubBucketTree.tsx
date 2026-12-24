import {
  useEffect,
  useId,
  useRef,
  useState,
  type Dispatch,
  type KeyboardEvent,
  type ReactNode,
  type SetStateAction,
} from 'react';

import type { SubBucketPage } from '../api/client';
import { firstOf, LoadFailure, olderNode, refused, type Explain } from './sections';
import {
  childPath,
  depthOf,
  MAX_SUB_BUCKET_DEPTH,
  MAX_SUB_BUCKET_PARENT_BYTES,
  pathOf,
  readLevelFolders,
  readSubBucketPage,
  FOLDER_PAGE_SIZE,
  SUB_BUCKET_PAGE_SIZE,
  unregisteredFolders,
  useDebounced,
  type LevelFolders,
} from './subBucketPages';

/** A sub-bucket shown in the tree: the last segment of its path, and the path. */
interface Child {
  name: string;
  path: string;
}

/** What is known of the sub-buckets inside one node of the tree. */
interface Level {
  state: 'loading' | 'ready' | 'denied' | 'failed';
  /** Why the last read of the level failed, or null. */
  error: unknown;
  /** The children read so far for `asked`, in name order. */
  items: Child[];
  /** The `next_start_after` of the last page read; undefined when it was the last. */
  next: string | undefined;
  /** The beginning of the names the items were read for; "" for every name. */
  asked: string;
  /** Whether a read of the level said more pages follow: from then on it has a filter. */
  paged: boolean;
  loadingMore: boolean;
  /** Why the last Load more failed, or null. */
  moreError: unknown;
  /** Children found by name to show a saved path beyond the pages read; kept whatever is read. */
  revealed: Child[];
}

type Levels = Record<string, Level>;

/** The folders of each level read for folders (`offerFolders`), by the path of the level. */
type Folders = Record<string, LevelFolders>;

/** A child as the tree shows it: a sub-bucket, or a folder that is not one yet. */
interface ShownChild extends Child {
  folder: boolean;
}

/** A level that is being read, for the first time or again with `asked`. */
function loadingLevel(previous: Level | undefined, asked: string): Level {
  return {
    state: 'loading',
    error: null,
    items: previous !== undefined && previous.asked === asked ? previous.items : [],
    next: undefined,
    asked,
    paged: previous?.paged ?? false,
    loadingMore: false,
    moreError: null,
    revealed: previous?.revealed ?? [],
  };
}

/** The children a page names. */
function childrenOf(page: SubBucketPage): Child[] {
  return page.items.map((item) => ({ name: item.name, path: pathOf(item) }));
}

/** The children a level shows: those read and those revealed that fit its filter, each once, in name order. */
function shownOf(level: Level): Child[] {
  const byPath = new Map<string, Child>();
  for (const child of [...level.items, ...level.revealed.filter((one) => one.name.startsWith(level.asked))]) {
    byPath.set(child.path, child);
  }
  return [...byPath.values()].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
}

/**
 * Whether a node has nothing inside it: its read, of every name, came back
 * empty and without a next page. Only reading tells (the contract has no
 * `has_children`, which could tell of sub-buckets the caller may not see).
 */
function isLeaf(level: Level | undefined): boolean {
  return (
    level !== undefined &&
    level.state === 'ready' &&
    level.asked === '' &&
    level.items.length === 0 &&
    level.next === undefined &&
    level.revealed.length === 0
  );
}

/**
 * Whether the sub-buckets inside a node can be listed at all. With a limit
 * of depth a sub-bucket has at most 15 levels, so a node at level 15 has
 * none, and is not read. With no limit (ADR-0047, `maxDepth` Infinity) a
 * node is read while its path leaves room for one more level: at most
 * MAX_SUB_BUCKET_PARENT_BYTES, the `maxLength` of `parent` in the contract.
 */
function canOpen(path: string, maxDepth: number): boolean {
  return maxDepth === Number.POSITIVE_INFINITY
    ? path.length <= MAX_SUB_BUCKET_PARENT_BYTES
    : depthOf(path) < MAX_SUB_BUCKET_DEPTH;
}

/** The path a node is in: `a` for `a/b`, the bucket ("") for `a`. */
function parentOf(path: string): string {
  const slash = path.lastIndexOf('/');
  return slash < 0 ? '' : path.slice(0, slash);
}

/** The key of a node's row, and of the "Load more" row of a level. */
const nodeRow = (path: string) => `n:${path}`;
const moreRow = (path: string) => `m:${path}`;

/** Every path from the bucket down to `path`, the bucket ("") first: "", a, a/b for a/b. */
function chainOf(path: string): string[] {
  if (path === '') {
    return [''];
  }
  const segments = path.split('/');
  return ['', ...segments.map((_, index) => segments.slice(0, index + 1).join('/'))];
}

const SUB_BUCKETS_ON_AN_OLDER_NODE = olderNode('Sub-buckets are');

/** What a level that could not be read is said with: nested levels need metadata level 12. */
function explainOf(path: string): Explain {
  return firstOf(SUB_BUCKETS_ON_AN_OLDER_NODE, (problem) =>
    problem.status === 503 && path !== ''
      ? 'Sub-buckets inside sub-buckets are read once every node is of a release that has them (metadata level 12), or once the metadata can be read again; try again later.'
      : undefined,
  );
}

/** Why a node cannot be chosen, in words. */
export function tooDeepWords(path: string, maxDepth: number): string {
  return `${path} cannot be chosen: what is made inside it would be at level ${String(depthOf(path) + 1)}, deeper than the ${String(maxDepth)} levels this deployment allows.`;
}

/** Why a node deeper than a target can be cannot be chosen, in words (ADR-0045, ADR-0047). */
export function targetTooDeepWords(path: string, deepest: number): string {
  return `${path} cannot be chosen: it is at level ${String(depthOf(path))}, and a transformation's target is at most ${String(deepest)} levels deep.`;
}

/** What is said of a level, in the tree and to assistive technology, or null for nothing. */
function noteOf(where: string, level: Level, shown = shownOf(level).length): string | null {
  switch (level.state) {
    case 'loading':
      return 'Loading…';
    case 'denied':
      return `You may not see the sub-buckets of ${where}.`;
    case 'failed':
      return `The sub-buckets of ${where} could not be read.`;
    default:
      return level.asked !== '' && shown === 0
        ? `No sub-bucket of ${where} you may see begins with ${level.asked}.`
        : null;
  }
}

/**
 * The reads of one tree: each level's in flight, so that a newer read of a
 * level gives the older up and an answer that comes after it is dropped,
 * and the walk down a saved path. Every read takes a signal; all are given
 * up when the tree goes. It holds no state that is shown: what it learns is
 * set into the tree's state.
 */
class TreeReads {
  private readonly slots = new Map<string, AbortController>();
  private readonly bucket: string;
  private readonly pageSize: number;
  private readonly setLevels: Dispatch<SetStateAction<Levels>>;
  private readonly setExpanded: Dispatch<SetStateAction<ReadonlySet<string>>>;
  /** Where the folders of a level go once read; undefined when the tree offers no folders. */
  private readonly setFolders: Dispatch<SetStateAction<Folders>> | undefined;
  /** The levels whose folders were read or are being read: each is read once, again only after it failed. */
  private readonly foldersAsked = new Set<string>();
  /** The saved path still to be shown opened; "" once it is, or once the walk stopped. */
  private revealing: string;

  constructor(
    bucket: string,
    pageSize: number,
    setLevels: Dispatch<SetStateAction<Levels>>,
    setExpanded: Dispatch<SetStateAction<ReadonlySet<string>>>,
    revealing: string,
    setFolders?: Dispatch<SetStateAction<Folders>>,
  ) {
    this.bucket = bucket;
    this.pageSize = pageSize;
    this.setLevels = setLevels;
    this.setExpanded = setExpanded;
    this.revealing = revealing;
    this.setFolders = setFolders;
  }

  /** Begins the walk down the saved path: the bucket's level, marked as being read already. */
  start(): void {
    if (this.revealing !== '') {
      this.fetch('', '');
    }
  }

  /** Gives every read up: the tree is going. */
  abortAll(): void {
    for (const controller of this.slots.values()) {
      controller.abort();
    }
    this.slots.clear();
    // What was given up is asked again if the tree is shown again.
    this.foldersAsked.clear();
  }

  /** Whether a read of the level is in flight. */
  inFlight(path: string): boolean {
    return this.slots.has(path);
  }

  /** Stops the walk down the saved path: somebody chose another place. */
  stopRevealing(): void {
    this.revealing = '';
  }

  /** Reads a level from its first page, for the names beginning with `asked`. */
  read(path: string, asked: string): void {
    this.setLevels((previous) => ({ ...previous, [path]: loadingLevel(previous[path], asked) }));
    this.fetch(path, asked);
  }

  /** Reads the page after `startAfter`; `onDone` is told what it brought, unless it was given up. */
  loadMore(path: string, asked: string, startAfter: string, onDone: (children: Child[], next: string | undefined) => void): void {
    const controller = this.take(path);
    this.update(path, (level) => ({ ...level, loadingMore: true, moreError: null }));
    readSubBucketPage(this.bucket, { parent: path, prefix: asked, startAfter, limit: this.pageSize }, controller.signal).then(
      (page) => {
        this.done(path, controller);
        if (controller.signal.aborted) {
          return;
        }
        const children = childrenOf(page);
        this.update(path, (level) => ({
          ...level,
          items: [...level.items, ...children],
          next: page.next_start_after,
          loadingMore: false,
        }));
        onDone(children, page.next_start_after);
      },
      (error: unknown) => {
        this.done(path, controller);
        if (controller.signal.aborted) {
          return;
        }
        this.update(path, (level) => ({ ...level, loadingMore: false, moreError: error }));
      },
    );
  }

  private take(key: string): AbortController {
    this.slots.get(key)?.abort();
    const controller = new AbortController();
    this.slots.set(key, controller);
    return controller;
  }

  private done(key: string, controller: AbortController): void {
    if (this.slots.get(key) === controller) {
      this.slots.delete(key);
    }
  }

  private update(path: string, change: (level: Level) => Level): void {
    this.setLevels((previous) => {
      const level = previous[path];
      return level === undefined ? previous : { ...previous, [path]: change(level) };
    });
  }

  /**
   * Reads the folders of a level once, with its first read: the first page
   * of its listing (`readLevelFolders`). A level whose folders cannot be
   * read - a caller who may not list the bucket, among others - shows its
   * sub-buckets alone, and its folders are asked again when it is read again.
   */
  private fetchFolders(path: string): void {
    const setFolders = this.setFolders;
    if (setFolders === undefined || this.foldersAsked.has(path)) {
      return;
    }
    this.foldersAsked.add(path);
    const key = `f:${path}`;
    const controller = this.take(key);
    readLevelFolders(this.bucket, path, controller.signal).then(
      (found) => {
        this.done(key, controller);
        if (!controller.signal.aborted) {
          setFolders((previous) => ({ ...previous, [path]: found }));
        }
      },
      () => {
        this.done(key, controller);
        if (!controller.signal.aborted) {
          this.foldersAsked.delete(path);
        }
      },
    );
  }

  private fetch(path: string, asked: string): void {
    this.fetchFolders(path);
    const controller = this.take(path);
    readSubBucketPage(this.bucket, { parent: path, prefix: asked, limit: this.pageSize }, controller.signal).then(
      (page) => {
        this.done(path, controller);
        if (controller.signal.aborted) {
          return;
        }
        const children = childrenOf(page);
        this.update(path, (level) => ({
          ...level,
          state: 'ready',
          error: null,
          items: children,
          next: page.next_start_after,
          paged: level.paged || page.next_start_after !== undefined,
        }));
        if (asked === '') {
          this.advance(path, children);
        }
      },
      (error: unknown) => {
        this.done(path, controller);
        if (controller.signal.aborted) {
          return;
        }
        this.update(path, (level) => ({ ...level, state: refused(error) ? 'denied' : 'failed', error }));
      },
    );
  }

  /**
   * One step down the saved path, once the level `path` on it was read: the
   * next sub-bucket on it is opened - found by its name when it is beyond
   * the first page (the first name with it as a prefix is it). A level that
   * fails to read holds the walk where it is: read again, it goes on. A
   * sub-bucket on the path that is not there ends it.
   */
  private advance(path: string, children: Child[]): void {
    const target = this.revealing;
    const prefix = path === '' ? '' : `${path}/`;
    if (target === '' || !target.startsWith(prefix)) {
      return;
    }
    if (path === target) {
      this.revealing = '';
      return;
    }
    const segment = target.slice(prefix.length).split('/')[0] ?? '';
    const next = childPath(path, segment);
    if (children.some((child) => child.path === next)) {
      this.open(next);
      return;
    }
    const key = `?${path}`;
    const controller = this.take(key);
    readSubBucketPage(this.bucket, { parent: path, prefix: segment, limit: 1 }, controller.signal).then(
      (page) => {
        this.done(key, controller);
        if (controller.signal.aborted) {
          return;
        }
        const found = childrenOf(page).find((child) => child.name === segment);
        if (found === undefined) {
          this.revealing = '';
          return;
        }
        this.update(path, (level) => ({ ...level, revealed: [...level.revealed, found] }));
        this.open(next);
      },
      () => {
        this.done(key, controller);
        if (!controller.signal.aborted) {
          this.revealing = '';
        }
      },
    );
  }

  private open(path: string): void {
    // A saved path is a target of at most 14 levels, which every bound opens:
    // only the bytes a parent may have are minded here.
    if (!canOpen(path, Number.POSITIVE_INFINITY)) {
      this.revealing = '';
      return;
    }
    this.setExpanded((previous) => new Set(previous).add(path));
    this.read(path, '');
  }
}

interface SubBucketTreeProps {
  /** The bucket at the root of the tree. */
  bucket: string;
  /** The path chosen; "" for the bucket itself. */
  value: string;
  /**
   * Called with the path a person chooses; "" for the bucket itself. With
   * `offerFolders` - and only with it - `folder` is given too: true when the
   * path is a folder, not a sub-bucket yet, which the caller makes one
   * before it relies on it.
   */
  onChange: (path: string, folder?: boolean) => void;
  /** The name of the tree, for assistive technology. */
  label: string;
  /**
   * The deployment's maximum depth of sub-buckets (`GET /settings/sub-buckets`),
   * read by the caller once: Infinity when it has no limit (ADR-0047), and
   * the tree then opens as deep as a path's bytes allow; undefined when it
   * could not be read - the tree then goes by what the contract allows (15),
   * and the API decides.
   */
  maxDepth?: number;
  /**
   * The deepest level a node may be chosen at, whatever the deployment
   * allows: a transformation's target is at most 14 levels deep
   * (MAX_TARGET_SUB_BUCKET_DEPTH). Undefined for no such bound.
   */
  deepestChoice?: number;
  /**
   * What the breadcrumb under the tree ends with: `<item>/<GUID>.<ext>`, or
   * steps of their own - `north`, `<item>`, `photos`, `<GUID>.<ext>`; none
   * for nothing.
   */
  tail?: string | readonly string[];
  /** The name of the breadcrumb. */
  crumbsLabel?: string;
  /** While true, nothing is chosen; the tree can still be opened. */
  disabled?: boolean;
  /** How many sub-buckets a page asks for. */
  pageSize?: number;
  /**
   * Whether the folders of the bucket and of each opened sub-bucket that are
   * not sub-buckets are offered too (Albie, 2026-12-18): read from the first
   * page of the level's listing, marked "folder", choosable within the same
   * bounds of depth, and never opened. Off by default: the tree then reads
   * only sub-buckets.
   */
  offerFolders?: boolean;
}

/**
 * A tree of a bucket's sub-buckets (ADR-0045 item 8; Albie's screenshot of
 * 2026-12-15): the bucket at the root and its sub-buckets as folders, never
 * an object - it reads only `listSubBucketPages`, and with `offerFolders`
 * the first page of each level's listing for its folders (common prefixes),
 * shown marked "folder", chosen and never opened. Every node is closed at
 * first; opening or choosing one reads the sub-buckets inside it, 100 a page,
 * and a level with more pages offers "Load more" and a filter. A node whose
 * read came back empty loses its toggle. A WAI-ARIA tree with one tab stop:
 * the arrows, Home and End move, Right opens, Left closes, Enter and Space
 * choose, a typed name goes to it and `*` opens a node's siblings. A node at
 * the deployment's depth is shown and cannot be chosen, since what is made
 * inside it would be too deep, as is one deeper than `deepestChoice`. With no
 * limit of depth (ADR-0047) nodes open as deep as the bytes of a path allow. With a saved `value` the tree opens along its
 * path, finding each sub-bucket on it by name where it is beyond the first
 * page. Another bucket starts a fresh tree. Who may see which is the API's to
 * say.
 */
export function SubBucketTree(props: SubBucketTreeProps) {
  return <TreeOfBucket key={props.bucket} {...props} />;
}

function TreeOfBucket({
  bucket,
  value,
  onChange,
  label,
  maxDepth: setting,
  deepestChoice,
  tail,
  crumbsLabel = 'The place chosen',
  disabled = false,
  pageSize = SUB_BUCKET_PAGE_SIZE,
  offerFolders = false,
}: SubBucketTreeProps) {
  const baseId = useId();
  const maxDepth = setting ?? MAX_SUB_BUCKET_DEPTH;
  // The path the tree opened with: it is shown opened along it.
  const [initialPath] = useState(value);
  // Only the bucket's level is known to be read at first; each level below
  // it is made just before it is read, so none waits for a read never made.
  const [levels, setLevels] = useState<Levels>((): Levels => (initialPath === '' ? {} : { '': loadingLevel(undefined, '') }));
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() =>
    initialPath === '' ? new Set() : new Set(['']),
  );
  const [folders, setFolders] = useState<Folders>({});
  const [reads] = useState(
    () => new TreeReads(bucket, pageSize, setLevels, setExpanded, initialPath, offerFolders ? setFolders : undefined),
  );
  const [focused, setFocused] = useState(nodeRow(initialPath));
  const [why, setWhy] = useState<string | null>(null);
  const treeRef = useRef<HTMLUListElement>(null);
  const focusWanted = useRef(false);
  const typed = useRef({ text: '', at: 0 });

  useEffect(() => {
    reads.start();
    return () => {
      reads.abortAll();
    };
  }, [reads]);

  const whereOf = (path: string) => (path === '' ? `bucket ${bucket}` : path);
  const nameOf = (path: string) => (path === '' ? bucket : (path.split('/').pop() ?? path));

  /**
   * The children a level shows: its sub-buckets, and - with `offerFolders`,
   * once its sub-buckets were read - its folders that are not among them,
   * each once, in name order.
   */
  const childrenShown = (path: string): ShownChild[] => {
    const level = levels[path];
    if (level === undefined) {
      return [];
    }
    const listed = shownOf(level).map((child) => ({ ...child, folder: false }));
    const found = folders[path];
    if (!offerFolders || found === undefined || level.state !== 'ready') {
      return listed;
    }
    const names = new Set(listed.map((child) => child.name));
    const extra = unregisteredFolders(found.names, level.items, level.next !== undefined, level.asked)
      .filter((name) => !names.has(name))
      .map((name) => ({ name, path: childPath(path, name), folder: true }));
    return [...listed, ...extra].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  };

  /**
   * What is said of a level whose folders were read from a listing that went
   * on beyond its first page, as the Sub-buckets section says it; null when
   * the tree offers no folders or the listing was read whole.
   */
  const foldersCutOf = (path: string): string | null =>
    offerFolders && levels[path]?.state === 'ready' && folders[path]?.truncated === true
      ? `Only the first ${String(FOLDER_PAGE_SIZE)} keys and folders of ${whereOf(path)} were read: there may be more folders, not shown here.`
      : null;

  /** Whether a node is a folder the tree offers, not a sub-bucket: it is chosen and never opened. */
  const isFolder = (path: string): boolean =>
    offerFolders && path !== '' && childrenShown(parentOf(path)).some((child) => child.path === path && child.folder);

  const expand = (path: string) => {
    if (isFolder(path) || !canOpen(path, maxDepth)) {
      return;
    }
    setExpanded((previous) => new Set(previous).add(path));
    const level = levels[path];
    // Not read yet, failed, or left marked as being read with nothing in
    // flight: read now.
    if (
      level === undefined ||
      level.state === 'failed' ||
      (level.state === 'loading' && !reads.inFlight(path))
    ) {
      reads.read(path, level?.asked ?? '');
    }
  };

  const collapse = (path: string) => {
    setExpanded((previous) => {
      const next = new Set(previous);
      next.delete(path);
      return next;
    });
  };

  const choosable = (path: string) =>
    depthOf(path) < maxDepth && (deepestChoice === undefined || depthOf(path) <= deepestChoice);
  // Why a node cannot be chosen: the deployment's depth first, then the bound of a target.
  const whyNot = (path: string) =>
    depthOf(path) >= maxDepth || deepestChoice === undefined
      ? tooDeepWords(path, maxDepth)
      : targetTooDeepWords(path, deepestChoice);

  const choose = (path: string) => {
    if (!choosable(path)) {
      setWhy(whyNot(path));
      return;
    }
    setWhy(null);
    reads.stopRevealing();
    const folder = isFolder(path);
    if (!disabled) {
      if (offerFolders) {
        onChange(path, folder);
      } else {
        onChange(path);
      }
    }
    if (!folder) {
      expand(path);
    }
  };

  const moveTo = (row: string | undefined) => {
    if (row === undefined) {
      return;
    }
    // A row that is shown takes the keyboard at once: waiting for the
    // render after setFocused would leave it where it was when there is
    // none (the row was already the one remembered) or when it comes late
    // (PLAN BJ.6). A row that is not shown yet is focused once it is.
    const shown = [...(treeRef.current?.querySelectorAll<HTMLElement>('[data-row]') ?? [])].find(
      (element) => element.dataset.row === row,
    );
    shown?.focus();
    focusWanted.current = shown === undefined;
    setFocused(row);
  };

  const loadMore = (path: string) => {
    const level = levels[path];
    if (level === undefined || level.next === undefined || level.loadingMore) {
      return;
    }
    reads.loadMore(path, level.asked, level.next, (children, next) => {
      // The keyboard goes on from the row it was on, if it is still there:
      // to the first sub-bucket the page brought, else - nothing came and
      // nothing follows, so the row went - to the node the level is of.
      const at = document.activeElement instanceof HTMLElement ? document.activeElement.dataset.row : undefined;
      if (at !== moreRow(path)) {
        return;
      }
      const first = children[0];
      if (first !== undefined) {
        moveTo(nodeRow(first.path));
      } else if (next === undefined) {
        moveTo(nodeRow(path));
      }
    });
  };

  const isLeafNode = (path: string) =>
    isFolder(path) || !canOpen(path, maxDepth) || (isLeaf(levels[path]) && childrenShown(path).length === 0);

  /** The rows shown, in order: what the arrows move through. */
  const rowsOf = (path: string): string[] => {
    const rows = [nodeRow(path)];
    const level = levels[path];
    if (!expanded.has(path) || level === undefined || isLeafNode(path)) {
      return rows;
    }
    for (const child of childrenShown(path)) {
      rows.push(...rowsOf(child.path));
    }
    if (level.next !== undefined && level.moreError === null) {
      rows.push(moreRow(path));
    }
    return rows;
  };
  const rows = rowsOf('');
  // One row takes the Tab key: the one last moved to, else the chosen, else the bucket.
  const active = rows.includes(focused) ? focused : rows.includes(nodeRow(value)) ? nodeRow(value) : nodeRow('');

  useEffect(() => {
    if (!focusWanted.current) {
      return;
    }
    focusWanted.current = false;
    const row = [...(treeRef.current?.querySelectorAll<HTMLElement>('[data-row]') ?? [])].find(
      (element) => element.dataset.row === active,
    );
    row?.focus();
  });

  /** The level the row the keyboard is on belongs to: an open node's own, else the one it is in. */
  const contextOf = (row: string): string => {
    const path = row.slice(2);
    if (row.startsWith('m:')) {
      return path;
    }
    return expanded.has(path) && levels[path] !== undefined && !isLeafNode(path) ? path : parentOf(path);
  };
  const context = contextOf(active);
  const contextLevel = expanded.has(context) ? levels[context] : undefined;

  /** Goes to the next node whose name begins with what was typed, as a file tree does. */
  const typeAhead = (key: string, at: number, now: number) => {
    const state = typed.current;
    state.text = now - state.at > 500 ? key.toLowerCase() : state.text + key.toLowerCase();
    state.at = now;
    // One letter typed again and again goes from name to name beginning with it.
    const sought = [...state.text].every((letter) => letter === state.text[0]) ? key.toLowerCase() : state.text;
    const from = sought.length === 1 ? at + 1 : at;
    for (let step = 0; step < rows.length; step += 1) {
      const row = rows[(from + step) % rows.length];
      if (row !== undefined && row.startsWith('n:') && nameOf(row.slice(2)).toLowerCase().startsWith(sought)) {
        moveTo(row);
        return;
      }
    }
  };

  const onKeyDown = (event: KeyboardEvent<HTMLUListElement>) => {
    const target = event.target as HTMLElement;
    const row = target.dataset.row;
    if (row === undefined || target.getAttribute('role') !== 'treeitem') {
      return;
    }
    const at = rows.indexOf(row);
    const path = row.slice(2);
    const isNode = row.startsWith('n:');
    const level = levels[path];
    switch (event.key) {
      case 'ArrowDown':
        moveTo(rows[at + 1]);
        break;
      case 'ArrowUp':
        moveTo(rows[at - 1]);
        break;
      case 'Home':
        moveTo(rows[0]);
        break;
      case 'End':
        moveTo(rows[rows.length - 1]);
        break;
      case 'ArrowRight':
        if (isNode && !isLeafNode(path)) {
          if (!expanded.has(path) || level === undefined || level.state === 'failed') {
            expand(path);
          } else if (childrenShown(path).length > 0 || level.next !== undefined) {
            moveTo(rows[at + 1]);
          }
        }
        break;
      case 'ArrowLeft':
        if (isNode && expanded.has(path) && !isLeafNode(path)) {
          collapse(path);
        } else if (!isNode) {
          moveTo(nodeRow(path));
        } else if (path !== '') {
          moveTo(nodeRow(parentOf(path)));
        }
        break;
      case 'Enter':
      case ' ':
        if (isNode) {
          choose(path);
        } else {
          loadMore(path);
        }
        break;
      case '*':
        // Every sibling of the node is opened (WAI-ARIA tree).
        if (isNode) {
          for (const sibling of rows) {
            const other = sibling.slice(2);
            if (sibling.startsWith('n:') && (path === '' ? other === '' : other !== '' && parentOf(other) === parentOf(path))) {
              if (!isLeafNode(other)) {
                expand(other);
              }
            }
          }
        }
        break;
      default:
        if (event.key.length !== 1 || event.ctrlKey || event.metaKey || event.altKey) {
          return;
        }
        typeAhead(event.key, at, event.timeStamp);
    }
    event.preventDefault();
    event.stopPropagation();
  };

  const nodeOf = (path: string, ariaLevel: number): ReactNode => {
    const level = levels[path];
    const open = expanded.has(path);
    const leaf = isLeafNode(path);
    const chosen = value === path;
    const canChoose = choosable(path);
    const folder = isFolder(path);
    const row = nodeRow(path);
    const reasonId = `${baseId}-why-${path}`;
    const noteId = `${baseId}-note-${path}`;
    const folderId = `${baseId}-folder-${path}`;
    const shown = open && !leaf && level !== undefined ? childrenShown(path) : [];
    const note = open && !leaf && level !== undefined ? noteOf(whereOf(path), level, shown.length) : null;
    const cut = open && !leaf ? foldersCutOf(path) : null;
    const cutId = `${baseId}-cut-${path}`;
    const describedBy = [
      folder ? folderId : null,
      canChoose ? null : reasonId,
      note === null ? null : noteId,
      cut === null ? null : cutId,
    ]
      .filter((id) => id !== null)
      .join(' ');
    const more = open && !leaf && level !== undefined && level.next !== undefined && level.moreError === null;
    const icon = path === '' ? 'bi-bucket' : open && !leaf ? 'bi-folder2-open' : 'bi-folder';
    const title =
      path === ''
        ? `Bucket ${bucket} itself`
        : !canChoose
          ? whyNot(path)
          : folder
            ? `${path}: a folder, not a sub-bucket yet`
            : path;
    return (
      <li
        key={row}
        role="treeitem"
        className={`sbt-item${chosen ? ' sbt-chosen' : ''}${canChoose ? '' : ' sbt-blocked'}`}
        data-row={row}
        aria-level={ariaLevel}
        aria-expanded={leaf ? undefined : open}
        aria-selected={chosen}
        aria-label={nameOf(path)}
        aria-describedby={describedBy === '' ? undefined : describedBy}
        tabIndex={active === row ? 0 : -1}
      >
        <div
          className="sbt-row"
          title={title}
          onClick={() => {
            moveTo(row);
            choose(path);
          }}
        >
          {leaf ? (
            <span className="sbt-toggle" aria-hidden="true" />
          ) : (
            <span
              className="sbt-toggle"
              aria-hidden="true"
              onClick={(event) => {
                event.stopPropagation();
                moveTo(row);
                if (open) {
                  collapse(path);
                } else {
                  expand(path);
                }
              }}
            >
              <i className={`bi ${open ? 'bi-caret-down-fill' : 'bi-caret-right-fill'}`} />
            </span>
          )}
          <i className={`bi ${icon} sbt-icon`} aria-hidden="true" />
          <span className="sbt-name">{nameOf(path)}</span>
          {folder ? (
            <>
              <span className="sbt-folder-badge" aria-hidden="true">
                folder
              </span>
              <span id={folderId} className="visually-hidden">
                A folder, not a sub-bucket yet.
              </span>
            </>
          ) : null}
          {canChoose ? null : (
            <>
              <span className="sbt-note-inline" aria-hidden="true">
                too deep to choose
              </span>
              <span id={reasonId} className="visually-hidden">
                {whyNot(path)}
              </span>
            </>
          )}
        </div>
        {/* What is said of the level is the node's description: the group holds only treeitems. */}
        {note === null ? null : (
          <div id={noteId} className="sbt-note" aria-hidden="true">
            {level?.state === 'loading' ? (
              <span className="spinner-border spinner-border-sm me-1" aria-hidden="true" />
            ) : null}
            {note}
          </div>
        )}
        {cut === null ? null : (
          <div id={cutId} className="sbt-note" aria-hidden="true">
            {cut}
          </div>
        )}
        {shown.length === 0 && !more ? null : (
          <ul role="group" className="sbt-group">
            {shown.map((child) => nodeOf(child.path, ariaLevel + 1))}
            {more && level !== undefined ? (
              <li
                role="treeitem"
                className="sbt-item sbt-more"
                data-row={moreRow(path)}
                aria-level={ariaLevel + 1}
                aria-label={`Load more sub-buckets of ${whereOf(path)}`}
                aria-busy={level.loadingMore}
                tabIndex={active === moreRow(path) ? 0 : -1}
              >
                <div
                  className="sbt-row"
                  title={`Show the sub-buckets of ${whereOf(path)} that follow those shown`}
                  onClick={() => {
                    moveTo(moreRow(path));
                    loadMore(path);
                  }}
                >
                  <span className="sbt-toggle" aria-hidden="true" />
                  <i className="bi bi-three-dots sbt-icon" aria-hidden="true" />
                  <span className="sbt-name">{level.loadingMore ? 'Loading…' : 'Load more'}</span>
                </div>
              </li>
            ) : null}
          </ul>
        )}
      </li>
    );
  };

  return (
    <div className="sbt-frame">
      <ul
        ref={treeRef}
        role="tree"
        aria-label={label}
        aria-disabled={disabled ? true : undefined}
        className="sbt"
        onKeyDown={onKeyDown}
      >
        {nodeOf('', 1)}
      </ul>
      {/* The level the keyboard is in: its filter, and a way to read it again - outside the tree. */}
      {contextLevel === undefined ? null : (
        <div className="sbt-tools">
          {contextLevel.paged ? (
            <LevelFilter
              key={context}
              label={`Filter the sub-buckets of ${whereOf(context)}`}
              asked={contextLevel.asked}
              onAsk={(asked) => {
                reads.read(context, asked);
              }}
            />
          ) : null}
          {contextLevel.state === 'failed' ? (
            <LoadFailure
              error={contextLevel.error}
              explain={explainOf(context)}
              onRetry={() => {
                reads.read(context, contextLevel.asked);
              }}
              what={`the sub-buckets of ${whereOf(context)}`}
            />
          ) : null}
          {contextLevel.moreError === null ? null : (
            <LoadFailure
              error={contextLevel.moreError}
              explain={explainOf(context)}
              onRetry={() => {
                loadMore(context);
              }}
              what={`the next sub-buckets of ${whereOf(context)}`}
            />
          )}
        </div>
      )}
      {/* Said as it changes: what is known of the level the keyboard is in. */}
      <div className="visually-hidden" role="status" aria-label="Sub-buckets of the place in the tree">
        {contextLevel === undefined ? null : noteOf(whereOf(context), contextLevel, childrenShown(context).length)}
      </div>
      <div className="notice-region" role="status">
        {why === null ? null : <p className="form-hint sbt-why">{why}</p>}
      </div>
      <PathCrumbs bucket={bucket} path={value} tail={tail} label={crumbsLabel} />
    </div>
  );
}

interface LevelFilterProps {
  label: string;
  /** The beginning of the names the level was read for. */
  asked: string;
  /** Called once the typing stopped, with what was typed. */
  onAsk: (asked: string) => void;
}

/** The filter of a level with more than one page: names beginning with what is typed, asked once the typing stops. */
function LevelFilter({ label, asked, onAsk }: LevelFilterProps) {
  const [text, setText] = useState(asked);
  const settled = useDebounced(text);
  useEffect(() => {
    if (settled !== asked) {
      onAsk(settled);
    }
  }, [settled, asked, onAsk]);
  return (
    <input
      className="form-control form-control-sm sbt-filter-input"
      type="search"
      aria-label={label}
      placeholder="Names beginning with"
      maxLength={63}
      autoCapitalize="none"
      autoComplete="off"
      spellCheck={false}
      value={text}
      onChange={(event) => {
        setText(event.target.value);
      }}
      onKeyDown={(event) => {
        // A filter in a form sends nothing.
        if (event.key === 'Enter') {
          event.preventDefault();
        }
      }}
    />
  );
}

interface PathCrumbsProps {
  bucket: string;
  /** The path of sub-buckets; "" for the bucket itself. */
  path: string;
  /** What follows the path: one step, or a step each; none for nothing. */
  tail?: string | readonly string[];
  label: string;
  /** Called with the path of a step chosen; without it the steps are text. */
  onPick?: (path: string) => void;
}

/**
 * A path as a breadcrumb: `bucket › a › b › <item>/<GUID>.<ext>`, or with a
 * tail of steps `bucket › a › north › <item> › photos › <GUID>.<ext>`.
 */
export function PathCrumbs({ bucket, path, tail, label, onPick }: PathCrumbsProps) {
  const chain = chainOf(path);
  const steps: { key: string; text: string; path?: string }[] = chain.map((one) => ({
    key: `p:${one}`,
    text: one === '' ? bucket : (one.split('/').pop() ?? one),
    path: one,
  }));
  const tails = tail === undefined ? [] : typeof tail === 'string' ? [tail] : tail;
  tails.forEach((text, index) => {
    if (text !== '') {
      steps.push({ key: `t:${String(index)}`, text });
    }
  });
  return (
    <nav className="sbt-crumbs" aria-label={label}>
      <ol>
        {steps.map((step, index) => (
          <li key={step.key} className={step.path === undefined ? 'sbt-crumb-tail' : undefined}>
            {index === 0 ? null : (
              <span className="sbt-sep" aria-hidden="true">
                {' › '}
              </span>
            )}
            {onPick !== undefined && step.path !== undefined && step.path !== path ? (
              <button
                type="button"
                className="btn btn-link btn-sm sbt-crumb"
                title={step.path === '' ? `Back to bucket ${bucket}` : `Open sub-bucket ${step.path}`}
                onClick={() => {
                  onPick(step.path ?? '');
                }}
              >
                {step.text}
              </button>
            ) : (
              <span aria-current={step.path === path ? 'location' : undefined}>{step.text}</span>
            )}
          </li>
        ))}
      </ol>
    </nav>
  );
}
