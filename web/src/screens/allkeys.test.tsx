import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { fakeApi, json, noContent, problem, refusal } from '../test/fakeApi';
import { formatTime } from '../ui/format';
import { ALL_KEYS_NEED_0_12, ALL_KEYS_REFUSED, AllApiKeys } from './AllApiKeys';
import { Screens } from './Screens';

const CREATED = '2026-10-01T00:00:00Z';

function key(overrides: object = {}) {
  return {
    access_key_id: 'AKALICE1',
    owner: 'alice',
    description: 'backups',
    created_at: CREATED,
    ...overrides,
  };
}

/** Two owners; one key used, one never; one expired long ago, one that expires far ahead. */
const KEYS = [
  key({ last_used_at: '2026-12-01T10:00:00Z', expires_at: '2099-01-01T00:00:00Z' }),
  key({ access_key_id: 'AKALICE2', description: '', expires_at: '2020-01-01T00:00:00Z' }),
  key({ access_key_id: 'AKBOB1', owner: 'bob', description: 'sync' }),
];

/** The row of a key. */
function rowOf(id: string) {
  return within(screen.getByText(id).closest('tr') as HTMLElement);
}

function cellOf(id: string, column: string): HTMLElement {
  return screen.getByText(id).closest('tr')?.querySelector(`td[data-label="${column}"]`) as HTMLElement;
}

