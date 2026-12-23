import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react';

import { api, unwrap, type UpdatesView } from '../api/client';

/**
 * What the node last found of releases, as the sidebar says it under the
 * version line (PLAN BD.1):
 * - `offer`: a release may be installed: the newest listed (`newest`) and
 *   the newest that may be installed (`installable`) - "Latest v0.19.0 ·
 *   update available" when they are one, "Latest v1.0.0 · v0.19.0 may be
 *   installed" when they are not;
 * - `listed`: newer releases were listed, none of which may be installed
 *   from the running one; the newest of them;
 * - `current`: the source was read and lists nothing newer ("Up to date");
 * - `failed`: the last check could not be read, and nothing newer is known;
 * - `unchecked`: the node has not asked since it started ("Not checked yet");
 * - `no-source`: no update source is set ("Not checked: no update source").
 */
export type LatestRelease =
  | { kind: 'offer'; newest: string; installable: string }
  | { kind: 'listed'; version: string }
  | { kind: 'current' }
  | { kind: 'failed' }
  | { kind: 'unchecked' }
  | { kind: 'no-source' };

/**
 * What the sidebar says of what a view of the updates found. The newest
 * release is the first of `available`, which is newest first; the newest
 * that may be installed is the one the API names (`next_step`), or else the
 * first allowed of `available`.
 */
export function latestOf(view: UpdatesView): LatestRelease {
  const installable = view.next_step !== undefined && view.next_step !== '' ? view.next_step : view.available.find((release) => release.allowed)?.version;
  if (installable !== undefined) {
    return { kind: 'offer', newest: view.available[0]?.version ?? installable, installable };
  }
  const newest = view.available[0];
  if (newest !== undefined) {
    return { kind: 'listed', version: newest.version };
  }
  if (!view.source_configured) {
    return { kind: 'no-source' };
  }
  if (view.checked_at === undefined) {
    return { kind: 'unchecked' };
  }
  return view.last_error === undefined ? { kind: 'current' } : { kind: 'failed' };
}

/** What the console knows of releases for its "update available" badge and the latest release under the version line. */
export interface UpdatesNotice {
  /**
   * Whether the API, when last asked, listed a release that may be installed
   * from the running one. False until it answered, and whenever it would not
   * or could not say.
   */
  available: boolean;
  /**
   * What the node last found of releases (PLAN BD.1); null until the API
   * answered, and whenever it would not or could not say - a refusal shows
   * nothing.
   */
  latest: LatestRelease | null;
  /** Tells what `GET /updates` or a check answered: the badge follows it. */
  report: (view: UpdatesView) => void;
}

// A screen shown by itself - in a test, say - has no badge to tell.
const NOBODY: UpdatesNotice = { available: false, latest: null, report: () => undefined };

export const UpdatesNoticeContext = createContext<UpdatesNotice>(NOBODY);

/** The badge's state, for a screen that learns something about releases. */
export function useUpdatesNotice(): UpdatesNotice {
  return useContext(UpdatesNoticeContext);
}

/**
 * Asks `GET /updates` once, when the signed-in console is shown, and keeps
 * whether a release is offered, and what was found (latestOf). Any refusal - 401, 403, a 501 or a 404 of a
 * node of an earlier release - hides the badge and says nothing: the badge
 * is a hint, and the Updates screen says why when it is opened. What a
 * screen reports later replaces what was asked.
 */
export function useAskedUpdates(): UpdatesNotice {
  const [latest, setLatest] = useState<LatestRelease | null>(null);
  // Whether a screen has reported since: an answer to the first question
  // that comes after it is older than what was reported, and is not kept.
  const reported = useRef(false);

  useEffect(() => {
    let current = true;
    const stop = new AbortController();
    unwrap(api.GET('/updates', { signal: stop.signal })).then(
      (view) => {
        if (current && !reported.current) {
          setLatest(latestOf(view));
        }
      },
      () => {
        if (current && !reported.current) {
          setLatest(null);
        }
      },
    );
    return () => {
      current = false;
      stop.abort();
    };
  }, []);

  const report = useCallback((view: UpdatesView) => {
    reported.current = true;
    setLatest(latestOf(view));
  }, []);

  return useMemo(() => ({ available: latest?.kind === 'offer', latest, report }), [latest, report]);
}
