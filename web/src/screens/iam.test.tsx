import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { fakeApi, json, noContent, problem, refusal } from '../test/fakeApi';
import { formatPolicyDocument } from '../ui/format';
import { SIZE_RULE } from '../ui/size';
import { LIMIT_BELOW_LEVEL_13, PER_DAY_RULE, SHARE_LIMIT_BELOW_LEVEL_17 } from '../ui/userHelp';
import { ApiKeys } from './ApiKeys';
import { GroupsScreen } from './GroupsScreen';
import { NewUserScreen } from './NewUserScreen';
import { PoliciesScreen } from './PoliciesScreen';
import { RoleScreen } from './RoleScreen';
import { RolesScreen } from './RolesScreen';
import { UserScreen } from './UserScreen';
import { UsersScreen } from './UsersScreen';

const CREATED = '2026-10-01T00:00:00Z';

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

/** Shows the page that makes a user (PLAN AP.7, `#/users?new`), its form once it is there. */
async function renderNewUser() {
  render(<NewUserScreen />);
  await screen.findByRole('heading', { name: 'Create a user', level: 1 });
}

function typeInto(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

/** The roles, groups and policies the pickers choose from. */
const ROLE_LIST = ['read-only', 'read-write', 'auditor'].map((name) => ({ name, policies: [name], built_in: true, created_at: CREATED }));
const GROUP_LIST = [{ name: 'ops', roles: ['read-only'], created_at: CREATED }];

/** Ticks or unticks a name in a picker (PLAN Goal V). */
function pick(picker: string, name: string) {
  const group = screen.getByRole('group', { name: picker });
  fireEvent.click(within(group).getByRole('checkbox', { name: new RegExp(`^${name}( built-in)?$`) }));
}

function body(call: { body: string } | undefined): unknown {
  return JSON.parse(call?.body ?? 'null');
}

/** A policy typed with a key given twice: JavaScript keeps the last value, the API refuses the document. */
const TWICE = '{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Effect":"Allow","Action":"s3:*","Resource":"*"}]}';

/** What the API answers a document that names a key twice. */
function refusedTwice(): Response {
  return problem(400, 'Invalid policy', 'statement 1: the field "Effect" is given twice');
}

describe('users', () => {
  it('lists the users and what the API says about them', async () => {
    fakeApi({ 'GET /users': () => json(200, [user(), user({ name: 'eve', disabled: true, has_password: false })]) });
    render(<UsersScreen />);

    const bob = await screen.findByRole('link', { name: 'bob' });
    expect(bob.getAttribute('href')).toBe('#/users/bob');
    const row = within(screen.getByRole('link', { name: 'eve' }).closest('tr') as HTMLElement);
    expect(row.getByText('Disabled')).toBeDefined();
    expect(row.getByText('Not set')).toBeDefined();
  });

  it('puts enable, revoke and delete as compact buttons in the first column of every row (PLAN Goal Y)', async () => {
    const api = fakeApi({
      'GET /users': () => json(200, [user(), user({ name: 'eve', disabled: true })]),
      // Another administrator took bob's group away since the list was loaded.
      'GET /users/bob': () => json(200, user({ groups: [] })),
      'GET /users/eve': () => json(200, user({ name: 'eve', disabled: true })),
      'PUT /users/bob': () => json(200, user({ disabled: true })),
      'PUT /users/eve': () => json(200, user({ name: 'eve', disabled: false })),
      'POST /users/bob/revoke': () => json(200, { sessions_ended: true, keys_revoked: ['AK1', 'AK2'], keys_left: [] }),
      'DELETE /users/eve': () => noContent(),
    });
    render(<UsersScreen />);
    await screen.findByRole('link', { name: 'bob' });

    // The first column of the table and of every row.
    expect(screen.getAllByRole('columnheader')[0]?.textContent).toBe('Actions');
    const bobRow = screen.getByRole('link', { name: 'bob' }).closest('tr') as HTMLElement;
    const firstCell = within(bobRow.querySelector('td') as HTMLElement);
    expect(firstCell.getByRole('button', { name: 'Disable bob' })).toBeDefined();
    expect(firstCell.getByRole('button', { name: 'Revoke bob' })).toBeDefined();
    expect(firstCell.getByRole('button', { name: 'Delete bob' })).toBeDefined();

    // Disable: the user as they are now - not as the list showed them - with
    // the status turned over: the group taken away is not written back.
    fireEvent.click(screen.getByRole('button', { name: 'Disable bob' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/users/bob')).toHaveLength(1);
    });
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({ roles: ['read-only'], groups: [], disabled: true });
    fireEvent.click(await screen.findByRole('button', { name: 'Enable eve' }));
    await waitFor(() => {
      expect(body(api.callsTo('PUT', '/users/eve')[0])).toEqual({ roles: ['read-only'], groups: ['ops'], disabled: false });
    });

    // Revoke asks first, then says what the node did.
    fireEvent.click(screen.getByRole('button', { name: 'Revoke bob' }));
    expect(api.callsTo('POST', '/users/bob/revoke')).toHaveLength(0);
    const ask = screen.getByRole('group', { name: 'Revoke bob: end every session and delete every API key?' });
    fireEvent.click(within(ask).getByRole('button', { name: 'Yes' }));
    expect(await screen.findByText('Revoked: every session ended, 2 API keys deleted.')).toBeDefined();
    expect(api.callsTo('POST', '/users/bob/revoke')[0]?.headers.get('Content-Type')).toBe('application/json');

    // Delete asks first; No leaves it.
    fireEvent.click(screen.getByRole('button', { name: 'Delete eve' }));
    fireEvent.click(within(screen.getByRole('group', { name: 'Delete user eve?' })).getByRole('button', { name: 'No' }));
    expect(api.callsTo('DELETE', '/users/eve')).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Delete eve' }));
    fireEvent.click(within(screen.getByRole('group', { name: 'Delete user eve?' })).getByRole('button', { name: 'Yes' }));
    await waitFor(() => {
      expect(api.callsTo('DELETE', '/users/eve')).toHaveLength(1);
    });
  });

  it("says, with a revocation or a disabling that was made, that the user's name transformations are not off yet", async () => {
    fakeApi({
      'GET /users': () => json(200, [user()]),
      'GET /users/bob': () => json(200, user()),
      'PUT /users/bob': () => refusal(503, 'OwnedNotStopped', 'Name transformations not stopped'),
      'POST /users/bob/revoke': () =>
        json(200, { sessions_ended: true, keys_revoked: ['AK1'], keys_left: [], transformations_not_stopped: true }),
    });
    render(<UsersScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke bob' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes' }));
    expect(
      await screen.findByText(
        'Revoked: every session ended, 1 API key deleted. But their name transformations could not be turned off yet - they will be retried; revoke again if this stays.',
      ),
    ).toBeDefined();

    fireEvent.click(screen.getByRole('button', { name: 'Disable bob' }));
    expect(
      await screen.findByText(
        'Disabled bob; their sessions are ended. Their name transformations could not be turned off yet - they will be retried; save again if this stays.',
      ),
    ).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says on the row why an action was refused', async () => {
    fakeApi({
      'GET /users': () => json(200, [user()]),
      'POST /users/bob/revoke': () => problem(403, 'Access denied', 'admin:DeleteAPIKey is not allowed.'),
    });
    render(<UsersScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke bob' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes' }));
    const row = within(screen.getByRole('link', { name: 'bob' }).closest('tr') as HTMLElement);
    expect((await row.findByRole('alert')).textContent).toContain('admin:DeleteAPIKey is not allowed.');
  });

  it('creates a user with roles, groups and a password', async () => {
    const api = fakeApi({
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
      'POST /users': () => json(201, user()),
    });
    // The form is on a page of its own (PLAN AP.7).
    await renderNewUser();

    typeInto('User name', 'bob');
    typeInto('Password', 'a long enough password');
    // Chosen from the lists the node gives, never typed (PLAN Goal V).
    await screen.findByRole('checkbox', { name: /^read-only/ });
    pick('Roles', 'read-only');
    pick('Roles', 'auditor');
    await screen.findByRole('checkbox', { name: 'ops' });
    pick('Groups', 'ops');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));

    // Made: back to the list, which says so (PLAN AP.7).
    await waitFor(() => {
      expect(window.location.hash).toBe('#/users?created=bob');
    });
    expect(body(api.callsTo('POST', '/users')[0])).toEqual({
      name: 'bob',
      password: 'a long enough password',
      roles: ['read-only', 'auditor'],
      groups: ['ops'],
    });
  });

  it('leaves the password out when none is typed, and leaves judging it to the API', async () => {
    const api = fakeApi({
      'POST /users': () => problem(400, 'Invalid request', 'name does not match the pattern.'),
    });
    await renderNewUser();

    typeInto('User name', '!bob');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));

    expect((await screen.findByRole('alert')).textContent).toContain('name does not match the pattern.');
    expect(body(api.callsTo('POST', '/users')[0])).toEqual({ name: '!bob', roles: [], groups: [] });
    // Refused: the form stays, with what was typed.
    expect(window.location.hash).toBe('');
    expect((screen.getByLabelText('User name') as HTMLInputElement).value).toBe('!bob');
  });

  it('changes roles, groups, status and password of a user', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
      'PUT /users/bob': () => json(200, user({ roles: ['read-write'], groups: [], disabled: true })),
    });
    render(<UserScreen name="bob" />);

    await screen.findAllByRole('checkbox', { name: /^read-only/ });
    const roles = screen.getByRole('group', { name: 'Roles' });
    expect((within(roles).getByRole('checkbox', { name: /^read-only/ }) as HTMLInputElement).checked).toBe(true);
    pick('Roles', 'read-only');
    pick('Roles', 'read-write');
    pick('Groups', 'ops');
    typeInto('New password', 'another long password');
    fireEvent.click(screen.getByLabelText('Disabled'));
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));

    expect(await screen.findByText('Saved.')).toBeDefined();
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({
      roles: ['read-write'],
      groups: [],
      disabled: true,
      password: 'another long password',
    });
    expect(
      (screen.getByLabelText('New password') as HTMLInputElement).value,
    ).toBe('');
  });

  it("says a change was saved when only turning off the user's name transformations is left", async () => {
    let reads = 0;
    const api = fakeApi({
      'GET /users/bob': () => {
        reads += 1;
        return json(200, user({ disabled: reads > 1 }));
      },
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
      'PUT /users/bob': () => refusal(503, 'OwnedNotStopped', 'Name transformations not stopped'),
    });
    render(<UserScreen name="bob" />);

    await screen.findByRole('button', { name: 'Save changes' });
    typeInto('New password', 'another long password');
    fireEvent.click(screen.getByLabelText('Disabled'));
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));

    expect(
      await screen.findByText(
        'Saved. Their name transformations could not be turned off yet - they will be retried; save again if this stays.',
      ),
    ).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    // The user is read again: the change was made.
    await waitFor(() => {
      expect(api.callsTo('GET', '/users/bob').length).toBeGreaterThan(1);
    });
    expect(
      (screen.getByLabelText('New password') as HTMLInputElement).value,
    ).toBe('');
  });

  it('keeps the password when the field is left empty', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'PUT /users/bob': () => json(200, user({ disabled: true })),
    });
    render(<UserScreen name="bob" />);

    // Something else is changed: Save is enabled only with a change (PLAN AN.1).
    await screen.findByRole('button', { name: 'Save changes' });
    fireEvent.click(screen.getByRole('switch', { name: 'Disabled' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));

    await screen.findByText('Saved.');
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({
      roles: ['read-only'],
      groups: ['ops'],
      disabled: true,
    });
  });

  it('deletes a user and goes back to the list', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'DELETE /users/bob': () => noContent(),
    });
    render(<UserScreen name="bob" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Delete user' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete user' }));

    await waitFor(() => {
      expect(window.location.hash).toBe('#/users');
    });
    expect(api.callsTo('DELETE', '/users/bob')).toHaveLength(1);
  });
});

