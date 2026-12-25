import { useCallback, useEffect, useRef, useState } from 'react';

import { api, unwrap, type AuditPage, type AuditRecord } from '../api/client';
import { navigate, routeHref } from '../router';
import { formatTime } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { Pager, refuseOutOf, type PagerNames, type PagerPlace } from '../ui/Pager';
import { ProblemNotice } from '../ui/ProblemNotice';

const PAGE_SIZE = 50;
// The most the API returns at once; used to walk to the end of the trail.
const WALK_SIZE = 1000;
/** How often the live view asks for what is new. */
export const LIVE_INTERVAL_MS = 5000;
/** The longest the live view waits between asks after failures. */
export const LIVE_MAX_INTERVAL_MS = 60_000;
/** The most rows the live view keeps on the screen. */
export const LIVE_MAX_ROWS = 1000;
/** How long a row that came in live is marked as new. */
const NEW_MARK_MS = 4000;

function fetchPage(after: number, limit: number, signal?: AbortSignal): Promise<AuditPage> {
  return unwrap(api.GET('/audit', { params: { query: { after, limit } }, signal }));
}

function fetchNewest(before: number | undefined, signal?: AbortSignal): Promise<AuditPage> {
  return unwrap(api.GET('/audit', { params: { query: { order: 'desc', before, limit: PAGE_SIZE } }, signal }));
}

/**
 * The number of the newest record there is, asked with one record newest
 * first; undefined from a node of a release that cannot read newest first
 * (it ignores the order, and says no newest number).
 */
async function fetchLatest(signal?: AbortSignal): Promise<number | undefined> {
  const page = await unwrap(api.GET('/audit', { params: { query: { order: 'desc', limit: 1 } }, signal }));
  return page.latest_sequence;
}

/** Where the last page oldest first begins, in a trail whose newest record is `latest`: after floor((latest - 1) / PAGE_SIZE) * PAGE_SIZE. */
export function oldestFirstLastAfterOf(latest: number): number {
  return latest <= 0 ? 0 : Math.floor((latest - 1) / PAGE_SIZE) * PAGE_SIZE;
}

/** The words of the pager newest first: the newest page is the first, the oldest records the last (PLAN BE.2). */
const NEWEST_FIRST_NAMES: PagerNames = {
  first: { name: 'Newest', title: 'Go to the newest records' },
  previous: { name: 'Newer', title: 'Go to newer records' },
  next: { name: 'Older', title: 'Go to older records' },
  last: { name: 'Last page', title: 'Go to the last page: the oldest records' },
};

/** The words of the pager oldest first. */
const OLDEST_FIRST_NAMES: PagerNames = {
  first: { name: 'Oldest', title: 'Go to the oldest records' },
  previous: { name: 'Older', title: 'Go to older records' },
  next: { name: 'Newer', title: 'Go to newer records' },
  last: { name: 'Last page', title: 'Go to the last page: the newest records' },
};

/**
 * How many pages a trail of `latest` records makes newest first, 1 at least.
 * The records are numbered from 1 without gaps, so the number of the newest
 * says how many there are.
 */
export function newestFirstPagesOf(latest: number): number {
  return Math.max(1, Math.ceil(latest / PAGE_SIZE));
}

/**
 * The page, from 1, of the records below `before` newest first in a trail
 * of `latest` records: page 1 is the newest; page p is the records below
 * latest + 1 - (p - 1) * PAGE_SIZE. A place between two pages - records
 * written since it was turned to - counts as the newer of the two.
 */
export function newestFirstPageOf(before: number | undefined, latest: number): number {
  if (before === undefined) {
    return 1;
  }
  const page = Math.floor((latest + 1 - before) / PAGE_SIZE) + 1;
  return Math.min(Math.max(page, 1), newestFirstPagesOf(latest));
}

/** The number below which page `page` (from 1) of a trail of `latest` records begins newest first; undefined for the newest. */
export function newestFirstBeforeOf(page: number, latest: number): number | undefined {
  return page <= 1 ? undefined : latest + 1 - (page - 1) * PAGE_SIZE;
}

/** The page, from 1, of the records after `after` oldest first: page p is the records after (p - 1) * PAGE_SIZE. */
export function oldestFirstPageOf(after: number): number {
  return Math.floor(after / PAGE_SIZE) + 1;
}

