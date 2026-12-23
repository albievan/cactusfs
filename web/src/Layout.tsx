import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react';

import type { Identity, ServerVersion } from './api/client';
import { navigate, routeHref, useRoute } from './router';
import { ActivityBar } from './ui/ActivityBar';
import { BrandLockup } from './ui/BrandLockup';
import { UpdatesNoticeContext, useAskedUpdates } from './updates/context';
import { useUploads } from './uploads/context';

/** A place under a section of the navigation, under a group's heading or none. */
interface SubSection {
  /** The second segment of its address. */
  segment: string;
  label: string;
  icon: string;
  /** The heading of the group it stands in, when it is in one. */
  group?: string;
}

interface Section {
  segment: string;
  label: string;
  icon: string;
  /** The places under it, shown under it in the navigation. */
  children?: SubSection[];
}

/**
 * The places under Settings (Albie, 2026-12-12): how the deployment sends
 * email, how deep sub-buckets nest (ADR-0039), how large an upload may be
 * (ADR-0046), how files are sent by email (ADR-0051), and - under Platform - what
 * every node is configured with and the work the nodes do in the background
 * (PLAN Goal AG). The first is where Settings itself leads.
 */
export const SETTINGS_PAGES: SubSection[] = [
  { segment: 'email', label: 'Email', icon: 'bi-envelope' },
  { segment: 'sub-buckets', label: 'Sub-buckets', icon: 'bi-diagram-3' },
  { segment: 'uploads', label: 'Uploads', icon: 'bi-cloud-arrow-up' },
  { segment: 'sharing', label: 'Sharing', icon: 'bi-send' },
  { segment: 'nodes', label: 'CactusFS Nodes', icon: 'bi-hdd-stack', group: 'Platform' },
  { segment: 'activities', label: 'Activities', icon: 'bi-activity', group: 'Platform' },
];

/** The places in order, those of one group together under its heading. */
function groupsOf(pages: SubSection[]): { group?: string; pages: SubSection[] }[] {
  const runs: { group?: string; pages: SubSection[] }[] = [];
  for (const page of pages) {
    const last = runs[runs.length - 1];
    if (last !== undefined && last.group === page.group) {
      last.pages.push(page);
    } else {
      runs.push({ group: page.group, pages: [page] });
    }
  }
  return runs;
}

const SECTIONS: Section[] = [
  { segment: 'buckets', label: 'Buckets', icon: 'bi-bucket' },
  { segment: 'email-shares', label: 'Email shares', icon: 'bi-envelope-paper' },
  { segment: 'users', label: 'Users', icon: 'bi-person' },
  { segment: 'groups', label: 'Groups', icon: 'bi-people' },
  { segment: 'roles', label: 'Roles', icon: 'bi-person-badge' },
  { segment: 'policies', label: 'Policies', icon: 'bi-shield-lock' },
  { segment: 'access', label: 'Who may do this?', icon: 'bi-person-check' },
  { segment: 'tags', label: 'Tags', icon: 'bi-tags' },
  { segment: 'targets', label: 'Targets', icon: 'bi-broadcast' },
  { segment: 'cluster', label: 'Cluster', icon: 'bi-hdd-network' },
  { segment: 'settings', label: 'Settings', icon: 'bi-gear', children: SETTINGS_PAGES },
  { segment: 'updates', label: 'Updates', icon: 'bi-arrow-up-circle' },
  { segment: 'audit', label: 'Audit log', icon: 'bi-journal-text' },
];

const FOLDED_KEY = 'cactusfs.nav.folded';

function readFolded(): boolean {
  try {
    return window.localStorage.getItem(FOLDED_KEY) === '1';
  } catch {
    return false;
  }
}

function rememberFolded(folded: boolean): void {
  try {
    window.localStorage.setItem(FOLDED_KEY, folded ? '1' : '0');
  } catch {
    // Not remembered, then.
  }
}

/**
 * Which build the console talks to, as the line under the logo says it and
 * as its hint does. A build "0" was not numbered: a local build.
 */
export function describeBuild(server: ServerVersion): { line: string; hint: string } {
  const build = server.build === '0' || server.build === '' ? 'local build' : `build ${server.build}`;
  const commit = server.commit === undefined || server.commit === '' ? '' : `, commit ${server.commit}`;
  return {
    line: `v${server.version} \u00b7 ${build}`,
    hint: `Version ${server.version}, ${build}${commit}`,
  };
}

interface LayoutProps {
  /** Who is signed in, as the API reported it. */
  identity: Identity;
  /** Ends the session. */
  onSignOut: () => void;
  /** The screen. */
  children: ReactNode;
}