describe('the user page in sections (PLAN AN.1)', () => {
  /** The help a control is described by, through aria-describedby. */
  function helpOf(element: HTMLElement): string {
    return (element.getAttribute('aria-describedby') ?? '')
      .split(' ')
      .map((id) => document.getElementById(id)?.textContent ?? '')
      .join(' ');
  }

  it('has Access, Sign-in, Limits, About and a danger zone', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
    });
    render(<UserScreen name="bob" />);
    await screen.findByRole('button', { name: 'Save changes' });

    for (const name of ['Access', 'Sign-in', 'Limits', 'About', 'Danger zone']) {
      expect(screen.getByRole('region', { name })).toBeDefined();
    }
    // The Limits section AN.1 laid out holds the max upload size of PLAN AM.7.
    const limits = within(screen.getByRole('region', { name: 'Limits' }));
    expect(limits.getByLabelText('Max upload size')).toBeDefined();
    const about = within(screen.getByRole('region', { name: 'About' }));
    expect(about.getByText('Console password')).toBeDefined();
    expect(about.getByText('Set')).toBeDefined();
    const danger = within(screen.getByRole('region', { name: 'Danger zone' }));
    expect(danger.getByText(/cannot be undone/)).toBeDefined();
    expect(danger.getByRole('button', { name: 'Delete user' })).toBeDefined();
    // Every control says what it is for in help it is described by.
    expect(helpOf(screen.getByLabelText('New password'))).toContain('Leave empty to keep the current one');
    expect(helpOf(screen.getByLabelText('Email'))).toContain('reset the password');
    expect(helpOf(screen.getByRole('group', { name: 'Roles' }))).toContain('What the user may do');
  });

  it('enables Save only when something changed, and disables it again when it is changed back', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user({ email: 'bob@example.com' })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
    });
    render(<UserScreen name="bob" />);
    await screen.findAllByRole('checkbox', { name: /^read-only/ });
    const saveButton = () => screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement;
    expect(saveButton().disabled).toBe(true);
    expect(screen.getByText('No unsaved changes.')).toBeDefined();

    typeInto('New password', 'another long password');
    expect(saveButton().disabled).toBe(false);
    expect(screen.getByText('You have unsaved changes.')).toBeDefined();
    typeInto('New password', '');
    expect(saveButton().disabled).toBe(true);

    // A role taken out and put back is no change, though its place differs.
    pick('Roles', 'read-only');
    expect(saveButton().disabled).toBe(false);
    pick('Roles', 'read-only');
    expect(saveButton().disabled).toBe(true);

    typeInto('Email', ' bob@example.com ');
    expect(saveButton().disabled).toBe(true);
    typeInto('Email', '');
    expect(saveButton().disabled).toBe(false);
  });

  it('says there are no groups yet, with a link to make one, instead of an empty list', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user({ groups: [] })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, []),
    });
    render(<UserScreen name="bob" />);

    const groups = within(await screen.findByRole('group', { name: 'Groups' }));
    expect(await groups.findByText(/No groups yet\./)).toBeDefined();
    expect(groups.getByRole('link', { name: 'Create a group' }).getAttribute('href')).toBe('#/groups');
    expect(groups.queryByText('None chosen.')).toBeNull();
    expect(groups.queryByText('No groups match.')).toBeNull();
    expect(groups.queryByRole('searchbox')).toBeNull();
  });

  it('still lists the groups and what is chosen when there are some', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user({ groups: [] })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
    });
    render(<UserScreen name="bob" />);

    const groups = within(await screen.findByRole('group', { name: 'Groups' }));
    expect(await groups.findByRole('checkbox', { name: 'ops' })).toBeDefined();
    expect(groups.getByText('None chosen.')).toBeDefined();
    expect(groups.queryByText(/No groups yet/)).toBeNull();
  });

  it('makes Disabled a switch that says what disabling does', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'PUT /users/bob': () => json(200, user({ disabled: true })),
    });
    render(<UserScreen name="bob" />);

    const toggle = (await screen.findByRole('switch', { name: 'Disabled' })) as HTMLInputElement;
    expect(toggle.checked).toBe(false);
    expect(helpOf(toggle)).toContain('cannot sign in, and their API keys are refused');
    fireEvent.click(toggle);
    expect(toggle.checked).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));

    await screen.findByText('Saved.');
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({ roles: ['read-only'], groups: ['ops'], disabled: true });
  });

  it('says a save succeeded in an alert that can be dismissed', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'PUT /users/bob': () => json(200, user({ email: 'bob@example.com' })),
    });
    render(<UserScreen name="bob" />);
    await screen.findByRole('button', { name: 'Save changes' });

    typeInto('Email', 'bob@example.com');
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));

    const said = await screen.findByText('Saved.');
    const alert = said.closest('.alert') as HTMLElement;
    expect(alert.classList.contains('alert-success')).toBe(true);
    expect(alert.closest('[role="status"]')).not.toBeNull();
    fireEvent.click(within(alert).getByRole('button', { name: 'Dismiss' }));
    expect(screen.queryByText('Saved.')).toBeNull();
  });

  it('says why a deletion failed in the danger zone, and why a save failed by the Save button', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'DELETE /users/bob': () => problem(403, 'Access denied', 'admin:DeleteUser is not allowed.'),
      'PUT /users/bob': () => problem(400, 'Invalid request', 'password is too short.'),
    });
    render(<UserScreen name="bob" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Delete user' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete user' }));
    const danger = within(screen.getByRole('region', { name: 'Danger zone' }));
    expect((await danger.findByRole('alert')).textContent).toContain('admin:DeleteUser is not allowed.');

    typeInto('New password', 'short');
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    const saveAlert = await screen.findByText('password is too short.');
    // By the Save button, after the fields it saves - not in the danger zone.
    expect(danger.queryByText('password is too short.')).toBeNull();
    const signIn = screen.getByRole('region', { name: 'Sign-in' });
    expect(signIn.compareDocumentPosition(saveAlert) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(saveAlert.closest('.form-save')).not.toBeNull();
  });

  it('lets a save that was made but not finished be sent again after the user is read again', async () => {
    let reads = 0;
    let puts = 0;
    const api = fakeApi({
      // Read again at a new version: a fresh form, with nothing changed in it.
      'GET /users/bob': () => {
        reads += 1;
        return json(200, user({ disabled: reads > 1, version: `v-${String(reads)}` }));
      },
      'GET /users/bob/keys': () => json(200, []),
      'PUT /users/bob': () => {
        puts += 1;
        return puts === 1
          ? refusal(503, 'OwnedNotStopped', 'Name transformations not stopped')
          : json(200, user({ disabled: true, version: 'v-9' }));
      },
    });
    render(<UserScreen name="bob" />);

    fireEvent.click(await screen.findByRole('switch', { name: 'Disabled' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await screen.findByText(/save again if this stays/);
    await waitFor(() => {
      expect((screen.getByRole('switch', { name: 'Disabled' }) as HTMLInputElement).checked).toBe(true);
    });
    expect(api.callsTo('GET', '/users/bob').length).toBeGreaterThan(1);

    // The screen asks for the save again: it can be made.
    const again = screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement;
    expect(again.disabled).toBe(false);
    expect(screen.getByText('The last save is not finished: save again.')).toBeDefined();
    fireEvent.click(again);

    await screen.findByText('Saved.');
    const second = api.callsTo('PUT', '/users/bob')[1];
    expect(body(second)).toEqual({ roles: ['read-only'], groups: ['ops'], disabled: true });
    expect(second?.headers.get('If-Match')).toBe('v-2');
    // Finished: nothing is left to save.
    await waitFor(() => {
      expect((screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement).disabled).toBe(true);
    });
  });

  it('sees a name typed twice in place of another as a change', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ groups: ['ops', 'dev'] })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => problem(403, 'Access denied', 'admin:ListGroups is not allowed.'),
      'PUT /users/bob': () => json(200, user({ groups: ['ops'] })),
    });
    render(<UserScreen name="bob" />);

    const typed = (await screen.findByLabelText('Groups (separated by commas)')) as HTMLInputElement;
    expect(typed.value).toBe('ops, dev');
    const saveButton = () => screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement;
    expect(saveButton().disabled).toBe(true);
    typeInto('Groups (separated by commas)', 'ops, ops');
    expect(saveButton().disabled).toBe(false);
    typeInto('Groups (separated by commas)', 'dev, ops, dev');
    expect(saveButton().disabled).toBe(true);
    typeInto('Groups (separated by commas)', 'ops, ops');
    fireEvent.click(saveButton());

    await screen.findByText('Saved.');
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({ roles: ['read-only'], groups: ['ops', 'ops'], disabled: false });
  });
});