/** The place of a page oldest first. */
function ascendingHref(after: number): string {
  return after === 0 ? routeHref(['audit'], { order: 'asc' }) : routeHref(['audit'], { order: 'asc', after: String(after) });
}

/** The place of a page newest first: the newest, or those below a number. */
function newestHref(before?: number): string {
  return before === undefined ? routeHref(['audit']) : routeHref(['audit'], { before: String(before) });
}

interface AuditScreenProps {
  /** Only the records of this action: whole, or a beginning that ends in `*`; "" for every action. */
  action?: string;
  /** Only the records of this resource, whole; "" for every resource. */
  resource?: string;
  /** Oldest first: show the records whose sequence number is greater than this. */
  after: number;
  /** Newest first: show the records below this number; undefined for the newest. */
  before?: number;
  /** Whether the records are shown oldest first, in the order they were written. */
  ascending?: boolean;
}

/**
 * The audit trail. Newest first by default (PLAN Goal Z): a page below a
 * number at a time, and, on the newest page, a live view that shows what is
 * written as it is. Oldest first on asking (`?order=asc`), forward from a
 * number - and always on a node of a release that cannot read newest first.
 */
export function AuditScreen({ action = '', resource = '', after, before, ascending = false }: AuditScreenProps) {
  if (action !== '' || resource !== '') {
    return <Filtered key={`${action} ${resource} ${String(before)}`} action={action} resource={resource} before={before} />;
  }
  if (ascending || after > 0) {
    return <OldestFirst after={after} />;
  }
  return <NewestFirst key={before ?? 'newest'} before={before} />;
}

/** Whether a page was answered by a node that reads newest first: it says the newest number. */
function readsNewestFirst(page: AuditPage | undefined): boolean {
  return page?.latest_sequence !== undefined;
}