/**
 * The frame around every screen: the navigation down the left side - the
 * logo, under it the version and the build of what answers, the search
 * field, the sections, who is signed in - and the screen beside it. The
 * navigation folds to its icons, and remembers that it was folded; the
 * search field is then a magnifier that unfolds it, and the version line is
 * not shown. On a phone the line is beside the logo.
 *
 * Above the screen, and always in view, is the bar that says what the
 * console is doing: on a wide screen at the top of the column of the screen,
 * on a phone under the navigation that lies across the top, and held there
 * with it. The stylesheet does that; here the navigation and the bar are
 * together in one element so that it can.
 *
 * Signing out ends the uploads with the session. While files are on their
 * way it is asked first, in the bar, where the uploads are.
 *
 * Under the version line is a badge, "update available", when the API
 * lists a release that may be installed from the running one. It is asked
 * once when the console is shown, and follows what the Updates screen
 * learns after; a refusal hides it without a word.
 */
export function Layout({ identity, onSignOut, children }: LayoutProps) {
  const route = useRoute();
  const active = route.segments[0] ?? 'buckets';
  const activeItem = route.segments[1];
  const [folded, setFolded] = useState(readFolded);
  // What is typed into the search field; on the search screen, what was
  // searched for.
  const searched = route.segments[0] === 'search' ? (route.query.get('q') ?? '') : null;
  const [sought, setSought] = useState(searched ?? '');
  // The field follows the address: when the search that is on screen
  // changes - by the form of the screen, a link, the back button - it says
  // that search. Elsewhere it keeps what was typed.
  const [followed, setFollowed] = useState(searched);
  if (searched !== followed) {
    setFollowed(searched);
    if (searched !== null) {
      setSought(searched);
    }
  }
  const uploads = useUploads();
  // Whether the question "sign out and stop the uploads?" is being asked.
  const [leaving, setLeaving] = useState(false);
  // The control that asked it: the keyboard is back on it when the answer is "stay".
  const signOutButton = useRef<HTMLButtonElement>(null);
  const searchField = useRef<HTMLInputElement>(null);
  const focusSearch = useRef(false);
  // A node of the release before this line was added answers without
  // `server`, and during a rolling upgrade it may be the one that answers:
  // then there is no line, and nothing else is the worse for it.
  const server: ServerVersion | undefined = identity.server;
  const build = server === undefined ? null : describeBuild(server);
  const updates = useAskedUpdates();

  const fold = () => {
    rememberFolded(!folded);
    setFolded(!folded);
  };

  // The magnifier of a folded navigation: unfold it, and put the cursor in
  // the field once it is there to take it.
  const openSearch = () => {
    focusSearch.current = true;
    rememberFolded(false);
    setFolded(false);
  };

  useEffect(() => {
    if (!folded && focusSearch.current) {
      focusSearch.current = false;
      searchField.current?.focus();
    }
  }, [folded]);

  // Signing out with nothing on its way is done at once, as it always was.
  // Uploads end with the session: with one on its way it asks first. A
  // deletion runs on the server and goes on (PLAN Goal AG).
  const signOut = () => {
    if (uploads.busy()) {
      setLeaving(true);
    } else {
      onSignOut();
    }
  };

  const search = (event: FormEvent) => {
    event.preventDefault();
    const q = sought.trim();
    if (q !== '') {
      navigate(routeHref(['search'], { q }));
    }
  };

  return (
    <UpdatesNoticeContext.Provider value={updates}>
      <div className={folded ? 'layout layout-folded' : 'layout'}>
        <div className="layout-top">
          <header className="sidebar">
            <div className="sidebar-head">
              <a className="sidebar-brand" href={routeHref(['buckets'])}>
                <span className="sidebar-logo">
                  <BrandLockup markOnly={folded} compact />
                </span>
              </a>
              {build !== null && (
                <p className="sidebar-version" title={build.hint}>
                  {build.line}
                </p>
              )}
              {updates.available ? (
                <a className="sidebar-update" href={routeHref(['updates'])} title="A newer release may be installed: see Updates">
                  <i className="bi bi-arrow-up-circle-fill" aria-hidden="true" />
                  <span className="sidebar-update-text">update available</span>
                </a>
              ) : null}
            </div>
            <form className="sidebar-search" role="search" aria-label="Search" onSubmit={search}>
              <label className="visually-hidden" htmlFor="sidebar-search-field">
                Search buckets and objects
              </label>
              <input
                ref={searchField}
                id="sidebar-search-field"
                className="form-control form-control-sm"
                type="search"
                name="q"
                placeholder="Search"
                maxLength={256}
                autoCapitalize="none"
                autoComplete="off"
                spellCheck={false}
                value={sought}
                onChange={(event) => {
                  setSought(event.target.value);
                }}
              />
              <button
                type="submit"
                className="btn btn-outline-light btn-sm sidebar-button"
                title="Search buckets, sub-buckets and objects: text, wild*card? or rx:regular expression; bucket: or obj: first for one kind"
              >
                <i className="bi bi-search" aria-hidden="true" />
                <span className="visually-hidden">Search</span>
              </button>
            </form>
            <button
              type="button"
              className="btn btn-outline-light btn-sm sidebar-button sidebar-search-open"
              onClick={openSearch}
              aria-label="Show the search field"
              title="Search buckets and objects"
            >
              <i className="bi bi-search" aria-hidden="true" />
            </button>
            <nav className="sections" aria-label="Sections">
              <ul className="nav nav-pills flex-column">
                {SECTIONS.map((section) => {
                  const here = section.segment === active;
                  const children = section.children ?? [];
                  // The place under the section that is on screen: its first
                  // when the address names none.
                  const current = here ? (children.find((child) => child.segment === activeItem) ?? (activeItem === undefined ? children[0] : undefined)) : undefined;
                  return (
                    <li className="nav-item" key={section.segment}>
                      <a
                        className={here ? 'nav-link active' : 'nav-link'}
                        href={routeHref([section.segment])}
                        aria-current={here ? (current === undefined && activeItem === undefined ? 'page' : 'true') : undefined}
                        title={folded ? section.label : undefined}
                      >
                        <i className={`bi ${section.icon}`} aria-hidden="true" />
                        <span className="nav-label">{section.label}</span>
                      </a>
                      {children.length === 0 ? null : (
                        <ul className="nav flex-column nav-sub" aria-label={section.label}>
                          {groupsOf(children).map(({ group, pages }) => {
                            const links = pages.map((child) => (
                              <li className="nav-item" key={child.segment}>
                                <a
                                  className={child === current ? 'nav-link nav-sub-link active' : 'nav-link nav-sub-link'}
                                  href={routeHref([section.segment, child.segment])}
                                  aria-current={child === current ? 'page' : undefined}
                                  title={folded ? (group === undefined ? child.label : `${group}: ${child.label}`) : undefined}
                                >
                                  <i className={`bi ${child.icon}`} aria-hidden="true" />
                                  <span className="nav-label">{child.label}</span>
                                </a>
                              </li>
                            ));
                            if (group === undefined) {
                              return links;
                            }
                            // A group is a list of its own, named by its heading.
                            return (
                              <li className="nav-item" key={`group:${group}`}>
                                <span className="nav-group" aria-hidden="true">
                                  {group}
                                </span>
                                <ul className="nav flex-column" aria-label={group}>
                                  {links}
                                </ul>
                              </li>
                            );
                          })}
                        </ul>
                      )}
                    </li>
                  );
                })}
              </ul>
            </nav>
            <div className="sidebar-session">
              <span className="sidebar-user">
                <i className="bi bi-person-circle" aria-hidden="true" />
                <span className="nav-label">Signed in as {identity.user ?? identity.kind}</span>
              </span>
              <button
                ref={signOutButton}
                type="button"
                className="btn btn-outline-light btn-sm sidebar-button"
                onClick={signOut}
                title="End this session"
              >
                <i className="bi bi-box-arrow-right" aria-hidden="true" />
                <span className="nav-label">Sign out</span>
              </button>
              <button
                type="button"
                className="btn btn-outline-light btn-sm sidebar-button sidebar-fold"
                onClick={fold}
                aria-pressed={folded}
                aria-label="Show icons only"
                title={folded ? 'Show the names of the sections' : 'Fold the navigation to icons'}
              >
                <i className={folded ? 'bi bi-chevron-double-right' : 'bi bi-chevron-double-left'} aria-hidden="true" />
                <span className="nav-label" aria-hidden="true">
                  Fold
                </span>
              </button>
            </div>
          </header>
          <ActivityBar
            leaving={
              leaving
                ? {
                    onLeave: () => {
                      setLeaving(false);
                      uploads.cancelAll();
                      onSignOut();
                    },
                    onStay: () => {
                      setLeaving(false);
                      // The answer was given in the bar, and the question goes
                      // with it: the keyboard returns to where it was asked.
                      signOutButton.current?.focus();
                    },
                  }
                : null
            }
          />
        </div>
        <main className="screen">{children}</main>
      </div>
    </UpdatesNoticeContext.Provider>
  );
}