describe('the create-user form in sections (PLAN AN.1)', () => {
  it('has Account, Access and Sign-in, with help under the fields and no groups said as none yet', async () => {
    fakeApi({
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, []),
    });
    await renderNewUser();

    for (const name of ['Account', 'Access', 'Sign-in']) {
      expect(screen.getByRole('region', { name })).toBeDefined();
    }
    const field = screen.getByLabelText('Password');
    expect(document.getElementById(field.getAttribute('aria-describedby') ?? '')?.textContent).toContain('At least 12 characters');
    const groups = within(screen.getByRole('group', { name: 'Groups' }));
    expect(await groups.findByRole('link', { name: 'Create a group' })).toBeDefined();
  });

  it('shows and hides the password typed', async () => {
    fakeApi();
    await renderNewUser();

    const field = screen.getByLabelText('Password') as HTMLInputElement;
    expect(field.type).toBe('password');
    const eye = screen.getByRole('button', { name: 'Show the password' });
    fireEvent.click(eye);
    expect(field.type).toBe('text');
    expect(eye.getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(eye);
    expect(field.type).toBe('password');
  });
});

describe("a user's upload limit (PLAN AM.7)", () => {
  const MIB = 1024 ** 2;
  const amount = () => screen.getByLabelText('Max upload size') as HTMLInputElement;
  const unit = () => screen.getByLabelText('Unit of the max upload size') as HTMLSelectElement;
  const saveButton = () => screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement;
  function helpOf(element: HTMLElement): string {
    return document.getElementById(element.getAttribute('aria-describedby') ?? '')?.textContent ?? '';
  }

  it('is optional on the create form: empty sends none, and the default is the placeholder', async () => {
    const api = fakeApi({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: 5 * 1024 ** 4 }),
      'POST /users': () => json(201, user()),
    });
    await renderNewUser();

    expect(within(screen.getByRole('region', { name: 'Limits' })).getByLabelText('Max upload size')).toBeDefined();
    await waitFor(() => {
      expect(amount().placeholder).toBe('Default: 5 TiB');
    });
    expect(helpOf(amount())).toContain("Leave empty for the deployment's default (5 TiB).");
    typeInto('User name', 'bob');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/users')).toHaveLength(1);
    });
    expect(body(api.callsTo('POST', '/users')[0])).toEqual({ name: 'bob', roles: [], groups: [] });
  });

  it('sends a limit typed on the create form in bytes, and says the exact bytes under it', async () => {
    const api = fakeApi({
      'POST /users': () => json(201, user({ max_upload_bytes: 512 * MIB })),
    });
    await renderNewUser();

    // The default could not be read: it is named without a figure.
    expect(amount().placeholder).toBe("The deployment's default");
    expect(helpOf(amount())).toContain("Leave empty for the deployment's default.");
    typeInto('User name', 'bob');
    typeInto('Max upload size', '0.5');
    expect(unit().value).toBe('GiB');
    expect(helpOf(amount())).toContain('= 536,870,912 bytes');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/users')).toHaveLength(1);
    });
    expect(body(api.callsTo('POST', '/users')[0])).toEqual({
      name: 'bob',
      roles: [],
      groups: [],
      max_upload_bytes: 512 * MIB,
    });
    // Made: back to the list, which says so (PLAN AP.7) - the form is left, not emptied.
    await waitFor(() => {
      expect(window.location.hash).toBe('#/users?created=bob');
    });
  });

  it('sends no create whose limit is not a size, and says the rule', async () => {
    const api = fakeApi();
    await renderNewUser();

    typeInto('User name', 'bob');
    for (const [typed, chosen] of [
      ['1,5', 'GiB'],
      ['0', 'MiB'],
      ['6', 'TiB'],
      ['1.2345', 'GiB'],
    ] as const) {
      typeInto('Max upload size', typed);
      fireEvent.change(unit(), { target: { value: chosen } });
      expect(helpOf(amount())).toContain('Not a size');
      fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
      expect((await screen.findByRole('alert')).textContent).toContain(SIZE_RULE);
    }
    expect(api.callsTo('POST', '/users')).toHaveLength(0);
  });

  it('says a create with a limit refused with 503 is of a deployment below level 13', async () => {
    fakeApi({
      'POST /users': () => refusal(503, 'Unavailable', 'Service unavailable'),
    });
    await renderNewUser();
    typeInto('User name', 'bob');
    typeInto('Max upload size', '8');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
    expect((await screen.findByRole('alert')).textContent).toContain(LIMIT_BELOW_LEVEL_13);
  });

  it("shows a user's own limit, and sends it only when it is changed", async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ max_upload_bytes: 8 * MIB, version: 'v1' })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: 1024 ** 3 }),
      'PUT /users/bob': () => json(200, user({ max_upload_bytes: 16 * MIB, version: 'v2' })),
    });
    render(<UserScreen name="bob" />);
    await waitFor(() => {
      expect(amount().value).toBe('8');
    });
    expect(unit().value).toBe('MiB');
    await waitFor(() => {
      expect(helpOf(amount())).toContain("Their own limit, 8 MiB, holds instead of the deployment's default (1 GiB).");
    });
    expect(helpOf(amount())).toContain('= 8,388,608 bytes');
    expect(saveButton().disabled).toBe(true);

    // Typed back as it was: no change.
    typeInto('Max upload size', '16');
    expect(saveButton().disabled).toBe(false);
    typeInto('Max upload size', '8');
    expect(saveButton().disabled).toBe(true);

    typeInto('Max upload size', '16');
    fireEvent.click(saveButton());
    expect(await screen.findByText('Saved.')).toBeDefined();
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({
      roles: ['read-only'],
      groups: ['ops'],
      disabled: false,
      max_upload_bytes: 16 * MIB,
    });
  });

  it('removes a limit with "Use the default", which sends 0', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ max_upload_bytes: 8 * MIB })),
      'GET /users/bob/keys': () => json(200, []),
      'PUT /users/bob': () => json(200, user()),
    });
    render(<UserScreen name="bob" />);
    await waitFor(() => {
      expect(amount().value).toBe('8');
    });
    fireEvent.click(screen.getByRole('button', { name: 'Use the default' }));
    expect(amount().value).toBe('');
    expect((screen.getByRole('button', { name: 'Use the default' }) as HTMLButtonElement).disabled).toBe(true);
    expect(saveButton().disabled).toBe(false);
    fireEvent.click(saveButton());
    expect(await screen.findByText('Saved.')).toBeDefined();
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({
      roles: ['read-only'],
      groups: ['ops'],
      disabled: false,
      max_upload_bytes: 0,
    });
  });

  it('leaves the limit out of a save of something else, though it is shown rounded', async () => {
    const odd = 1024 ** 3 + 1;
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ max_upload_bytes: odd })),
      'GET /users/bob/keys': () => json(200, []),
      'PUT /users/bob': () => json(200, user({ disabled: true, max_upload_bytes: odd })),
    });
    render(<UserScreen name="bob" />);
    await waitFor(() => {
      expect(amount().value).toBe('1');
    });
    expect(unit().value).toBe('GiB');
    // The hint says the bytes kept, and that the amount is rounded.
    expect(helpOf(amount())).toContain('= 1,073,741,825 bytes (the amount is shown rounded)');
    expect(amount().getAttribute('aria-invalid')).toBeNull();
    expect(saveButton().disabled).toBe(true);
    fireEvent.click(screen.getByLabelText('Disabled'));
    fireEvent.click(saveButton());
    expect(await screen.findByText('Saved.')).toBeDefined();
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({
      roles: ['read-only'],
      groups: ['ops'],
      disabled: true,
    });
  });

  it('gives a user without a limit one, and sends no save whose limit is not a size', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
      'PUT /users/bob': () => refusal(503, 'Unavailable', 'Service unavailable'),
    });
    render(<UserScreen name="bob" />);
    await screen.findByRole('button', { name: 'Save changes' });
    expect(amount().value).toBe('');
    expect(amount().placeholder).toBe("The deployment's default");
    expect(helpOf(amount())).toContain("None of their own: the deployment's default holds.");
    expect((screen.getByRole('button', { name: 'Use the default' }) as HTMLButtonElement).disabled).toBe(true);

    typeInto('Max upload size', 'lots');
    expect(amount().getAttribute('aria-invalid')).toBe('true');
    expect(saveButton().disabled).toBe(false);
    fireEvent.click(saveButton());
    expect((await screen.findByRole('alert')).textContent).toContain(SIZE_RULE);
    expect(api.callsTo('PUT', '/users/bob')).toHaveLength(0);

    typeInto('Max upload size', '2');
    expect(amount().getAttribute('aria-invalid')).toBeNull();
    fireEvent.change(unit(), { target: { value: 'TiB' } });
    fireEvent.click(saveButton());
    // Refused below level 13: said as such, and nothing was changed.
    expect((await screen.findByRole('alert')).textContent).toContain(LIMIT_BELOW_LEVEL_13);
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toMatchObject({ max_upload_bytes: 2 * 1024 ** 4 });
  });
});