function NewestFirst({ before }: { before?: number }) {
  const load = useCallback((signal: AbortSignal) => fetchNewest(before, signal), [before]);
  const page = useLoad(load);
  const [live, setLive] = useState(false);
  // Rows that came in live, newest first, above the page; and when each came.
  const [arrived, setArrived] = useState<AuditRecord[]>([]);
  const [marked, setMarked] = useState<Set<number>>(() => new Set());
  const [liveError, setLiveError] = useState<unknown>(null);
  const atNewest = before === undefined;

  // A node of an older release ignores the order and answers oldest first:
  // it is read the old way, and told.
  if (page.data !== undefined && !readsNewestFirst(page.data)) {
    return <OldestFirst after={0} olderNode />;
  }

  const records = page.data === undefined ? [] : [...arrived, ...page.data.records];
  const newestShown = records[0]?.sequence ?? page.data?.latest_sequence ?? 0;
  const nextBefore = page.data?.next_before;
  // The records are numbered from 1 without gaps: the newest number says how
  // many pages there are, and where each begins (PLAN BE.2).
  const latest = page.data?.latest_sequence;
  const pages = latest === undefined ? undefined : newestFirstPagesOf(latest);
  const shown = latest === undefined ? 1 : newestFirstPageOf(before, latest);
  const toPage = (asked: number) => {
    const below = latest === undefined ? undefined : newestFirstBeforeOf(asked, latest);
    navigate(newestHref(below));
  };

  // The pager, above the records and below them (PLAN BE.1); the live view,
  // the order and Refresh above them only.
  const pagerOf = (place: PagerPlace) => (
    <Pager
      place={place}
      page={shown}
      pages={pages}
      names={NEWEST_FIRST_NAMES}
      hasPrevious={!atNewest}
      hasNext={nextBefore !== undefined}
      onFirst={() => {
        navigate(newestHref());
      }}
      onPrevious={() => {
        const newer = (before ?? 0) + PAGE_SIZE;
        navigate(latest !== undefined && newer > latest ? newestHref() : newestHref(newer));
      }}
      onNext={() => {
        if (nextBefore !== undefined) {
          navigate(newestHref(nextBefore));
        }
      }}
      onLast={
        pages !== undefined && shown < pages
          ? () => {
              toPage(pages);
            }
          : undefined
      }
      refuse={(asked) => (pages === undefined ? 'The number of pages is not known yet.' : refuseOutOf(asked, pages))}
      onGo={toPage}
    >
      {place === 'top' ? (
        <>
          <button
            type="button"
            className="btn btn-outline-secondary"
            onClick={() => {
              navigate(ascendingHref(0));
            }}
            title="Read the trail from its first record, oldest first"
          >
            <i className="bi bi-sort-numeric-down" aria-hidden="true" /> <span className="btn-text">Oldest first</span>
          </button>
          <button
            type="button"
            className="btn btn-outline-secondary"
            onClick={() => {
              setArrived([]);
              page.reload();
            }}
            title="Load this again"
          >
            <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Refresh</span>
          </button>
          {atNewest ? (
            <label className="form-check form-switch live-switch">
              <input
                className="form-check-input"
                type="checkbox"
                role="switch"
                checked={live}
                disabled={page.data === undefined}
                onChange={(event) => {
                  setLive(event.target.checked);
                  setLiveError(null);
                }}
              />
              <span className="form-check-label">Live</span>
            </label>
          ) : null}
        </>
      ) : null}
    </Pager>
  );

  return (
    <>
      <h1>Audit log</h1>
      <FilterForm action="" resource="" />
      <ProblemNotice error={page.error} />

      <section className="card card-body panel" aria-labelledby="audit-records">
        <h2 id="audit-records">{atNewest ? 'Newest records' : `Records before number ${String(before)}`}</h2>
        {pagerOf('top')}
        {live && page.data !== undefined ? (
          <LiveFeed
            since={newestShown}
            onRecords={(fresh) => {
              // Newest first, on top; the screen keeps a bounded number of rows.
              const ordered = [...fresh].reverse();
              setArrived((rows) => [...ordered, ...rows].slice(0, LIVE_MAX_ROWS));
              setMarked(new Set(fresh.map((record) => record.sequence)));
            }}
            onUnmark={() => {
              setMarked(new Set());
            }}
            onError={setLiveError}
          />
        ) : null}
        <p className="form-hint" role="status" aria-live="polite">
          {live ? `Live: new records appear at the top as they are written, every ${String(LIVE_INTERVAL_MS / 1000)} seconds.` : ''}
          {live && liveError !== null ? ' The last ask failed; asking again, less often.' : ''}
        </p>
        {page.loading ? <Loading /> : null}
        {page.data !== undefined && records.length === 0 ? <p>There are no records here.</p> : null}
        {records.length > 0 ? <RecordTable records={records} marked={marked} /> : null}
        {pagerOf('bottom')}
      </section>
    </>
  );
}

interface LiveFeedProps {
  /** The number of the newest record shown: what is asked for is after it. */
  since: number;
  onRecords: (records: AuditRecord[]) => void;
  onUnmark: () => void;
  onError: (error: unknown) => void;
}

/**
 * Asks for the records written since the newest shown, every few seconds,
 * while it is mounted and the page is visible; after a failure less often,
 * up to a minute. Nothing it asks is written to the audit trail - a read is
 * not - and it extends no session: a session ends at its time (ADR-0027),
 * and the console's lock screen takes over as for any other request.
 */
function LiveFeed({ since, onRecords, onUnmark, onError }: LiveFeedProps) {
  const latest = useRef({ since, onRecords, onUnmark, onError });
  latest.current = { since, onRecords, onUnmark, onError };
  useEffect(() => {
    const stop = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    let unmark: ReturnType<typeof setTimeout> | undefined;
    let wait = LIVE_INTERVAL_MS;
    const ask = async () => {
      if (document.hidden) {
        timer = setTimeout(() => void ask(), LIVE_INTERVAL_MS);
        return;
      }
      try {
        let cursor = latest.current.since;
        const fresh: AuditRecord[] = [];
        // What came since, oldest first, a page at a time - at most as many as the screen keeps.
        for (;;) {
          const page = await fetchPage(cursor, WALK_SIZE, stop.signal);
          fresh.push(...page.records);
          if (page.next_after === undefined || page.next_after <= cursor || fresh.length >= LIVE_MAX_ROWS) {
            break;
          }
          cursor = page.next_after;
        }
        if (stop.signal.aborted) {
          return;
        }
        latest.current.onError(null);
        wait = LIVE_INTERVAL_MS;
        if (fresh.length > 0) {
          latest.current.onRecords(fresh.slice(-LIVE_MAX_ROWS));
          clearTimeout(unmark);
          unmark = setTimeout(() => {
            latest.current.onUnmark();
          }, NEW_MARK_MS);
        }
      } catch (error) {
        if (stop.signal.aborted) {
          return;
        }
        latest.current.onError(error);
        wait = Math.min(wait * 2, LIVE_MAX_INTERVAL_MS);
      }
      timer = setTimeout(() => void ask(), wait);
    };
    timer = setTimeout(() => void ask(), LIVE_INTERVAL_MS);
    return () => {
      stop.abort();
      clearTimeout(timer);
      clearTimeout(unmark);
    };
  }, []);
  return null;
}

