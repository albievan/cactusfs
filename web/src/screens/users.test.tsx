import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { fakeApi, json, refusal, type Handler } from '../test/fakeApi';
import { Screens } from './Screens';
import { NEW_USER_HREF, NO_SIGN_IN_RECORDED, UsersScreen } from './UsersScreen';

const CREATED = '2026-10-01T00:00:00Z';
const MIB = 1024 ** 2;
const TIB = 1024 ** 4;

function user(overrides: object = {}) {
  return {
    name: 'bob',
    groups: ['ops'],
    roles: ['read-only'],
    disabled: false,
    has_password: true,
    created_at: CREATED,
    ...overrides,
  };
}

/** Goes to a place in the console, as a click on a link there does. */
function goTo(hash: string) {
  act(() => {
    window.location.hash = hash;
  });
}

/** The row of a user in the list. */
function rowOf(name: string) {
  return within(screen.getByRole('link', { name }).closest('tr') as HTMLElement);
}

/** The cell of a column of a row, by its label. */
function cellOf(name: string, column: string): HTMLElement {
  return screen.getByRole('link', { name }).closest('tr')?.querySelector(`td[data-label="${column}"]`) as HTMLElement;
}

describe('Users as a list (PLAN AP.7)', () => {
  it('shows only the list and an Add user button that opens the new-user page, under the tabs Users and API keys', async () => {
    fakeApi({ 'GET /users': () => json(200, [user()]) });
    render(<UsersScreen />);
    await screen.findByRole('link', { name: 'bob' });

    expect(screen.getByRole('heading', { name: 'Users', level: 1 })).toBeDefined();
    expect(screen.getByRole('heading', { name: 'All users' })).toBeDefined();
    // The form is not on the list.
    expect(screen.queryByLabelText('User name')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create user' })).toBeNull();
    expect(screen.getByRole('link', { name: 'Add user' }).getAttribute('href')).toBe(NEW_USER_HREF);

    const tabs = within(screen.getByRole('navigation', { name: 'Users pages' }));
    const users = tabs.getByRole('link', { name: 'Users' });
    expect(users.getAttribute('href')).toBe('#/users');
    expect(users.getAttribute('aria-current')).toBe('page');
    const keys = tabs.getByRole('link', { name: 'API keys' });
    expect(keys.getAttribute('href')).toBe('#/users?tab=keys');
    expect(keys.getAttribute('aria-current')).toBeNull();
  });

  it('has the columns of a user, with Max upload and Last sign-in', async () => {
    fakeApi({ 'GET /users': () => json(200, [user()]) });
    render(<UsersScreen />);
    await screen.findByRole('link', { name: 'bob' });

    expect(screen.getAllByRole('columnheader').map((header) => header.textContent)).toEqual([
      'Actions',
      'Name',
      'Roles',
      'Groups',
      'Status',
      'Console password',
      'Email',
      'Max upload',
      'Last sign-in',
      'Created',
    ]);
  });

  it("shows a user's own limit, or the deployment's default with its figure", async () => {
    fakeApi({
      'GET /users': () => json(200, [user(), user({ name: 'eve', max_upload_bytes: 512 * MIB })]),
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: 5 * TIB }),
    });
    render(<UsersScreen />);
    await screen.findByRole('link', { name: 'bob' });

    await waitFor(() => {
      expect(cellOf('bob', 'Max upload').textContent).toBe('Default (5 TiB)');
    });
    expect(cellOf('eve', 'Max upload').textContent).toBe('512 MiB');
  });

  it('says only "Default" for those without a limit when the default may not be read (403)', async () => {
    const api = fakeApi({
      'GET /users': () => json(200, [user(), user({ name: 'eve', max_upload_bytes: 8 * MIB })]),
      'GET /settings/uploads': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    render(<UsersScreen />);
    await screen.findByRole('link', { name: 'bob' });
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/uploads')).toHaveLength(1);
    });

    expect(cellOf('bob', 'Max upload').textContent).toBe('Default');
    expect(cellOf('eve', 'Max upload').textContent).toBe('8 MiB');
    // Not an error of the list: no alert.
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('shows the last sign-in in local time with UTC in its title, and "-" when none is recorded', async () => {
    const at = '2026-12-18T09:30:05Z';
    fakeApi({ 'GET /users': () => json(200, [user({ last_sign_in_at: at }), user({ name: 'eve' })]) });
    render(<UsersScreen />);
    await screen.findByRole('link', { name: 'bob' });

    const signedIn = cellOf('bob', 'Last sign-in').querySelector('time') as HTMLTimeElement;
    expect(signedIn.dateTime).toBe(at);
    expect(signedIn.textContent).toBe(new Date(at).toLocaleString());
    expect(signedIn.title).toBe('2026-12-18 09:30:05 UTC');

    const none = within(cellOf('eve', 'Last sign-in')).getByText('-');
    expect(none.getAttribute('title')).toBe(NO_SIGN_IN_RECORDED);
    expect(NO_SIGN_IN_RECORDED).toBe('Not recorded (recorded from 0.12.0)');
  });
});

describe('the new-user page (PLAN AP.7)', () => {
  /** A deployment with no users until bob is made. */
  function deployment(): Record<string, Handler> {
    let made = false;
    return {
      'GET /users': () => json(200, made ? [user({ name: 'alice' }), user()] : [user({ name: 'alice' })]),
      'POST /users': () => {
        made = true;
        return json(201, user());
      },
    };
  }

  it('opens from Add user, makes the user, and returns to the list, which says so and marks the row', async () => {
    const api = fakeApi(deployment());
    window.location.hash = '#/users';
    render(<Screens />);
    await screen.findByRole('link', { name: 'alice' });

    goTo(screen.getByRole('link', { name: 'Add user' }).getAttribute('href') ?? '');
    expect(await screen.findByRole('heading', { name: 'Create a user', level: 1 })).toBeDefined();
    // The same form as on the list before: Account, Access, Sign-in, Limits.
    for (const name of ['Account', 'Access', 'Sign-in', 'Limits']) {
      expect(screen.getByRole('region', { name })).toBeDefined();
    }
    expect(screen.queryByRole('heading', { name: 'All users' })).toBeNull();

    fireEvent.change(screen.getByLabelText('User name'), { target: { value: 'bob' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));

    await screen.findByRole('link', { name: 'bob' });
    expect(window.location.hash).toBe('#/users?created=bob');
    expect(api.callsTo('POST', '/users')).toHaveLength(1);
    expect(screen.getByText('Created user', { exact: false }).textContent).toBe('Created user bob.');
    const row = screen.getByRole('link', { name: 'bob' }).closest('tr') as HTMLElement;
    expect(row.getAttribute('aria-current')).toBe('true');
    expect(within(row).getByText('New')).toBeDefined();
    const other = screen.getByRole('link', { name: 'alice' }).closest('tr') as HTMLElement;
    expect(other.getAttribute('aria-current')).toBeNull();

    // Dismissed, the list is as it always is.
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
    await waitFor(() => {
      expect(screen.queryByText('Created user', { exact: false })).toBeNull();
    });
    expect(window.location.hash).toBe('#/users');
    expect(rowOf('bob').queryByText('New')).toBeNull();
  });

  it('goes back to the list on Cancel without making anyone', async () => {
    const api = fakeApi(deployment());
    window.location.hash = NEW_USER_HREF;
    render(<Screens />);
    await screen.findByRole('heading', { name: 'Create a user', level: 1 });
    fireEvent.change(screen.getByLabelText('User name'), { target: { value: 'bob' } });

    const cancel = screen.getByRole('link', { name: 'Cancel' });
    expect(cancel.getAttribute('href')).toBe('#/users');
    goTo(cancel.getAttribute('href') ?? '');
    await screen.findByRole('link', { name: 'alice' });
    expect(api.callsTo('POST', '/users')).toHaveLength(0);
    expect(screen.queryByText('Created user', { exact: false })).toBeNull();
  });

  it('shadows no user: a user named "new" keeps their own page', async () => {
    const api = fakeApi({
      'GET /users/new': () => json(200, user({ name: 'new' })),
      'GET /users/new/keys': () => json(200, []),
    });
    window.location.hash = '#/users/new';
    render(<Screens />);
    expect(await screen.findByRole('heading', { name: 'User new', level: 1 })).toBeDefined();
    expect(api.callsTo('POST', '/users')).toHaveLength(0);
  });
});