describe("a user's limits of sending by email (ADR-0053)", () => {
  const GIB = 1024 ** 3;
  const size = () => screen.getByLabelText('Largest file sent by email') as HTMLInputElement;
  const perDay = () => screen.getByLabelText('Files sent by email a day') as HTMLInputElement;
  const saveButton = () => screen.getByRole('button', { name: 'Save changes' }) as HTMLButtonElement;
  function helpOf(element: HTMLElement): string {
    return document.getElementById(element.getAttribute('aria-describedby') ?? '')?.textContent ?? '';
  }
  const sharing = () => json(200, { enabled: true, link_ttl_minutes: 60, max_object_bytes: 2 * GIB, max_shares_per_day: 20, record_retention_days: 120 });

  it('is optional on the create form, names the global defaults, and sends what is typed', async () => {
    const api = fakeApi({
      'GET /settings/sharing': sharing,
      'POST /users': () => json(201, user({ max_share_bytes: 4 * GIB, max_shares_per_day: 50 })),
    });
    await renderNewUser();
    await waitFor(() => {
      expect(size().placeholder).toBe('Default: 2 GiB');
    });
    expect(perDay().placeholder).toBe('Default: 20');
    expect(helpOf(size())).toContain("Leave empty for the deployment's default (2 GiB).");
    expect(helpOf(perDay())).toContain("Leave empty for the deployment's default (20).");

    typeInto('User name', 'bob');
    typeInto('Largest file sent by email', '4');
    typeInto('Files sent by email a day', '50');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/users')).toHaveLength(1);
    });
    expect(body(api.callsTo('POST', '/users')[0])).toEqual({
      name: 'bob',
      roles: [],
      groups: [],
      max_share_bytes: 4 * GIB,
      max_shares_per_day: 50,
    });
  });

  it('sends no create whose count is not a whole number above 0', async () => {
    const api = fakeApi();
    await renderNewUser();
    typeInto('User name', 'bob');
    for (const typed of ['0', '-3', '2.5', 'many']) {
      typeInto('Files sent by email a day', typed);
      fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
      expect((await screen.findByRole('alert')).textContent).toContain(PER_DAY_RULE);
    }
    expect(api.callsTo('POST', '/users')).toHaveLength(0);
  });

  it('says a create with a limit refused with 503 is of a deployment below level 17', async () => {
    fakeApi({ 'POST /users': () => refusal(503, 'Unavailable', 'Service unavailable') });
    await renderNewUser();
    typeInto('User name', 'bob');
    typeInto('Files sent by email a day', '5');
    fireEvent.click(screen.getByRole('button', { name: 'Create user' }));
    expect((await screen.findByRole('alert')).textContent).toContain(SHARE_LIMIT_BELOW_LEVEL_17);
  });

  it("shows a user's own limits, sends only what changed, and 0 to use the default", async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ max_share_bytes: 4 * GIB, max_shares_per_day: 50, version: 'v1' })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /settings/sharing': sharing,
      'PUT /users/bob': () => json(200, user({ max_share_bytes: 4 * GIB, version: 'v2' })),
    });
    render(<UserScreen name="bob" />);
    await waitFor(() => {
      expect(size().value).toBe('4');
    });
    expect(perDay().value).toBe('50');
    await waitFor(() => {
      expect(helpOf(perDay())).toContain("Their own count, 50, holds instead of the deployment's default (20).");
    });
    expect(helpOf(size())).toContain("Their own limit, 4 GiB, holds instead of the deployment's default (2 GiB).");
    expect(saveButton().disabled).toBe(true);

    fireEvent.click(screen.getByRole('button', { name: 'Use the default files sent by email a day' }));
    expect(perDay().value).toBe('');
    expect(saveButton().disabled).toBe(false);
    fireEvent.click(saveButton());
    expect(await screen.findByText('Saved.')).toBeDefined();
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({
      roles: ['read-only'],
      groups: ['ops'],
      disabled: false,
      max_shares_per_day: 0,
    });
    // Saved: the field shows what the API now says.
    expect(perDay().value).toBe('');
    expect(size().value).toBe('4');
  });

  it('says a save refused with 503 is of a deployment below level 17', async () => {
    fakeApi({
      'GET /users/bob': () => json(200, user()),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, GROUP_LIST),
      'PUT /users/bob': () => refusal(503, 'Unavailable', 'Service unavailable'),
    });
    render(<UserScreen name="bob" />);
    await screen.findByRole('button', { name: 'Save changes' });
    expect(size().placeholder).toBe("The deployment's default");
    typeInto('Largest file sent by email', '1');
    fireEvent.click(saveButton());
    expect((await screen.findByRole('alert')).textContent).toContain(SHARE_LIMIT_BELOW_LEVEL_17);
  });
});