/**
 * The audit trail in the order it was written. The API pages forward from a
 * sequence number, so the place in the trail is that number and lives in the
 * address.
 */
function OldestFirst({ after, olderNode = false }: { after: number; olderNode?: boolean }) {
  // Each page read keeps the `after` it was asked with: while the next is
  // read, the one before is still on screen, and nothing of it is counted.
  const load = useCallback(async () => ({ ...(await fetchPage(after, PAGE_SIZE)), after }), [after]);
  const page = useLoad(load);
  const action = useAction();
  const current = page.data?.after === after;
  const nextAfter = current ? page.data?.next_after : undefined;
  // The walk to the newest records while it goes on. It is given up when
  // the screen goes away: its requests are aborted, and it goes nowhere.
  const walking = useRef<AbortController | null>(null);
  useEffect(
    () => () => {
      walking.current?.abort();
    },
    [],
  );
  // Starts what goes to another page - the walk, or the questions of a
  // page typed - giving up the one before; given up with the screen too.
  const begin = (): AbortController => {
    walking.current?.abort();
    const going = new AbortController();
    walking.current = going;
    return going;
  };

  // Why the page typed could not be gone to, once asked about.
  const [goRefused, setGoRefused] = useState<string | null>(null);
  const shown = oldestFirstPageOf(after);
  // A page with no next one is the last: then the number of pages is known.
  const pages = current && nextAfter === undefined ? shown : undefined;

  // The last page: that of the newest record, as a page typed would show it
  // (PLAN BE.2). The number of the newest record is asked first; a node of a
  // release that cannot say it is walked to the end instead: next_after
  // followed in the largest steps allowed, and the page of the last record
  // of the last step shown. A next_after that does not lie ahead of the step
  // it came with ends the walk where it is: following it would ask for the
  // same records for ever.
  const newest = () => {
    const walk = begin();
    void action.run(async () => {
      const latest = await fetchLatest(walk.signal);
      if (walk.signal.aborted) {
        return;
      }
      if (latest !== undefined) {
        walking.current = null;
        navigate(ascendingHref(oldestFirstLastAfterOf(latest)));
        return;
      }
      let cursor = after;
      let last = await fetchPage(cursor, WALK_SIZE, walk.signal);
      while (!walk.signal.aborted && last.next_after !== undefined && last.next_after > cursor) {
        cursor = last.next_after;
        last = await fetchPage(cursor, WALK_SIZE, walk.signal);
      }
      if (walk.signal.aborted) {
        return;
      }
      walking.current = null;
      const newestRecord = last.records.at(-1)?.sequence ?? cursor;
      navigate(ascendingHref(newestRecord === 0 ? 0 : Math.floor((newestRecord - 1) / PAGE_SIZE) * PAGE_SIZE));
    });
  };

  // A page typed: the records are numbered from 1 without gaps, so page p
  // is those after (p - 1) * PAGE_SIZE. Once the last page is shown the
  // pager refuses one past it; otherwise the number of the newest record is
  // asked first - or, of a node that cannot say it, one record of the page -
  // and one past the end is refused in words, and nothing moves. What is
  // asked is given up when the screen goes away, and leads nowhere then.
  const toPage = (asked: number) => {
    setGoRefused(null);
    const from = (asked - 1) * PAGE_SIZE;
    if (asked === 1 || pages !== undefined || asked <= shown) {
      navigate(ascendingHref(from));
      return;
    }
    const going = begin();
    const beyond = `There is no page ${asked.toLocaleString('en')}: the trail ends before it.`;
    void action.run(async () => {
      const latest = await fetchLatest(going.signal);
      if (going.signal.aborted) {
        return;
      }
      const there = latest !== undefined ? from < latest : (await fetchPage(from, 1, going.signal)).records.length > 0;
      if (going.signal.aborted) {
        return;
      }
      walking.current = null;
      if (!there) {
        setGoRefused(beyond);
        return;
      }
      navigate(ascendingHref(from));
    });
  };

  // The pager, above the records and below them (PLAN BE.1); Refresh above them only.
  const pagerOf = (place: PagerPlace) => (
    <Pager
      place={place}
      page={shown}
      pages={pages}
      names={OLDEST_FIRST_NAMES}
      hasPrevious={after > 0}
      hasNext={nextAfter !== undefined}
      onFirst={() => {
        setGoRefused(null);
        navigate(ascendingHref(0));
      }}
      onPrevious={() => {
        setGoRefused(null);
        navigate(ascendingHref(Math.max(0, after - PAGE_SIZE)));
      }}
      onNext={() => {
        setGoRefused(null);
        if (nextAfter !== undefined) {
          navigate(ascendingHref(nextAfter));
        }
      }}
      onLast={
        action.busy || nextAfter === undefined
          ? undefined
          : () => {
              setGoRefused(null);
              newest();
            }
      }
      refuse={(asked) => (pages === undefined ? undefined : refuseOutOf(asked, pages))}
      onGo={toPage}
      busy={action.busy}
      note={goRefused ?? undefined}
    >
      {place === 'top' ? (
        <button type="button" className="btn btn-outline-secondary" onClick={page.reload} title="Load this again">
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Refresh</span>
        </button>
      ) : null}
    </Pager>
  );

  return (
    <>
      <h1>Audit log</h1>
      {olderNode ? (
        <p className="form-hint">This node cannot read the trail newest first; it is shown oldest first.</p>
      ) : (
        <p>
          <a href={newestHref()}>Newest first, with the live view</a>
        </p>
      )}
      <ProblemNotice error={action.error ?? page.error} />

      <section className="card card-body panel" aria-labelledby="audit-records">
        <h2 id="audit-records">{after === 0 ? 'Records from the beginning' : `Records after number ${String(after)}`}</h2>
        {pagerOf('top')}
        {page.loading ? <Loading /> : null}
        {page.data !== undefined && page.data.records.length === 0 ? <p>There are no records here.</p> : null}
        {page.data !== undefined && page.data.records.length > 0 ? <RecordTable records={page.data.records} /> : null}
        {pagerOf('bottom')}
      </section>
    </>
  );
}

