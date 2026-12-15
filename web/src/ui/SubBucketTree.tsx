import { useCallback, useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';

import type { SubBucketPage } from '../api/client';
import { Loading } from './Loading';
import { firstOf, LoadFailure, olderNode, refused, type Explain } from './sections';
import {
  childPath,
  depthOf,
  MAX_SUB_BUCKET_DEPTH,
  pathOf,
  readSubBucketPage,
  SUB_BUCKET_PAGE_SIZE,
  useDebounced,
  useSubBucketDepth,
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

/** The children a page names, under `parent`. */
function childrenOf(page: SubBucketPage, parent: string): Child[] {
  return page.items.map((item) => ({ name: item.name, path: pathOf(item, parent) }));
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

interface SubBucketTreeProps {
  /** The bucket at the root of the tree. */
  bucket: string;
  /** The path chosen; "" for the bucket itself. */
  value: string;
  /** Called with the path a person chooses; "" for the bucket itself. */
  onChange: (path: string) => void;
  /** The name of the tree, for assistive technology. */
  label: string;
  /** What the breadcrumb under the tree ends with: `<item>/<GUID>.<ext>`; none for nothing. */
  tail?: string;
  /** The name of the breadcrumb. */
  crumbsLabel?: string;
  /** While true, nothing is chosen; the tree can still be opened. */
  disabled?: boolean;
  /** How many sub-buckets a page asks for. */
  pageSize?: number;
}

/**
 * A tree of a bucket's sub-buckets (ADR-0045 item 8; Albie's screenshot of
 * 2026-12-15): the bucket at the root and its sub-buckets as folders, never
 * an object - it reads only `listSubBucketPages`. Every node is closed at
 * first; opening or choosing one reads the sub-buckets inside it, 100 a page,
 * and a level with more pages offers "Load more" and a filter. A node whose
 * read came back empty loses its toggle. A WAI-ARIA tree with one tab stop:
 * the arrows, Home and End move, Right opens, Left closes, Enter and Space
 * choose. A node at the deployment's depth is shown and cannot be chosen,
 * since what is made inside it would be too deep. With a saved `value` the
 * tree opens along its path, finding each sub-bucket on it by name where it
 * is beyond the first page. Who may see which is the API's to say.
 */
export function SubBucketTree({
  bucket,
  value,
  onChange,
  label,
  tail,
  crumbsLabel = 'The place chosen',
  disabled = false,
  pageSize = SUB_BUCKET_PAGE_SIZE,
}: SubBucketTreeProps) {
  const baseId = useId();
  const depth = useSubBucketDepth();
  // What the setting says, or - while it is read and when it cannot be -
  // what the contract allows: the API then decides.
  const maxDepth = depth.maxDepth ?? MAX_SUB_BUCKET_DEPTH;
  // The path the tree opened with: it is shown opened along it.
  const [initialPath] = useState(value);
  const [levels, setLevels] = useState<Record<string, Level>>(() =>
    initialPath === '' ? {} : Object.fromEntries(chainOf(initialPath).map((path) => [path, loadingLevel(undefined, '')])),
  );
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() =>
    initialPath === '' ? new Set() : new Set(chainOf(initialPath)),
  );
  const [focused, setFocused] = useState(nodeRow(initialPath));
  const [why, setWhy] = useState<string | null>(null);
  const treeRef = useRef<HTMLUListElement>(null);
  const focusWanted = useRef(false);
  // The read in flight for each level: a newer one gives the older up.
  const slots = useRef(new Map<string, AbortController>());

  useEffect(() => {
    const inFlight = slots.current;
    return () => {
      for (const controller of inFlight.values()) {
        controller.abort();
      }
    };
  }, []);

  const slot = useCallback((path: string): AbortController => {
    slots.current.get(path)?.abort();
    const controller = new AbortController();
    slots.current.set(path, controller);
    return controller;
  }, []);

  const update = useCallback((path: string, change: (level: Level) => Level) => {
    setLevels((previous) => {
      const level = previous[path];
      return level === undefined ? previous : { ...previous, [path]: change(level) };
    });
  }, []);

  /** Reads the first page of a level, already marked as being read; the children read, or undefined. */
  const fetchLevel = useCallback(
    (path: string, asked: string): Promise<Child[] | undefined> => {
      const controller = slot(path);
      return readSubBucketPage(bucket, { parent: path, prefix: asked, limit: pageSize }, controller.signal).then(
        (page) => {
          if (controller.signal.aborted) {
            return undefined;
          }
          const children = childrenOf(page, path);
          update(path, (level) => ({
            ...level,
            state: 'ready',
            error: null,
            items: children,
            next: page.next_start_after,
            paged: level.paged || page.next_start_after !== undefined,
          }));
          return children;
        },
        (error: unknown) => {
          if (!controller.signal.aborted) {
            update(path, (level) => ({ ...level, state: refused(error) ? 'denied' : 'failed', error }));
          }
          return undefined;
        },
      );
    },
    [bucket, pageSize, slot, update],
  );

  /** Finds a child by its name, wherever it is in the pages: the first name that begins with it is it, if it is there. */
  const findChild = useCallback(
    (parent: string, name: string): Promise<Child | undefined> =>
      readSubBucketPage(bucket, { parent, prefix: name, limit: 1 }).then(
        (page) => childrenOf(page, parent).find((child) => child.name === name),
        () => undefined,
      ),
    [bucket],
  );

  // A saved path is shown opened: each level on it is read in turn, and a
  // sub-bucket on it beyond the first page is found by its name.
  useEffect(() => {
    if (initialPath === '') {
      return;
    }
    let gone = false;
    const segments = initialPath.split('/');
    const walk = async () => {
      let parent = '';
      for (let index = 0; ; index += 1) {
        const children = await fetchLevel(parent, '');
        const segment = segments[index];
        if (gone || children === undefined || segment === undefined) {
          return;
        }
        const path = childPath(parent, segment);
        if (!children.some((child) => child.path === path)) {
          const found = await findChild(parent, segment);
          if (gone || found === undefined) {
            return;
          }
          update(parent, (level) => ({ ...level, revealed: [...level.revealed, found] }));
        }
        parent = path;
      }
    };
    void walk();
    return () => {
      gone = true;
    };
  }, [initialPath, fetchLevel, findChild, update]);

  /** Reads a level from its first page, for a filter or again. */
  const read = (path: string, asked: string) => {
    setLevels((previous) => ({ ...previous, [path]: loadingLevel(previous[path], asked) }));
    void fetchLevel(path, asked);
  };

  const expand = (path: string) => {
    setExpanded((previous) => new Set(previous).add(path));
    const level = levels[path];
    if (level === undefined || level.state === 'failed') {
      read(path, level?.asked ?? '');
    }
  };

  const collapse = (path: string) => {
    setExpanded((previous) => {
      const next = new Set(previous);
      next.delete(path);
      return next;
    });
  };

  const choosable = (path: string) => depthOf(path) < maxDepth;

  const choose = (path: string) => {
    if (!choosable(path)) {
      setWhy(tooDeepWords(path, maxDepth));
      return;
    }
    setWhy(null);
    if (!disabled) {
      onChange(path);
    }
    expand(path);
  };

  const loadMore = (path: string) => {
    const level = levels[path];
    if (level === undefined || level.next === undefined || level.loadingMore) {
      return;
    }
    const hadFocus = focused === moreRow(path);
    const controller = slot(path);
    update(path, (previous) => ({ ...previous, loadingMore: true, moreError: null }));
    readSubBucketPage(
      bucket,
      { parent: path, prefix: level.asked, startAfter: level.next, limit: pageSize },
      controller.signal,
    ).then(
      (page) => {
        if (controller.signal.aborted) {
          return;
        }
        const children = childrenOf(page, path);
        update(path, (previous) => ({
          ...previous,
          items: [...previous.items, ...children],
          next: page.next_start_after,
          loadingMore: false,
        }));
        const first = children[0];
        if (hadFocus && first !== undefined) {
          focusWanted.current = true;
          setFocused(nodeRow(first.path));
        }
      },
      (error: unknown) => {
        if (!controller.signal.aborted) {
          update(path, (previous) => ({ ...previous, loadingMore: false, moreError: error }));
        }
      },
    );
  };

  /** The rows shown, in order: what the arrows move through. */
  const rowsOf = (path: string): string[] => {
    const rows = [nodeRow(path)];
    const level = levels[path];
    if (!expanded.has(path) || level === undefined || isLeaf(level)) {
      return rows;
    }
    for (const child of shownOf(level)) {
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

  const moveTo = (row: string | undefined) => {
    if (row === undefined) {
      return;
    }
    focusWanted.current = true;
    setFocused(row);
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
        if (isNode && !isLeaf(level)) {
          if (!expanded.has(path)) {
            expand(path);
          } else if (level !== undefined && (shownOf(level).length > 0 || level.next !== undefined)) {
            moveTo(rows[at + 1]);
          }
        }
        break;
      case 'ArrowLeft':
        if (isNode && expanded.has(path) && !isLeaf(level)) {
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
      default:
        return;
    }
    event.preventDefault();
    event.stopPropagation();
  };

  const nodeOf = (path: string, name: string, ariaLevel: number): ReactNode => {
    const level = levels[path];
    const open = expanded.has(path);
    const leaf = isLeaf(level);
    const chosen = value === path;
    const canChoose = choosable(path);
    const row = nodeRow(path);
    const reasonId = `${baseId}-why-${path}`;
    const icon = path === '' ? 'bi-bucket' : open && !leaf ? 'bi-folder2-open' : 'bi-folder';
    return (
      <li
        key={row}
        role="treeitem"
        className={`sbt-item${chosen ? ' sbt-chosen' : ''}${canChoose ? '' : ' sbt-blocked'}`}
        data-row={row}
        aria-level={ariaLevel}
        aria-expanded={leaf ? undefined : open}
        aria-selected={chosen}
        aria-label={path === '' ? bucket : name}
        aria-describedby={canChoose ? undefined : reasonId}
        tabIndex={active === row ? 0 : -1}
      >
        <div
          className="sbt-row"
          title={path === '' ? `Bucket ${bucket} itself` : canChoose ? path : tooDeepWords(path, maxDepth)}
          onClick={() => {
            setFocused(row);
            focusWanted.current = true;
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
                setFocused(row);
                focusWanted.current = true;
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
          <span className="sbt-name">{path === '' ? bucket : name}</span>
          {canChoose ? null : (
            <>
              <span className="sbt-note-inline" aria-hidden="true">
                too deep to choose
              </span>
              <span id={reasonId} className="visually-hidden">
                {tooDeepWords(path, maxDepth)}
              </span>
            </>
          )}
        </div>
        {open && !leaf && level !== undefined ? groupOf(path, level, ariaLevel + 1) : null}
      </li>
    );
  };

  const groupOf = (path: string, level: Level, ariaLevel: number): ReactNode => {
    const shown = shownOf(level);
    const where = path === '' ? `bucket ${bucket}` : path;
    return (
      <ul role="group" className="sbt-group">
        {level.paged ? (
          <li role="none" className="sbt-line sbt-filter">
            <LevelFilter
              label={`Filter the sub-buckets of ${where}`}
              asked={level.asked}
              onAsk={(asked) => {
                read(path, asked);
              }}
            />
          </li>
        ) : null}
        {shown.map((child) => nodeOf(child.path, child.name, ariaLevel))}
        {level.state === 'loading' ? (
          <li role="none" className="sbt-line sbt-note">
            <Loading />
          </li>
        ) : null}
        {level.state === 'denied' ? (
          <li role="none" className="sbt-line sbt-note">
            You may not see the sub-buckets of {where}.
          </li>
        ) : null}
        {level.state === 'failed' ? (
          <li role="none" className="sbt-line sbt-note">
            <LoadFailure
              error={level.error}
              explain={explainOf(path)}
              onRetry={() => {
                read(path, level.asked);
              }}
              what={`the sub-buckets of ${where}`}
            />
          </li>
        ) : null}
        {level.state === 'ready' && shown.length === 0 && level.asked !== '' ? (
          <li role="none" className="sbt-line sbt-note">
            No sub-bucket of {where} you may see begins with {level.asked}.
          </li>
        ) : null}
        {level.next !== undefined && level.moreError === null ? (
          <li
            role="treeitem"
            className="sbt-item sbt-more"
            data-row={moreRow(path)}
            aria-level={ariaLevel}
            aria-label={`Load more sub-buckets of ${where}`}
            tabIndex={active === moreRow(path) ? 0 : -1}
          >
            <div
              className="sbt-row"
              title={`Show the sub-buckets of ${where} that follow those shown`}
              onClick={() => {
                setFocused(moreRow(path));
                loadMore(path);
              }}
            >
              <span className="sbt-toggle" aria-hidden="true" />
              <i className="bi bi-three-dots sbt-icon" aria-hidden="true" />
              <span className="sbt-name">{level.loadingMore ? 'Loading…' : 'Load more'}</span>
            </div>
          </li>
        ) : null}
        {level.moreError === null ? null : (
          <li role="none" className="sbt-line sbt-note">
            <LoadFailure
              error={level.moreError}
              explain={explainOf(path)}
              onRetry={() => {
                loadMore(path);
              }}
              what={`the next sub-buckets of ${where}`}
            />
          </li>
        )}
      </ul>
    );
  };

  return (
    <div className="sbt-frame">
      <ul ref={treeRef} role="tree" aria-label={label} className="sbt" onKeyDown={onKeyDown}>
        {nodeOf('', bucket, 1)}
      </ul>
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
  /** What follows the path; none for nothing. */
  tail?: string;
  label: string;
  /** Called with the path of a step chosen; without it the steps are text. */
  onPick?: (path: string) => void;
}

/** A path as a breadcrumb: `bucket › a › b › <item>/<GUID>.<ext>`. */
export function PathCrumbs({ bucket, path, tail, label, onPick }: PathCrumbsProps) {
  const chain = chainOf(path);
  const steps: { key: string; text: string; path?: string }[] = chain.map((one) => ({
    key: `p:${one}`,
    text: one === '' ? bucket : (one.split('/').pop() ?? one),
    path: one,
  }));
  if (tail !== undefined && tail !== '') {
    steps.push({ key: 't', text: tail });
  }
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