describe('API keys', () => {
  const key = { access_key_id: 'AKIDEXAMPLE', owner: 'bob', description: 'backup job', created_at: CREATED };

  it('lists the keys of a user', async () => {
    fakeApi({
      'GET /users/bob/keys': () =>
        json(200, [{ ...key, expires_at: '2027-01-01T00:00:00Z', inline_policy: { Version: '2012-10-17' } }]),
    });
    render(<ApiKeys user="bob" />);

    expect(await screen.findByText('AKIDEXAMPLE')).toBeDefined();
    expect(screen.getByText('backup job')).toBeDefined();
    expect(screen.getByText(/"Version": "2012-10-17"/)).toBeDefined();
  });

  it('shows the secret of a new key exactly once and stores it nowhere', async () => {
    const secret = 'wJalrXUtnFEMI-K7MDENG-bPxRfiCYEXAMPLEKEY';
    const api = fakeApi({
      'GET /users/bob/keys': () => json(200, []),
      'POST /users/bob/keys': () => json(201, { key, secret_key: secret }),
    });
    render(<ApiKeys user="bob" />);
    await screen.findByText('This user has no API keys.');

    typeInto('Description (optional)', 'backup job');
    typeInto('Expires (optional)', '2027-01-01T00:00');
    typeInto(
      'Inline policy as JSON (optional; narrows what the key may do)',
      '{"Version":"2012-10-17","Statement":[]}',
    );
    api.on({ 'GET /users/bob/keys': () => json(200, [key]) });
    fireEvent.click(screen.getByRole('button', { name: 'Create API key' }));

    expect(await screen.findByText(secret)).toBeDefined();
    expect(screen.getByText(/Copy the secret key now/)).toBeDefined();
    expect(body(api.callsTo('POST', '/users/bob/keys')[0])).toEqual({
      description: 'backup job',
      expires_at: new Date('2027-01-01T00:00').toISOString(),
      inline_policy: { Version: '2012-10-17', Statement: [] },
    });
    expect(JSON.stringify({ ...window.sessionStorage })).not.toContain(secret);
    expect(JSON.stringify({ ...window.localStorage })).not.toContain(secret);

    // Listing again does not bring the secret back, and neither does anything else.
    await screen.findByRole('button', { name: 'Revoke' });
    fireEvent.click(screen.getByRole('button', { name: 'I have copied it' }));

    expect(screen.queryByText(secret)).toBeNull();
    expect(screen.queryByText(/Copy the secret key now/)).toBeNull();
    expect(document.body.innerHTML).not.toContain(secret);
  });

  it.each([
    ['copies the secret key', () => Promise.resolve(), 'Copied.'],
    ['says so when the browser refuses to copy', () => Promise.reject(new DOMException('Denied', 'NotAllowedError')), 'Could not copy: select the text and copy it.'],
    ['says so when there is no clipboard', undefined, 'Could not copy: select the text and copy it.'],
  ])('%s', async (_, write: (() => Promise<void>) | undefined, said) => {
    const secret = 'wJalrXUtnFEMI-K7MDENG-bPxRfiCYEXAMPLEKEY';
    const writeText = write === undefined ? undefined : vi.fn(write);
    vi.stubGlobal('navigator', { ...navigator, clipboard: writeText === undefined ? undefined : { writeText } });
    fakeApi({
      'GET /users/bob/keys': () => json(200, []),
      'POST /users/bob/keys': () => json(201, { key, secret_key: secret }),
    });
    render(<ApiKeys user="bob" />);
    await screen.findByText('This user has no API keys.');
    fireEvent.click(screen.getByRole('button', { name: 'Create API key' }));
    expect(await screen.findByText(secret)).toBeDefined();

    fireEvent.click(screen.getByRole('button', { name: 'Copy secret key' }));

    expect(await screen.findByText(said)).toBeDefined();
    if (writeText !== undefined) {
      expect(writeText).toHaveBeenCalledWith(secret);
    }
    // Whatever the clipboard did, the key is still there to be selected.
    expect(screen.getByText(secret)).toBeDefined();
  });

  it('creates a key with nothing but defaults', async () => {
    const api = fakeApi({
      'GET /users/bob/keys': () => json(200, []),
      'POST /users/bob/keys': () => json(201, { key, secret_key: 's3cr3t-once' }),
    });
    render(<ApiKeys user="bob" />);
    await screen.findByText('This user has no API keys.');

    fireEvent.click(screen.getByRole('button', { name: 'Create API key' }));

    await screen.findByText('s3cr3t-once');
    expect(body(api.callsTo('POST', '/users/bob/keys')[0])).toEqual({});
  });

  it('sends an inline policy as typed, so that a key typed twice is refused by the API', async () => {
    const api = fakeApi({
      'GET /users/bob/keys': () => json(200, []),
      'POST /users/bob/keys': refusedTwice,
    });
    render(<ApiKeys user="bob" />);
    await screen.findByText('This user has no API keys.');

    typeInto('Description (optional)', 'backup job');
    typeInto('Inline policy as JSON (optional; narrows what the key may do)', TWICE);
    fireEvent.click(screen.getByRole('button', { name: 'Create API key' }));

    expect((await screen.findByRole('alert')).textContent).toContain('the field "Effect" is given twice');
    const [post] = api.callsTo('POST', '/users/bob/keys');
    expect(post?.body).toBe(`{"description":"backup job","inline_policy":${TWICE}}`);
    expect(post?.headers.get('Content-Type')).toBe('application/json');
    // What was typed is kept, to be put right.
    expect(
      (screen.getByLabelText('Inline policy as JSON (optional; narrows what the key may do)') as HTMLTextAreaElement)
        .value,
    ).toBe(TWICE);
    expect(screen.getByText(/spaces and line breaks count towards the 20 KiB/)).toBeDefined();
  });

  it('does not send an inline policy that is not JSON', async () => {
    const api = fakeApi({ 'GET /users/bob/keys': () => json(200, []) });
    render(<ApiKeys user="bob" />);
    await screen.findByText('This user has no API keys.');

    typeInto('Inline policy as JSON (optional; narrows what the key may do)', '{"Version":');
    fireEvent.click(screen.getByRole('button', { name: 'Create API key' }));

    expect((await screen.findByRole('alert')).textContent).toContain('The policy is not valid JSON');
    expect(api.callsTo('POST', '/users/bob/keys')).toHaveLength(0);
  });

  it('revokes a key', async () => {
    let keys = [key];
    const api = fakeApi({
      'GET /users/bob/keys': () => json(200, keys),
      'DELETE /keys/AKIDEXAMPLE': () => {
        keys = [];
        return noContent();
      },
    });
    render(<ApiKeys user="bob" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Revoke' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, revoke' }));

    expect(await screen.findByText('This user has no API keys.')).toBeDefined();
    expect(api.callsTo('DELETE', '/keys/AKIDEXAMPLE')).toHaveLength(1);
  });
});

