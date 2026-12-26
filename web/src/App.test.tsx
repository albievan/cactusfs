import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { App } from './App';
import { describeBuild } from './Layout';
import { api as client, unwrap } from './api/client';
import { CSRF_TOKEN, fakeApi, json, noContent, problem, refusal, SERVER, signedIn } from './test/fakeApi';

function typeInto(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

describe('session', () => {
  it('shows the sign-in screen with the trace mark, the name and the tagline when nobody is signed in', async () => {
    fakeApi({ 'GET /session': () => problem(401, 'Not signed in') });
    render(<App />);

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
    // The logo is read out as one image named CactusFS; its words are not read twice.
    const logo = screen.getByRole('img', { name: 'CactusFS' });
    // The mark is small enough to be inlined: its first trace tells it apart.
    expect(decodeURIComponent(logo.querySelector('img')?.getAttribute('src') ?? '')).toContain('M160 295V145');
    expect(logo.querySelector('img')?.getAttribute('alt')).toBe('');
    expect(logo.textContent).toBe('cactusFSSecure object storage');
    expect(document.querySelector('img[src*="cactusfs-logo-tagline"]')).toBeNull();
  });

  it('says what the store is, links to the documentation it serves, and can show the password', async () => {
    fakeApi({ 'GET /session': () => problem(401, 'Not signed in') });
    render(<App />);

    await screen.findByRole('heading', { name: 'Sign in' });
    expect(screen.getByRole('complementary', { name: 'About CactusFS' }).textContent).toContain('S3-compatible');
    // Nothing leaves the deployment: both links are served by it.
    expect(screen.getByRole('link', { name: 'API documentation' }).getAttribute('href')).toBe('/docs');
    expect(screen.getByRole('link', { name: 'API contract' }).getAttribute('href')).toBe('/api/v1/openapi.yaml');
    // The source, where it is published.
    expect(screen.getByRole('link', { name: 'Source on GitHub' }).getAttribute('href')).toBe('https://github.com/albievan/cactusfs');
    expect(screen.getByRole('link', { name: 'github.com/albievan/cactusfs' }).getAttribute('href')).toBe('https://github.com/albievan/cactusfs');
    // The page is public: the hint for a first start names no password.
    const first = document.querySelector('.signin-first')?.textContent ?? '';
    expect(first).toContain('First start');
    expect(first).not.toMatch(/admin/);

    // The eye inside the field shows the password and hides it again.
    const password = screen.getByLabelText('Password');
    const eye = screen.getByRole('button', { name: 'Show the password' });
    expect(password.getAttribute('type')).toBe('password');
    expect(eye.getAttribute('aria-pressed')).toBe('false');
    fireEvent.click(eye);
    expect(password.getAttribute('type')).toBe('text');
    expect(eye.getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(eye);
    expect(password.getAttribute('type')).toBe('password');
    expect(eye.getAttribute('aria-pressed')).toBe('false');
  });

  it('signs in, keeps the CSRF token for the tab, and shows the console', async () => {
    let signedInNow = false;
    const api = fakeApi({
      'GET /session': () =>
        signedInNow
          ? json(200, { kind: 'user', via: 'session', user: 'alice', server: SERVER })
          : problem(401, 'Not signed in'),
      'POST /session': () => {
        signedInNow = true;
        return json(200, {
          user: 'alice',
          csrf_token: 'fresh-token',
          expires_at: '2026-10-08T12:00:00Z',
          server: SERVER,
        });
      },
      'GET /buckets': () => json(200, []),
    });
    render(<App />);

    await screen.findByRole('heading', { name: 'Sign in' });
    typeInto('User name', 'alice');
    typeInto('Password', 'correct horse battery staple');
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

    expect(await screen.findByText('Signed in as alice')).toBeDefined();
    expect(await screen.findByRole('heading', { name: 'Buckets' })).toBeDefined();
    // The sidebar's logo is the one of the sign-in screen: the trace mark, the name and the tagline.
    const sidebarLogo = screen.getByRole('img', { name: 'CactusFS' });
    expect(decodeURIComponent(sidebarLogo.querySelector('img')?.getAttribute('src') ?? '')).toContain('M160 295V145');
    expect(sidebarLogo.textContent).toBe('cactusFSSecure object storage');

    const [signIn] = api.callsTo('POST', '/session');
    expect(JSON.parse(signIn?.body ?? '')).toEqual({
      username: 'alice',
      password: 'correct horse battery staple',
    });
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBe('fresh-token');
  });

  it('shows why signing in was refused', async () => {
    fakeApi({
      'GET /session': () => problem(401, 'Not signed in'),
      'POST /session': () =>
        problem(401, 'Sign-in failed', 'The user name or the password is wrong.', 'req-123'),
    });
    render(<App />);

    await screen.findByRole('heading', { name: 'Sign in' });
    typeInto('User name', 'alice');
    typeInto('Password', 'wrong');
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Sign-in failed');
    expect(alert.textContent).toContain('The user name or the password is wrong.');
    expect(alert.textContent).toContain('req-123');
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBeNull();
  });

  it('goes back to the sign-in screen when any request is answered 401', async () => {
    signedIn({ 'GET /buckets': () => problem(401, 'The session has expired') });
    render(<App />);

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBeNull();
  });

  it('asks to sign in again when the session has no CSRF token in this tab', async () => {
    fakeApi({ 'GET /session': () => json(200, { kind: 'user', via: 'session', user: 'alice', server: SERVER }) });
    render(<App />);

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
  });

  it('has the sections down the left as links with icons, and folds them to icons alone', async () => {
    signedIn({ 'GET /buckets': () => json(200, []) });
    render(<App />);

    const sections = within(await screen.findByRole('navigation', { name: 'Sections' }));
    const links = sections.getAllByRole('link');
    expect(links.map((link) => link.textContent.trim())).toEqual([
      'Buckets',
      'Email shares',
      'Users',
      'Groups',
      'Roles',
      'Policies',
      'Who may do this?',
      'Settings',
      'Email',
      'Sub-buckets',
      'Uploads',
      'Sharing',
      'Notification',
      'CactusFS Nodes',
      'Activities',
      'Backups',
      'Throttling',
      'Cluster',
      'Updates',
      'Tags',
      'Audit log',
    ]);
    for (const link of links) {
      expect(link.querySelector('i.bi')?.getAttribute('aria-hidden')).toBe('true');
    }
    expect(sections.getByRole('link', { name: 'Buckets' }).getAttribute('aria-current')).toBe('page');
    // The targets are under Settings, as Notification (Albie, 2026-12-24).
    expect(sections.queryByRole('link', { name: 'Targets' })).toBeNull();
    const targets = sections.getByRole('link', { name: 'Notification' });
    expect(targets.getAttribute('href')).toBe('#/settings/notification');
    expect(targets.querySelector('i.bi')?.className).toContain('bi-broadcast');
    // Cluster, Updates and Tags are under Settings, Platform (Albie, 2026-12-24).
    for (const [name, segment] of [
      ['Cluster', 'cluster'],
      ['Updates', 'updates'],
      ['Tags', 'tags'],
    ]) {
      expect(sections.getByRole('link', { name }).getAttribute('href')).toBe(`#/settings/${segment}`);
    }

    // Folded, the names are still there for whoever has the page read, the
    // mark stands in for the logo, and the choice is remembered.
    const fold = screen.getByRole('button', { name: 'Show icons only' });
    expect(fold.getAttribute('aria-pressed')).toBe('false');
    fireEvent.click(fold);
    expect(fold.getAttribute('aria-pressed')).toBe('true');
    expect(sections.getByRole('link', { name: 'Users' }).getAttribute('title')).toBe('Users');
    // A place under a section says, folded, the group it is in.
    expect(sections.getByRole('link', { name: 'CactusFS Nodes' }).getAttribute('title')).toBe('Platform: CactusFS Nodes');
    // Folded, the logo is the trace mark alone.
    expect(decodeURIComponent(screen.getByAltText('CactusFS').getAttribute('src') ?? '')).toContain('M160 295V145');
    expect(window.localStorage.getItem('cactusfs.nav.folded')).toBe('1');

    fireEvent.click(fold);
    expect(fold.getAttribute('aria-pressed')).toBe('false');
    expect(window.localStorage.getItem('cactusfs.nav.folded')).toBe('0');
  });

  it('says the version and the build under the logo, and the commit in the hint', async () => {
    signedIn({ 'GET /buckets': () => json(200, []) });
    render(<App />);

    const line = await screen.findByText('v0.7.0 \u00b7 build 412');
    expect(line.getAttribute('title')).toBe('Version 0.7.0, build 412, commit 3300281abcde');
    expect(line.className).toBe('sidebar-version');
    // Right after the logo, inside the navigation's head.
    const logo = screen.getByRole('img', { name: 'CactusFS' });
    expect(logo.closest('.sidebar-head')).toBe(line.parentElement);
    expect(logo.closest('a')?.nextElementSibling).toBe(line);
  });

  it('calls a build without a number a local build', async () => {
    signedIn({
      'GET /session': () =>
        json(200, { kind: 'user', via: 'session', user: 'alice', server: { version: '0.7.0', build: '0' } }),
      'GET /buckets': () => json(200, []),
    });
    render(<App />);

    const line = await screen.findByText('v0.7.0 \u00b7 local build');
    expect(line.getAttribute('title')).toBe('Version 0.7.0, local build');
  });

  it('describes a build as the API reported it', () => {
    expect(describeBuild({ version: '0.7.0', build: '412', commit: '3300281abcde-dirty' })).toEqual({
      line: 'v0.7.0 \u00b7 build 412',
      hint: 'Version 0.7.0, build 412, commit 3300281abcde-dirty',
    });
    expect(describeBuild({ version: '1.0.0', build: '0', commit: 'abcdef123456' })).toEqual({
      line: 'v1.0.0 \u00b7 local build',
      hint: 'Version 1.0.0, local build, commit abcdef123456',
    });
    expect(describeBuild({ version: '1.0.0', build: '7' })).toEqual({
      line: 'v1.0.0 \u00b7 build 7',
      hint: 'Version 1.0.0, build 7',
    });
  });

  it('shows no version line when a node that does not say its build answers', async () => {
    signedIn({
      'GET /session': () => json(200, { kind: 'user', via: 'session', user: 'alice' }),
      'GET /buckets': () => json(200, []),
    });
    render(<App />);

    expect(await screen.findByText('Signed in as alice')).toBeDefined();
    expect(document.querySelector('.sidebar-version')).toBeNull();
  });

  it('does not say the version, nor the latest release, before anybody has signed in (PLAN BD.1)', async () => {
    const api = fakeApi({ 'GET /session': () => problem(401, 'Not signed in') });
    render(<App />);

    await screen.findByRole('heading', { name: 'Sign in' });
    expect(document.querySelector('.sidebar-version')).toBeNull();
    expect(document.querySelector('.sidebar-latest')).toBeNull();
    expect(document.body.textContent).not.toMatch(/v\d+\.\d+\.\d+|local build|build \d|Latest|Up to date|Not checked/);
    // Nothing of releases is asked for before sign-in.
    expect(api.callsTo('GET', '/updates')).toHaveLength(0);
  });

  it('signs out with the CSRF token and forgets it', async () => {
    const api = signedIn({
      'GET /buckets': () => json(200, []),
      'DELETE /session': () => noContent(),
    });
    render(<App />);

    fireEvent.click(await screen.findByRole('button', { name: 'Sign out' }));

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
    const [signOut] = api.callsTo('DELETE', '/session');
    expect(signOut?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBeNull();
  });

  it('says so when the API cannot be reached, and tries again on request', async () => {
    const api = fakeApi({ 'GET /session': () => problem(503, 'No metadata leader', 'Try again shortly.') });
    render(<App />);

    expect((await screen.findByRole('alert')).textContent).toContain('No metadata leader');

    api.on({ 'GET /session': () => problem(401, 'Not signed in') });
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
  });
});

describe('the session of the browser, which every tab shares', () => {
  // The cookie is the browser's, the CSRF token a tab's: another tab that
  // signs in replaces the session under this one. GET /session says which
  // session there is now, and its token.
  function identity(user: string, csrfToken?: string) {
    return { kind: 'user', via: 'session', user, server: SERVER, ...(csrfToken === undefined ? {} : { csrf_token: csrfToken }) };
  }

  function csrfRefused(): Response {
    return refusal(403, 'CSRFTokenInvalid', "The CSRF token is not the session's");
  }

  it("takes the session's CSRF token from GET /session, over the one the tab kept", async () => {
    window.sessionStorage.setItem('cactusfs.csrf', 'of-a-session-before');
    const fake = fakeApi({
      'GET /session': () => json(200, identity('alice', 'of-the-session-now')),
      'GET /buckets': () => json(200, []),
      'DELETE /session': () => noContent(),
    });
    render(<App />);

    expect(await screen.findByText('Signed in as alice')).toBeDefined();
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBe('of-the-session-now');
    fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
    await screen.findByRole('heading', { name: 'Sign in' });
    expect(fake.callsTo('DELETE', '/session')[0]?.headers.get('X-CSRF-Token')).toBe('of-the-session-now');
  });

  it('is signed in to in a new tab, which has no token of its own, when GET /session gives one', async () => {
    fakeApi({ 'GET /session': () => json(200, identity('alice', 'of-the-session')), 'GET /buckets': () => json(200, []) });
    render(<App />);

    expect(await screen.findByText('Signed in as alice')).toBeDefined();
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBe('of-the-session');
  });

  it('asks who this is when its token is refused, and shows the session there is now', async () => {
    let user = 'alice';
    let token = 'of-alices-session';
    const fake = fakeApi({
      'GET /session': () => json(200, identity(user, token)),
      'GET /buckets': () => json(200, []),
      'POST /buckets': (call) =>
        call.headers.get('X-CSRF-Token') === token ? json(201, { name: 'photos', created_at: '2026-10-01T00:00:00Z' }) : csrfRefused(),
    });
    render(<App />);
    expect(await screen.findByText('Signed in as alice')).toBeDefined();

    // Another tab of the browser signs in, as bob.
    user = 'bob';
    token = 'of-bobs-session';
    const refused = await unwrap(client.POST('/buckets', { body: { name: 'photos' } })).catch((error: unknown) => error);

    // The change is refused - and not taken for the end of the session.
    expect(refused).toMatchObject({ problem: { status: 403, code: 'CSRFTokenInvalid' } });
    expect(await screen.findByText('Signed in as bob')).toBeDefined();
    expect(screen.queryByText('Signed in as alice')).toBeNull();
    expect(screen.queryByRole('heading', { name: 'Sign in' })).toBeNull();
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBe('of-bobs-session');
    expect(fake.callsTo('GET', '/session')).toHaveLength(2);
    // The refused change is not sent again by itself; made again, it goes
    // with the token of the session there is now.
    expect(fake.callsTo('POST', '/buckets')).toHaveLength(1);
    await unwrap(client.POST('/buckets', { body: { name: 'photos' } }));
    expect(fake.callsTo('POST', '/buckets')[1]?.headers.get('X-CSRF-Token')).toBe('of-bobs-session');
  });

  it('asks to sign in again when its token is refused and GET /session gives none', async () => {
    // An API of an earlier release: it gives the token at sign-in only.
    signedIn({ 'GET /buckets': () => json(200, []), 'POST /buckets': () => csrfRefused() });
    render(<App />);
    expect(await screen.findByText('Signed in as alice')).toBeDefined();

    await unwrap(client.POST('/buckets', { body: { name: 'photos' } })).catch(() => undefined);

    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBeNull();
  });

  it('asks who this is when the tab is shown again', async () => {
    let user = 'alice';
    const fake = fakeApi({
      'GET /session': () => json(200, identity(user, `of-${user}s-session`)),
      'GET /buckets': () => json(200, []),
    });
    render(<App />);
    expect(await screen.findByText('Signed in as alice')).toBeDefined();
    expect(fake.callsTo('GET', '/session')).toHaveLength(1);

    user = 'bob';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'visible' });
    try {
      // The tab listens from an effect that runs after the screen shows
      // "alice", and on a loaded machine that can be after the first look
      // for it: the tab is shown again until it has asked, and no more
      // (a second ask while one is out is not made).
      await waitFor(() => {
        if (fake.callsTo('GET', '/session').length < 2) {
          document.dispatchEvent(new Event('visibilitychange'));
        }
        expect(fake.callsTo('GET', '/session')).toHaveLength(2);
      });
      expect(await screen.findByText('Signed in as bob')).toBeDefined();
    } finally {
      Reflect.deleteProperty(document, 'visibilityState');
    }
    expect(fake.callsTo('GET', '/session')).toHaveLength(2);
    expect(window.sessionStorage.getItem('cactusfs.csrf')).toBe('of-bobs-session');
  });
});

describe('navigation', () => {
  it('marks the section of the current screen and follows the address', async () => {
    signedIn({
      'GET /buckets': () => json(200, []),
      'GET /groups': () => json(200, [{ name: 'ops', roles: ['read-only'], created_at: '2026-10-01T00:00:00Z' }]),
    });
    render(<App />);

    const buckets = await screen.findByRole('link', { name: 'Buckets' });
    expect(buckets.getAttribute('aria-current')).toBe('page');

    window.location.hash = '#/groups';

    expect(await screen.findByRole('heading', { name: 'Groups' })).toBeDefined();
    expect(await screen.findByText('ops')).toBeDefined();
    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Groups' }).getAttribute('aria-current')).toBe('page');
    });
  });

  it('has a search field in the navigation that goes to the search screen with what was typed', async () => {
    const api = signedIn({
      'GET /buckets': () => json(200, []),
      'GET /search': () => json(200, { results: [], match: 'substring', examined: 0, complete: true }),
    });
    render(<App />);

    const search = within(await screen.findByRole('search', { name: 'Search' }));
    const field = search.getByLabelText('Search buckets and objects');
    const button = search.getByRole('button', { name: 'Search' });
    expect(button.getAttribute('title')).toContain('rx:');
    expect(button.querySelector('i.bi')?.getAttribute('aria-hidden')).toBe('true');

    // Nothing typed, nothing asked.
    fireEvent.click(button);
    fireEvent.change(field, { target: { value: '   ' } });
    fireEvent.click(button);
    expect(window.location.hash).toBe('');

    fireEvent.change(field, { target: { value: ' rx:^2026/a&b #1$ ' } });
    fireEvent.click(button);

    // What was typed is in the address, encoded, and reaches the API as typed.
    await waitFor(() => {
      expect(window.location.hash).toBe('#/search?q=rx%3A%5E2026%2Fa%26b%20%231%24');
    });
    expect(await screen.findByRole('heading', { name: 'Search' })).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/search')).toHaveLength(1);
    });
    const [asked] = api.callsTo('GET', '/search');
    expect(asked?.query.get('q')).toBe('rx:^2026/a&b #1$');
    expect(asked?.query.has('continuation')).toBe(false);
    expect(await screen.findByText(/Nothing found\./)).toBeDefined();
    // No section is the current one on the search screen.
    expect(screen.queryByRole('link', { current: 'page' })).toBeNull();
  });

  it('shows in the field of the navigation the search that is on screen, wherever it was asked for', async () => {
    const api = signedIn({
      'GET /buckets': () => json(200, []),
      'GET /search': () => json(200, { results: [], match: 'substring', examined: 0, complete: true }),
    });
    // An address typed by hand: the plus is a plus.
    window.location.hash = '#/search?q=rx:^a+b$';
    render(<App />);

    const field = within(await screen.findByRole('search', { name: 'Search' })).getByLabelText(
      'Search buckets and objects',
    ) as HTMLInputElement;
    expect(field.value).toBe('rx:^a+b$');
    await waitFor(() => {
      expect(api.callsTo('GET', '/search').map((call) => call.query.get('q'))).toEqual(['rx:^a+b$']);
    });

    // The form of the search screen asks for something else: the field of the navigation follows.
    const form = within(screen.getByRole('search', { name: 'Search buckets and objects' }));
    fireEvent.change(form.getByLabelText('Search for'), { target: { value: 'second one' } });
    fireEvent.click(form.getByRole('button', { name: 'Search' }));
    await waitFor(() => {
      expect(window.location.hash).toBe('#/search?q=second%20one');
    });
    await waitFor(() => {
      expect(field.value).toBe('second one');
    });

    // So does it when the address changes under it, as with the back button.
    window.location.hash = '#/search?q=third';
    await waitFor(() => {
      expect(field.value).toBe('third');
    });

    // Elsewhere the field keeps what it holds, typed or not.
    fireEvent.change(field, { target: { value: 'typed and not sent' } });
    window.location.hash = '#/buckets';
    expect(await screen.findByRole('heading', { name: 'Buckets' })).toBeDefined();
    expect(field.value).toBe('typed and not sent');
  });

  it('shows a magnifier when the navigation is folded, which unfolds it and puts the cursor in the field', async () => {
    signedIn({ 'GET /buckets': () => json(200, []) });
    render(<App />);

    const fold = await screen.findByRole('button', { name: 'Show icons only' });
    fireEvent.click(fold);
    expect(fold.getAttribute('aria-pressed')).toBe('true');

    const magnifier = screen.getByRole('button', { name: 'Show the search field' });
    expect(magnifier.getAttribute('title')).toBe('Search buckets and objects');
    fireEvent.click(magnifier);

    expect(fold.getAttribute('aria-pressed')).toBe('false');
    expect(window.localStorage.getItem('cactusfs.nav.folded')).toBe('0');
    await waitFor(() => {
      expect(document.activeElement).toBe(screen.getByLabelText('Search buckets and objects'));
    });
  });

  it('has the settings among the sections and shows their screen', async () => {
    const api = signedIn({
      'GET /buckets': () => json(200, []),
      'GET /settings': () =>
        json(200, {
          answered_by: 'node-1',
          cluster: { deployment_id: 'dep-1', metadata_level: 4, nodes: 0, voters: 0, erasure_sets: [] },
          nodes: [],
          mismatches: [],
        }),
    });
    render(<App />);

    const sections = within(await screen.findByRole('navigation', { name: 'Sections' }));
    const link = sections.getByRole('link', { name: 'Settings' });
    expect(link.getAttribute('href')).toBe('#/settings');
    expect(link.querySelector('i.bi-gear')?.getAttribute('aria-hidden')).toBe('true');

    // Under Settings: Email, then - under the heading Platform - the nodes and the activities.
    const pages = within(sections.getByRole('list', { name: 'Settings' }));
    expect(pages.getByRole('link', { name: 'Email' }).getAttribute('href')).toBe('#/settings/email');
    const platform = within(pages.getByRole('list', { name: 'Platform' }));
    const nodes = platform.getByRole('link', { name: 'CactusFS Nodes' });
    expect(nodes.getAttribute('href')).toBe('#/settings/nodes');
    // And Activities, beside the nodes (PLAN Goal AG).
    const activities = platform.getByRole('link', { name: 'Activities' });
    expect(activities.getAttribute('href')).toBe('#/settings/activities');
    expect(activities.querySelector('i.bi-activity')).not.toBeNull();
    // And Backups, after Activities (ADR-0058, PLAN BQ.23).
    const backups = platform.getByRole('link', { name: 'Backups' });
    expect(backups.getAttribute('href')).toBe('#/settings/backups');
    expect(backups.querySelector('i.bi-archive')).not.toBeNull();
    window.location.hash = '#/settings/backups';
    expect(await screen.findByRole('heading', { name: 'Backups', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/backups')).toHaveLength(1);
    });
    // And Throttling, after Backups (ADR-0059, PLAN BR.15).
    const throttling = platform.getByRole('link', { name: 'Throttling' });
    expect(throttling.getAttribute('href')).toBe('#/settings/throttling');
    expect(throttling.querySelector('i.bi-speedometer2')).not.toBeNull();
    window.location.hash = '#/settings/throttling';
    expect(await screen.findByRole('heading', { name: 'Throttling', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/throttling')).toHaveLength(1);
    });
    // How deep sub-buckets nest, beside Email (ADR-0039).
    const subBuckets = pages.getByRole('link', { name: 'Sub-buckets' });
    expect(subBuckets.getAttribute('href')).toBe('#/settings/sub-buckets');
    expect(subBuckets.querySelector('i.bi-diagram-3')).not.toBeNull();
    window.location.hash = '#/settings/sub-buckets';
    expect(await screen.findByRole('heading', { name: 'Sub-buckets', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/sub-buckets')).toHaveLength(1);
    });
    // How large an upload may be, beside Sub-buckets (ADR-0046).
    const uploads = pages.getByRole('link', { name: 'Uploads' });
    expect(uploads.getAttribute('href')).toBe('#/settings/uploads');
    expect(uploads.querySelector('i.bi-cloud-arrow-up')).not.toBeNull();
    window.location.hash = '#/settings/uploads';
    expect(await screen.findByRole('heading', { name: 'Uploads', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/uploads')).toHaveLength(1);
    });

    // Settings itself leads to Email.
    window.location.hash = '#/settings';
    expect(await screen.findByRole('heading', { name: 'Email', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(pages.getByRole('link', { name: 'Email' }).getAttribute('aria-current')).toBe('page');
    });
    expect(sections.getByRole('link', { name: 'Settings' }).getAttribute('aria-current')).toBe('true');
    expect(api.callsTo('GET', '/settings')).toHaveLength(0);

    window.location.hash = '#/settings/nodes';
    expect(await screen.findByRole('heading', { name: 'CactusFS Nodes', level: 1 })).toBeDefined();
    expect(await screen.findByText('dep-1')).toBeDefined();
    expect(api.callsTo('GET', '/settings')).toHaveLength(1);
    await waitFor(() => {
      expect(pages.getByRole('link', { name: 'CactusFS Nodes' }).getAttribute('aria-current')).toBe('page');
    });
    expect(pages.getByRole('link', { name: 'Email' }).getAttribute('aria-current')).toBeNull();
    // On a phone the places are tabs on the pages.
    const tabs = within(screen.getByRole('navigation', { name: 'Settings pages' }));
    expect(tabs.getByRole('link', { name: 'CactusFS Nodes' }).getAttribute('aria-current')).toBe('page');
    expect(tabs.getByRole('link', { name: 'Email' }).getAttribute('href')).toBe('#/settings/email');

    // A place under Settings that does not exist: nothing is the page.
    window.location.hash = '#/settings/nowhere';
    expect(await screen.findByRole('heading', { name: 'Not found', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(sections.getByRole('link', { name: 'Settings' }).getAttribute('aria-current')).toBe('true');
    });
    expect(pages.getByRole('link', { name: 'Email' }).getAttribute('aria-current')).toBeNull();
    expect(pages.getByRole('link', { name: 'CactusFS Nodes' }).getAttribute('aria-current')).toBeNull();
  });

  it('says so when the address names no screen', async () => {
    signedIn();
    window.location.hash = '#/nowhere';
    render(<App />);

    expect(await screen.findByRole('heading', { name: 'Not found' })).toBeDefined();
  });
});