/** The choices of the filter of actions: their words, and what is asked; "typed" asks what is typed. */
export const ACTION_CHOICES: { value: string; label: string }[] = [
  { value: '', label: 'All' },
  { value: 'notification:*', label: 'Notifications sent' },
  { value: 'auth:SignIn', label: 'Sign-ins' },
  { value: 'admin:*', label: 'Changes' },
  { value: 'typed', label: 'An action typed' },
];

/** The place of the records of an action and a resource, newest first; `before` for those below a number. */
export function filteredHref(action: string, resource: string, before?: number): string {
  const query: Record<string, string> = {};
  if (action !== '') {
    query.action = action;
  }
  if (resource !== '') {
    query.resource = resource;
  }
  if (before !== undefined) {
    query.before = String(before);
  }
  return Object.keys(query).length === 0 ? newestHref() : routeHref(['audit'], query);
}

/**
 * The filter of the trail (ADR-0057 item 7): an action - all, the
 * notifications sent, the sign-ins, the changes, or one typed, whole or a
 * beginning that ends in `*` - and a resource, whole. What is asked is in
 * the address, so a filtered reading can be shared and gone back to. What a
 * filter may hold is the API's to say.
 */
function FilterForm({ action, resource }: { action: string; resource: string }) {
  const known = ACTION_CHOICES.some((one) => one.value === action && one.value !== 'typed');
  const [choice, setChoice] = useState(known ? action : 'typed');
  const [typed, setTyped] = useState(known ? '' : action);
  const [place, setPlace] = useState(resource);
  const asked = choice === 'typed' ? typed.trim() : choice;
  return (
    <form
      className="card card-body panel form-grid"
      aria-label="Filter the records"
      onSubmit={(event) => {
        event.preventDefault();
        navigate(filteredHref(asked, place.trim()));
      }}
    >
      <label className="field">
        <span>Action</span>
        <select
          className="form-select"
          name="action"
          value={choice}
          onChange={(event) => {
            setChoice(event.target.value);
          }}
        >
          {ACTION_CHOICES.map((one) => (
            <option key={one.value} value={one.value}>
              {one.label}
            </option>
          ))}
        </select>
      </label>
      {choice === 'typed' ? (
        <label className="field">
          <span>Action typed</span>
          <input
            className="form-control"
            name="action_typed"
            autoCapitalize="none"
            spellCheck={false}
            placeholder="notification:Delivered, or admin:*"
            value={typed}
            onChange={(event) => {
              setTyped(event.target.value);
            }}
          />
        </label>
      ) : null}
      <label className="field field-full">
        <span>Resource</span>
        <input
          className="form-control"
          name="resource"
          autoCapitalize="none"
          spellCheck={false}
          placeholder="arn:cactusfs:admin:::target/hook - whole; empty for every resource"
          value={place}
          onChange={(event) => {
            setPlace(event.target.value);
          }}
        />
      </label>
      <div className="form-actions d-flex flex-wrap gap-2">
        <button type="submit" className="btn btn-primary" title="Show the records of this action and resource, newest first">
          <i className="bi bi-funnel" aria-hidden="true" /> <span className="btn-text">Filter</span>
        </button>
        {action === '' && resource === '' ? null : (
          <a className="btn btn-outline-secondary" href={newestHref()} title="Show every record, newest first">
            <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Clear the filter</span>
          </a>
        )}
      </div>
    </form>
  );
}