describe('pickers and policies of a user (PLAN Goal V)', () => {
  it('keeps and marks a name the list does not have, and falls back to typing when the list is refused', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ roles: ['read-only', 'gone'] })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => problem(403, 'Access denied', 'admin:ListGroups is not allowed.'),
      'PUT /users/bob': () => json(200, user()),
    });
    render(<UserScreen name="bob" />);
    await screen.findAllByRole('checkbox', { name: /^read-only/ });
    const roles = within(screen.getByRole('group', { name: 'Roles' }));
    expect(roles.getByRole('button', { name: 'Take gone out of Roles' })).toBeDefined();
    expect(roles.getByText('(not in the list)')).toBeDefined();
    const typed = (await screen.findByLabelText('Groups (separated by commas)')) as HTMLInputElement;
    expect(typed.value).toBe('ops');
    expect(screen.getByText(/The groups could not be listed/)).toBeDefined();
    // A change, so that there is something to save (PLAN AN.1): the names are sent as they were.
    fireEvent.click(screen.getByRole('switch', { name: 'Disabled' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await screen.findByText('Saved.');
    expect(body(api.callsTo('PUT', '/users/bob')[0])).toEqual({ roles: ['read-only', 'gone'], groups: ['ops'], disabled: true });
  });

  it('shows the policies a user gets and where from, and saves their own at the version read (PLAN Goal AA)', async () => {
    const api = fakeApi({
      'GET /users/bob': () => json(200, user({ policies: ['read-only'], version: 'v-1' })),
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, [{ name: 'ops', roles: ['auditor'], created_at: CREATED }]),
      'GET /policies': () =>
        json(200, ['read-only', 'auditor', 'photos-rw'].map((name) => ({ name, document: {}, built_in: false, created_at: CREATED }))),
      'PUT /users/bob': () => json(200, user({ policies: ['read-only', 'photos-rw'], version: 'v-2' })),
    });
    render(<UserScreen name="bob" />);

    const gets = await screen.findByRole('heading', { name: 'Policies they get' });
    const list = within(gets.nextElementSibling as HTMLElement);
    expect(list.getByText('- their own')).toBeDefined();
    expect(list.getByText('- role read-only')).toBeDefined();
    expect(list.getByText('- group ops (role auditor)')).toBeDefined();

    await within(screen.getByRole('group', { name: 'Policies of their own' })).findByRole('checkbox', { name: 'photos-rw' });
    pick('Policies of their own', 'photos-rw');
    fireEvent.click(screen.getByRole('button', { name: 'Save policies' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/users/bob')).toHaveLength(1);
    });
    const put = api.callsTo('PUT', '/users/bob')[0];
    expect(put?.headers.get('If-Match')).toBe('v-1');
    expect(body(put)).toEqual({ roles: ['read-only'], groups: ['ops'], disabled: false, policies: ['read-only', 'photos-rw'] });
    // No role is made for a user: the node keeps the policies on the user.
    expect(api.callsTo('POST', '/roles')).toHaveLength(0);
  });

  it('a change of a user that lost to another is said, and the user read again (PLAN Goal AA)', async () => {
    let reads = 0;
    fakeApi({
      'GET /users/bob': () => {
        reads += 1;
        return json(200, user({ version: `v-${String(reads)}` }));
      },
      'GET /users/bob/keys': () => json(200, []),
      'GET /roles': () => json(200, ROLE_LIST),
      'GET /groups': () => json(200, []),
      'GET /policies': () => json(200, []),
      'PUT /users/bob': () => refusal(412, 'PreconditionFailed', 'Changed since it was read'),
    });
    render(<UserScreen name="bob" />);
    await screen.findByRole('button', { name: 'Save changes' });
    fireEvent.click(screen.getByRole('switch', { name: 'Disabled' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Changed since it was read');
    await waitFor(() => {
      expect(reads).toBeGreaterThan(1);
    });
  });
});

describe('groups', () => {
  it('creates, changes and deletes a group', async () => {
    let groups = [{ name: 'ops', roles: ['read-only'], created_at: CREATED }];
    const api = fakeApi({
      'GET /groups': () => json(200, groups),
      'GET /roles': () => json(200, ROLE_LIST),
      'POST /groups': (call) => {
        const created = { ...(JSON.parse(call.body) as { name: string; roles: string[] }), created_at: CREATED };
        groups = [...groups, created];
        return json(201, created);
      },
      'PUT /groups/ops': (call) => {
        const changed = { name: 'ops', ...(JSON.parse(call.body) as { roles: string[] }), created_at: CREATED };
        groups = groups.map((group) => (group.name === 'ops' ? changed : group));
        return json(200, changed);
      },
      'DELETE /groups/dev': () => {
        groups = groups.filter((group) => group.name !== 'dev');
        return noContent();
      },
    });
    render(<GroupsScreen />);
    await screen.findByText('ops');

    typeInto('Group name', 'dev');
    await screen.findByRole('checkbox', { name: /^read-write/ });
    pick('Roles', 'read-write');
    fireEvent.click(screen.getByRole('button', { name: 'Create group' }));
    await screen.findByText('dev');
    expect(body(api.callsTo('POST', '/groups')[0])).toEqual({ name: 'dev', roles: ['read-write'] });

    fireEvent.click(screen.getByRole('button', { name: 'Edit group ops' }));
    await within(screen.getByRole('group', { name: 'Roles of group ops' })).findByRole('checkbox', { name: /^auditor/ });
    pick('Roles of group ops', 'auditor');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('read-only, auditor');
    expect(body(api.callsTo('PUT', '/groups/ops')[0])).toEqual({ roles: ['read-only', 'auditor'] });

    const row = within(screen.getByText('dev').closest('tr') as HTMLElement);
    fireEvent.click(row.getByRole('button', { name: 'Delete' }));
    fireEvent.click(row.getByRole('button', { name: 'Yes, delete' }));
    await waitFor(() => {
      expect(screen.queryByText('dev')).toBeNull();
    });
  });
});

describe('roles', () => {
  const roles = [
    { name: 'cluster-admin', policies: ['cluster-admin'], built_in: true, created_at: CREATED },
    { name: 'uploader', policies: ['put-only'], built_in: false, created_at: CREATED },
  ];

  it('shows built-in roles read-only, as the API marks them', async () => {
    fakeApi({ 'GET /roles': () => json(200, roles) });
    render(<RolesScreen />);

    const builtIn = within((await screen.findByText('Built-in')).closest('tr') as HTMLElement);
    expect(builtIn.getByText('Read-only')).toBeDefined();
    expect(builtIn.queryByRole('button')).toBeNull();
    expect(screen.getByRole('button', { name: 'Edit role uploader' })).toBeDefined();
  });

  it('creates a role and changes its policies', async () => {
    const api = fakeApi({
      'GET /roles': () => json(200, roles),
      'GET /policies': () =>
        json(
          200,
          ['get-only', 'put-only', 'list'].map((name) => ({ name, document: {}, built_in: false, created_at: CREATED })),
        ),
      'POST /roles': () => json(201, { name: 'viewer', policies: ['get-only'], built_in: false, created_at: CREATED }),
      'PUT /roles/uploader': () => json(200, { ...roles[1], policies: ['put-only', 'list'] }),
    });
    render(<RolesScreen />);
    await screen.findByText('uploader');

    typeInto('Role name', 'viewer');
    await screen.findByRole('checkbox', { name: 'get-only' });
    pick('Policies', 'get-only');
    fireEvent.click(screen.getByRole('button', { name: 'Create role' }));
    await waitFor(() => {
      expect(body(api.callsTo('POST', '/roles')[0])).toEqual({ name: 'viewer', policies: ['get-only'] });
    });

    fireEvent.click(screen.getByRole('button', { name: 'Edit role uploader' }));
    await within(screen.getByRole('group', { name: 'Policies of role uploader' })).findByRole('checkbox', { name: 'list' });
    pick('Policies of role uploader', 'list');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(body(api.callsTo('PUT', '/roles/uploader')[0])).toEqual({ policies: ['put-only', 'list'] });
    });
  });
});