describe('Users › API keys (PLAN AP.7)', () => {
  it('is the tab at #/users?tab=keys, and lists every key from GET /keys', async () => {
    const api = fakeApi({ 'GET /keys': () => json(200, KEYS) });
    window.location.hash = '#/users?tab=keys';
    render(<Screens />);

    expect(await screen.findByText('AKBOB1')).toBeDefined();
    expect(api.callsTo('GET', '/keys')).toHaveLength(1);
    // The users are not read on this tab.
    expect(api.callsTo('GET', '/users')).toHaveLength(0);
    const tabs = within(screen.getByRole('navigation', { name: 'Users pages' }));
    expect(tabs.getByRole('link', { name: 'API keys' }).getAttribute('aria-current')).toBe('page');
    expect(screen.queryByRole('link', { name: 'Add user' })).toBeNull();
  });

  it('shows the ID, the owner as a link to the user, the description, the times and the state of each key', async () => {
    fakeApi({ 'GET /keys': () => json(200, KEYS) });
    render(<AllApiKeys />);
    await screen.findByText('AKALICE1');

    expect(screen.getAllByRole('columnheader').map((header) => header.textContent)).toEqual([
      'Access key ID',
      'Owner',
      'Description',
      'Created',
      'Expires',
      'Last used',
      'State',
      'Actions',
    ]);
    expect(rowOf('AKALICE1').getByRole('link', { name: 'alice' }).getAttribute('href')).toBe('#/users/alice');
    expect(rowOf('AKBOB1').getByRole('link', { name: 'bob' }).getAttribute('href')).toBe('#/users/bob');
    expect(cellOf('AKALICE1', 'Description').textContent).toBe('backups');
    expect(cellOf('AKALICE2', 'Description').textContent).toBe('-');
    expect(cellOf('AKALICE1', 'Created').textContent).toBe(formatTime(CREATED));
    expect(cellOf('AKALICE1', 'Last used').textContent).toBe(formatTime('2026-12-01T10:00:00Z'));
    expect(cellOf('AKALICE2', 'Last used').textContent).toBe('Never');
    expect(cellOf('AKBOB1', 'Expires').textContent).toBe('Never');
    expect(cellOf('AKALICE1', 'State').textContent).toBe('Active');
    expect(cellOf('AKALICE2', 'State').textContent).toBe('Expired');
    expect(cellOf('AKBOB1', 'State').textContent).toBe('Active');
  });

  it('never shows a secret, even one the API should not have sent', async () => {
    fakeApi({ 'GET /keys': () => json(200, [{ ...key(), secret_key: 'must-not-show' }]) });
    render(<AllApiKeys />);
    await screen.findByText('AKALICE1');
    expect(document.body.textContent).not.toContain('must-not-show');
  });

  it('revokes a key once asked twice, and reads the list again', async () => {
    let keys = KEYS;
    const api = fakeApi({
      'GET /keys': () => json(200, keys),
      'DELETE /keys/AKBOB1': () => {
        keys = KEYS.filter((one) => one.access_key_id !== 'AKBOB1');
        return noContent();
      },
    });
    render(<AllApiKeys />);
    await screen.findByText('AKBOB1');

    fireEvent.click(rowOf('AKBOB1').getByRole('button', { name: 'Revoke' }));
    expect(api.callsTo('DELETE', '/keys/AKBOB1')).toHaveLength(0);
    const ask = screen.getByRole('group', { name: 'Revoke key AKBOB1 of bob?' });
    fireEvent.click(within(ask).getByRole('button', { name: 'Yes, revoke' }));

    expect(await screen.findByText('Revoked key AKBOB1 of bob.')).toBeDefined();
    await waitFor(() => {
      expect(screen.queryByText('AKBOB1')).toBeNull();
    });
    expect(api.callsTo('DELETE', '/keys/AKBOB1')).toHaveLength(1);
    expect(api.callsTo('GET', '/keys')).toHaveLength(2);
    expect(screen.getByText('AKALICE1')).toBeDefined();
  });

  it('leaves a key that is not confirmed', async () => {
    const api = fakeApi({ 'GET /keys': () => json(200, KEYS) });
    render(<AllApiKeys />);
    await screen.findByText('AKBOB1');
    fireEvent.click(rowOf('AKBOB1').getByRole('button', { name: 'Revoke' }));
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(api.callsTo('DELETE', '/keys/AKBOB1')).toHaveLength(0);
    expect(rowOf('AKBOB1').getByRole('button', { name: 'Revoke' })).toBeDefined();
  });

  it('says why a revocation was refused, in the words of the API', async () => {
    fakeApi({
      'GET /keys': () => json(200, KEYS),
      'DELETE /keys/AKBOB1': () => problem(403, 'Access denied', 'admin:DeleteAPIKey is not allowed.'),
    });
    render(<AllApiKeys />);
    await screen.findByText('AKBOB1');
    fireEvent.click(rowOf('AKBOB1').getByRole('button', { name: 'Revoke' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, revoke' }));
    expect((await screen.findByRole('alert')).textContent).toContain('admin:DeleteAPIKey is not allowed.');
    expect(screen.getByText('AKBOB1')).toBeDefined();
  });

  it('says what is needed when the caller may not list every key (403), without an alert', async () => {
    fakeApi({ 'GET /keys': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<AllApiKeys />);
    expect(await screen.findByText(ALL_KEYS_REFUSED)).toBeDefined();
    expect(ALL_KEYS_REFUSED).toContain('admin:ListAPIKeys');
    expect(ALL_KEYS_REFUSED).toContain('arn:cactusfs:admin:::user');
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('table')).toBeNull();
  });

  it('says every node must run 0.12.0 when a node of an older release answers 404, and asks again', async () => {
    const api = fakeApi({ 'GET /keys': () => refusal(404, 'NotFound', 'No such endpoint') });
    render(<AllApiKeys />);
    expect((await screen.findByRole('alert')).textContent).toContain(ALL_KEYS_NEED_0_12);
    expect(ALL_KEYS_NEED_0_12).toContain('every node');
    expect(ALL_KEYS_NEED_0_12).toContain('0.12.0');

    api.on({ 'GET /keys': () => json(200, KEYS) });
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('AKBOB1')).toBeDefined();
  });

  it('says so when there are no keys', async () => {
    fakeApi({ 'GET /keys': () => json(200, []) });
    render(<AllApiKeys />);
    expect(await screen.findByText('There are no API keys.')).toBeDefined();
    expect(screen.queryByRole('table')).toBeNull();
  });
});