function fetchFiltered(action: string, resource: string, before: number | undefined, signal: AbortSignal): Promise<AuditPage> {
  return unwrap(
    api.GET('/audit', {
      params: {
        query: {
          order: 'desc',
          limit: PAGE_SIZE,
          before,
          ...(action === '' ? {} : { action: [action] }),
          ...(resource === '' ? {} : { resource }),
        },
      },
      signal,
    }),
  );
}

/**
 * The records of an action and a resource, newest first, a page below a
 * number at a time. A filtered reading reads at most 10 000 records a page
 * (ADR-0057 item 7): when it stopped short, where it stopped is said, and
 * reading on from there is asked for, not done unasked. A node of an older
 * release that does not filter says so, and its records are not shown as
 * though they were filtered.
 */
function Filtered({ action, resource, before }: { action: string; resource: string; before?: number }) {
  const load = useCallback((signal: AbortSignal) => fetchFiltered(action, resource, before, signal), [action, resource, before]);
  const page = useLoad(load);
  const data = page.data;
  const filters = data?.filter !== undefined;
  const records = data?.records ?? [];
  const nextBefore = data?.next_before;
  // Where a reading that stopped short stopped: what is older is read on from there, when asked.
  const scannedTo = filters && nextBefore === undefined ? data?.scanned_to : undefined;
  const what = [action === '' ? '' : `action ${action}`, resource === '' ? '' : `resource ${resource}`]
    .filter((one) => one !== '')
    .join(', ');
  return (
    <>
      <h1>Audit log</h1>
      <FilterForm action={action} resource={resource} />
      <ProblemNotice error={page.error} />
      <section className="card card-body panel" aria-labelledby="audit-records">
        <h2 id="audit-records">
          Records of {what}
          {before === undefined ? '' : `, before number ${String(before)}`}
        </h2>
        <div className="d-flex flex-wrap gap-2">
          <button
            type="button"
            className="btn btn-outline-secondary"
            disabled={before === undefined}
            onClick={() => {
              navigate(filteredHref(action, resource));
            }}
            title="Go to the newest records of this filter"
          >
            <i className="bi bi-chevron-double-left" aria-hidden="true" /> <span className="btn-text">Newest</span>
          </button>
          <button
            type="button"
            className="btn btn-outline-secondary"
            disabled={nextBefore === undefined}
            onClick={() => {
              if (nextBefore !== undefined) {
                navigate(filteredHref(action, resource, nextBefore));
              }
            }}
            title="Go to older records of this filter"
          >
            <span className="btn-text">Older</span> <i className="bi bi-chevron-right" aria-hidden="true" />
          </button>
          <button type="button" className="btn btn-outline-secondary" onClick={page.reload} title="Load this again">
            <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Refresh</span>
          </button>
        </div>
        {page.loading ? <Loading /> : null}
        {data !== undefined && !filters ? (
          <p className="form-hint">
            The node that answered cannot filter the trail (an older release): nothing is shown as though it were filtered.
            Try again in a moment, or <a href={newestHref()}>read every record</a>.
          </p>
        ) : null}
        {filters && records.length === 0 ? <p>No record of this filter is here.</p> : null}
        {filters && records.length > 0 ? <RecordTable records={records} /> : null}
        {scannedTo !== undefined && scannedTo > 1 ? (
          <p className="form-hint" role="status">
            Scanned to record {scannedTo.toLocaleString('en')}: a reading looks at 10,000 records at most.{' '}
            <a href={filteredHref(action, resource, scannedTo)}>Go on searching older records</a>
          </p>
        ) : null}
      </section>
    </>
  );
}