describe('policies', () => {
  const document = { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Action: 's3:GetObject', Resource: '*' }] };
  const policies = [
    { name: 'read-only', document, built_in: true, created_at: CREATED },
    { name: 'get-only', document, built_in: false, created_at: CREATED },
  ];

  it('creates a policy from JSON text', async () => {
    const api = fakeApi({
      'GET /policies': () => json(200, []),
      'POST /policies': () => json(201, policies[1]),
    });
    render(<PoliciesScreen />);
    await screen.findByText('There are no policies.');

    typeInto('Policy name', 'get-only');
    typeInto('Policy document as JSON', JSON.stringify(document));
    fireEvent.click(screen.getByRole('button', { name: 'Create policy' }));

    await waitFor(() => {
      expect(body(api.callsTo('POST', '/policies')[0])).toEqual({ name: 'get-only', document });
    });
  });

  it('checks the JSON syntax and nothing more', async () => {
    const api = fakeApi({
      'GET /policies': () => json(200, []),
      'POST /policies': () => problem(400, 'Invalid policy', 'Unknown field "Nonsense".', 'req-5'),
    });
    render(<PoliciesScreen />);
    await screen.findByText('There are no policies.');

    typeInto('Policy name', 'p');
    typeInto('Policy document as JSON', '{ not json');
    fireEvent.click(screen.getByRole('button', { name: 'Create policy' }));
    expect((await screen.findByRole('alert')).textContent).toContain('The policy is not valid JSON');
    expect(api.callsTo('POST', '/policies')).toHaveLength(0);

    typeInto('Policy document as JSON', '{"Nonsense":true}');
    fireEvent.click(screen.getByRole('button', { name: 'Create policy' }));
    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('Unknown field "Nonsense".');
    });
    expect(body(api.callsTo('POST', '/policies')[0])).toEqual({ name: 'p', document: { Nonsense: true } });
  });

  it('sends a new policy as typed, so that a key typed twice is refused by the API', async () => {
    const api = fakeApi({
      'GET /policies': () => json(200, []),
      'POST /policies': refusedTwice,
    });
    render(<PoliciesScreen />);
    await screen.findByText('There are no policies.');

    typeInto('Policy name', 'twice');
    typeInto('Policy document as JSON', TWICE);
    fireEvent.click(screen.getByRole('button', { name: 'Create policy' }));

    expect((await screen.findByRole('alert')).textContent).toContain('the field "Effect" is given twice');
    const [post] = api.callsTo('POST', '/policies');
    expect(post?.body).toBe(`{"name":"twice","document":${TWICE}}`);
    expect(post?.headers.get('Content-Type')).toBe('application/json');
    expect((screen.getByLabelText('Policy document as JSON') as HTMLTextAreaElement).value).toBe(TWICE);
  });

  it('sends a changed policy as typed, so that a key typed twice is refused by the API', async () => {
    const api = fakeApi({
      'GET /policies': () => json(200, policies),
      'PUT /policies/get-only': refusedTwice,
    });
    render(<PoliciesScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'Edit policy get-only' }));
    typeInto('Policy document of get-only as JSON', TWICE);
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    expect((await screen.findByRole('alert')).textContent).toContain('the field "Effect" is given twice');
    expect(api.callsTo('PUT', '/policies/get-only')[0]?.body).toBe(`{"document":${TWICE}}`);
    expect((screen.getByLabelText('Policy document of get-only as JSON') as HTMLTextAreaElement).value).toBe(TWICE);
  });

  it('opens a policy compact when indented it would be larger than 20 KiB', async () => {
    const large = {
      Version: '2012-10-17',
      Statement: Array.from({ length: 140 }, (_, i) => ({
        Sid: `s${String(i)}`,
        Effect: 'Allow',
        Action: ['s3:GetObject', 's3:PutObject'],
        Resource: `arn:aws:s3:::photos/reports/${String(i)}/*`,
      })),
    };
    fakeApi({
      'GET /policies': () => json(200, [{ name: 'large', document: large, built_in: false, created_at: CREATED }]),
    });
    render(<PoliciesScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'Edit policy large' }));

    const editor = screen.getByLabelText('Policy document of large as JSON') as HTMLTextAreaElement;
    expect(editor.value).toBe(JSON.stringify(large));
    const hint = window.document.getElementById(editor.getAttribute('aria-describedby') ?? '');
    expect(hint?.textContent).toContain('Shown without indentation: indented, it would be larger than 20 KiB.');
    expect(hint?.textContent).toContain('spaces and line breaks count towards the 20 KiB');
  });

  it('shows a built-in policy read-only', async () => {
    fakeApi({ 'GET /policies': () => json(200, policies) });
    render(<PoliciesScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'View policy read-only' }));

    const editor = screen.getByLabelText('Policy document of read-only as JSON') as HTMLTextAreaElement;
    expect(editor.readOnly).toBe(true);
    expect(JSON.parse(editor.value)).toEqual(document);
    expect(screen.queryByRole('button', { name: 'Save policy' })).toBeNull();
  });

  it('changes and deletes a policy', async () => {
    let current = policies;
    const api = fakeApi({
      'GET /policies': () => json(200, current),
      'PUT /policies/get-only': (call) => {
        const changed = { ...policies[1], document: (JSON.parse(call.body) as { document: object }).document };
        current = [policies[0], changed] as typeof policies;
        return json(200, changed);
      },
      'DELETE /policies/get-only': () => {
        current = current.filter((policy) => policy.name !== 'get-only');
        return noContent();
      },
    });
    render(<PoliciesScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'Edit policy get-only' }));
    typeInto('Policy document of get-only as JSON', '{"Version":"2012-10-17","Statement":[]}');
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    await waitFor(() => {
      expect(body(api.callsTo('PUT', '/policies/get-only')[0])).toEqual({
        document: { Version: '2012-10-17', Statement: [] },
      });
    });

    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));
    await waitFor(() => {
      expect(screen.queryByText('get-only')).toBeNull();
    });
    expect(api.callsTo('DELETE', '/policies/get-only')).toHaveLength(1);
  });
});

describe('one role', () => {
  const policies = [
    {
      name: 'put-only',
      built_in: false,
      created_at: CREATED,
      document: { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Action: 's3:PutObject', Resource: '*' }] },
    },
    {
      name: 'cluster-admin',
      built_in: true,
      created_at: CREATED,
      document: { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Action: ['s3:*', 'admin:*'], Resource: '*' }] },
    },
  ];

  it('is opened from the list of roles by a button that carries its name', async () => {
    fakeApi({
      'GET /roles': () => json(200, [{ name: 'uploader', policies: ['put-only'], built_in: false, created_at: CREATED }]),
    });
    render(<RolesScreen />);

    const open = await screen.findByRole('link', { name: 'uploader' });
    expect(open.getAttribute('href')).toBe('#/roles/uploader');
    expect(open.className).toContain('btn');
  });

  it('shows the policy of the role and saves a change to it', async () => {
    const api = fakeApi({
      'GET /roles/uploader': () =>
        json(200, { name: 'uploader', policies: ['put-only'], built_in: false, created_at: CREATED }),
      'GET /policies/put-only': () => json(200, policies[0]),
      'PUT /policies/put-only': () => json(200, policies[0]),
    });
    render(<RoleScreen name="uploader" />);

    const document = (await screen.findByLabelText('Policy document of put-only as JSON')) as HTMLTextAreaElement;
    expect(document.value).toContain('s3:PutObject');
    expect(document.readOnly).toBe(false);
    // The policy is asked for by its name: the list of all policies is not needed.
    expect(api.callsTo('GET', '/policies')).toHaveLength(0);
    // A policy can belong to several roles, and the screen says so.
    expect(screen.getByText(/changes it for every role that\s+has it/)).toBeDefined();

    const changed = { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Action: 's3:GetObject', Resource: '*' }] };
    fireEvent.change(document, { target: { value: JSON.stringify(changed) } });
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));
    await waitFor(() => {
      expect(body(api.callsTo('PUT', '/policies/put-only')[0])).toEqual({ document: changed });
    });
  });

  it('shows the stored document after a save, not the one before it', async () => {
    const original = { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Action: 's3:PutObject', Resource: '*' }] };
    const changed = { Version: '2012-10-17', Statement: [{ Effect: 'Allow', Action: 's3:GetObject', Resource: '*' }] };
    let stored = { name: 'put-only', built_in: false, created_at: CREATED, document: original };
    const api = fakeApi({
      'GET /roles/uploader': () =>
        json(200, { name: 'uploader', policies: ['put-only'], built_in: false, created_at: CREATED }),
      'GET /policies/put-only': () => json(200, stored),
      'PUT /policies/put-only': () => {
        stored = { ...stored, document: changed };
        return json(200, stored);
      },
    });
    render(<RoleScreen name="uploader" />);

    const label = 'Policy document of put-only as JSON';
    const before = (await screen.findByLabelText(label)) as HTMLTextAreaElement;
    expect(before.value).toBe(formatPolicyDocument(original));
    // Typed without the layout the console gives a document: what is shown
    // after the save is what the API stored and returned, laid out again.
    fireEvent.change(before, { target: { value: JSON.stringify(changed) } });
    fireEvent.click(screen.getByRole('button', { name: 'Save policy' }));

    await waitFor(() => {
      expect(api.callsTo('GET', '/policies/put-only')).toHaveLength(2);
    });
    await waitFor(() => {
      expect((screen.getByLabelText(label) as HTMLTextAreaElement).value).toBe(formatPolicyDocument(changed));
    });
    expect((screen.getByLabelText(label) as HTMLTextAreaElement).value).not.toContain('s3:PutObject');
  });

  it('gives the role other policies, and deletes it', async () => {
    const api = fakeApi({
      'GET /roles/uploader': () =>
        json(200, { name: 'uploader', policies: ['put-only'], built_in: false, created_at: CREATED }),
      'GET /roles': () => json(200, []),
      'GET /policies': () =>
        json(200, ['put-only', 'list'].map((name) => ({ name, document: {}, built_in: false, created_at: CREATED }))),
      'GET /policies/put-only': () => json(200, policies[0]),
      'GET /policies/list': () => problem(404, 'No such policy'),
      'PUT /roles/uploader': () =>
        json(200, { name: 'uploader', policies: ['put-only', 'list'], built_in: false, created_at: CREATED }),
      'DELETE /roles/uploader': () => noContent(),
    });
    render(<RoleScreen name="uploader" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Change policies' }));
    await within(screen.getByRole('group', { name: 'Policies of role uploader' })).findByRole('checkbox', { name: 'list' });
    pick('Policies of role uploader', 'list');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(body(api.callsTo('PUT', '/roles/uploader')[0])).toEqual({ policies: ['put-only', 'list'] });
    });

    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));
    await waitFor(() => {
      expect(api.callsTo('DELETE', '/roles/uploader')).toHaveLength(1);
    });
    await waitFor(() => {
      expect(window.location.hash).toBe('#/roles');
    });
  });

  it('shows a built-in role and its policy, and offers no change', async () => {
    fakeApi({
      'GET /roles/cluster-admin': () =>
        json(200, { name: 'cluster-admin', policies: ['cluster-admin'], built_in: true, created_at: CREATED }),
      'GET /policies/cluster-admin': () => json(200, policies[1]),
    });
    render(<RoleScreen name="cluster-admin" />);

    const document = (await screen.findByLabelText(
      'Policy document of cluster-admin as JSON',
    )) as HTMLTextAreaElement;
    expect(document.readOnly).toBe(true);
    expect(screen.getByText(/cannot be changed or deleted/)).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Save policy' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Delete' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Change policies' })).toBeNull();
  });

  it('says which policy of the role cannot be read, and shows the others', async () => {
    fakeApi({
      'GET /roles/mixed': () =>
        json(200, { name: 'mixed', policies: ['put-only', 'secret', 'gone'], built_in: false, created_at: CREATED }),
      'GET /policies/put-only': () => json(200, policies[0]),
      'GET /policies/secret': () => problem(403, 'Access denied'),
      'GET /policies/gone': () => problem(404, 'No such policy'),
    });
    render(<RoleScreen name="mixed" />);

    expect(await screen.findByLabelText('Policy document of put-only as JSON')).toBeDefined();
    const secret = (await screen.findByRole('heading', { name: 'Policy secret' })).closest('section') as HTMLElement;
    expect((await within(secret).findByRole('alert')).textContent).toContain('Access denied');
    const gone = screen.getByRole('heading', { name: 'Policy gone' }).closest('section') as HTMLElement;
    expect(await within(gone).findByText(/does not exist/)).toBeDefined();
  });
});