function RecordTable({ records, marked }: { records: AuditRecord[]; marked?: ReadonlySet<number> }) {
  return (
    <table className="table table-hover align-middle grid">
      <thead>
        <tr>
          <th scope="col">Number</th>
          <th scope="col">Time</th>
          <th scope="col">Actor</th>
          <th scope="col">Action</th>
          <th scope="col">Resource</th>
          <th scope="col">Outcome</th>
          <th scope="col">Details</th>
        </tr>
      </thead>
      <tbody>
        {records.map((record) => (
          <tr key={record.sequence} className={marked?.has(record.sequence) === true ? 'audit-new' : undefined}>
            <td data-label="Number">{record.sequence}</td>
            <td data-label="Time">{formatTime(record.time)}</td>
            <td data-label="Actor">{record.actor || '-'}</td>
            <td data-label="Action">{record.action}</td>
            <td data-label="Resource">{record.resource || '-'}</td>
            <td data-label="Outcome">{record.outcome}</td>
            <td data-label="Details">
              <RecordDetails record={record} />
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

/** The order the details of a record of a notification or a test of a target are read in (ADR-0057): what, where, then how it went. */
const NOTIFICATION_ORDER = [
  'target',
  'kind',
  'endpoint',
  'endpoint_path_set',
  'bucket',
  'key',
  'version',
  'event',
  'event_id',
  'change',
  'result',
  'attempts',
  'class',
  'status',
  'test_id',
  'suppressed',
  'node',
];

/** The details of a record: those of a notification or a target's test in a readable order, the others as they came. */
export function orderedDetails(record: AuditRecord): [string, string][] {
  const details = Object.entries(record.details ?? {});
  if (!record.action.startsWith('notification:') && record.action !== 'admin:TestTarget') {
    return details;
  }
  const rank = (name: string) => {
    const at = NOTIFICATION_ORDER.indexOf(name);
    return at === -1 ? NOTIFICATION_ORDER.length : at;
  };
  return [...details].sort(([a], [b]) => rank(a) - rank(b) || a.localeCompare(b));
}

function RecordDetails({ record }: { record: AuditRecord }) {
  return (
    <details>
      <summary aria-label={`Details of record ${String(record.sequence)}`}>Show</summary>
      <dl className="facts">
        {record.access_key_id === undefined ? null : (
          <>
            <dt>Access key ID</dt>
            <dd>
              <code>{record.access_key_id}</code>
            </dd>
          </>
        )}
        {record.source_ip === undefined ? null : (
          <>
            <dt>Source address</dt>
            <dd>{record.source_ip}</dd>
          </>
        )}
        {record.request_id === undefined ? null : (
          <>
            <dt>Request ID</dt>
            <dd>
              <code>{record.request_id}</code>
            </dd>
          </>
        )}
        {orderedDetails(record).map(([name, value]) => (
          <div key={name} className="facts-pair">
            <dt>{name}</dt>
            <dd>{value}</dd>
          </div>
        ))}
        <dt>Hash</dt>
        <dd>
          <code>{record.hash}</code>
        </dd>
        <dt>Previous hash</dt>
        <dd>
          <code>{record.previous_hash}</code>
        </dd>
      </dl>
    </details>
  );
}
