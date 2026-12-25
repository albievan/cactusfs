import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { App } from '../App';
import { json, signedIn } from '../test/fakeApi';
import { filteredHref, orderedDetails } from './AuditScreen';

const TIME = '2026-12-24T00:00:00Z';
const HOOK = 'arn:cactusfs:admin:::target/hook';

function delivered(sequence: number) {
  return {
    sequence,
    time: TIME,
    actor: 'system',
    action: 'notification:Delivered',
    resource: HOOK,
    outcome: 'success',
    hash: `hash-${String(sequence)}`,
    previous_hash: `hash-${String(sequence - 1)}`,
    details: {
      node: 'node-1',
      status: '2xx',
      attempts: '1',
      key: `k${String(sequence)}.jpg`,
      bucket: 'photos',
      target: 'hook',
      event: 'put',
    },
  };
}

describe('the audit log, filtered (ADR-0057)', () => {
  it('builds the address of a filter, and keeps an empty one the newest page', () => {
    expect(filteredHref('', '')).toBe('#/audit');
    expect(filteredHref('notification:*', HOOK)).toBe(
      '#/audit?action=notification%3A*&resource=arn%3Acactusfs%3Aadmin%3A%3A%3Atarget%2Fhook',
    );
    expect(filteredHref('admin:*', '', 120)).toBe('#/audit?action=admin%3A*&before=120');
  });

  it('reads the details of a notification in order, and those of any other record as they came', () => {
    expect(orderedDetails(delivered(1)).map(([name]) => name)).toEqual(['target', 'bucket', 'key', 'event', 'attempts', 'status', 'node']);
    const other = { ...delivered(2), action: 'admin:PutUser' };
    expect(orderedDetails(other).map(([name]) => name)).toEqual(Object.keys(delivered(2).details));
  });

  it('asks for the records of the action and resource in the address, newest first, and goes older with what the answer says', async () => {
    const api = signedIn({
      'GET /audit': (call) =>
        call.query.get('before') === '7'
          ? json(200, { records: [delivered(5)], filter: { action: ['notification:*'], resource: HOOK }, scanned_to: 1 })
          : json(200, {
              records: [delivered(9), delivered(7)],
              next_before: 7,
              filter: { action: ['notification:*'], resource: HOOK },
              latest_sequence: 9,
            }),
    });
    window.location.hash = filteredHref('notification:*', HOOK);
    render(<App />);
    expect(await screen.findByText('k9.jpg')).toBeDefined();
    const [first] = api.callsTo('GET', '/audit');
    expect(first?.query.getAll('action')).toEqual(['notification:*']);
    expect(first?.query.get('resource')).toBe(HOOK);
    expect(first?.query.get('order')).toBe('desc');
    expect(screen.getByRole('heading', { name: `Records of action notification:*, resource ${HOOK}` })).toBeDefined();
    // The form shows what is asked.
    const form = within(screen.getByRole('form', { name: 'Filter the records' }));
    expect((form.getByLabelText('Action') as HTMLSelectElement).value).toBe('notification:*');
    expect((form.getByLabelText('Resource') as HTMLInputElement).value).toBe(HOOK);

    fireEvent.click(screen.getByRole('button', { name: 'Older' }));
    expect(await screen.findByText('k5.jpg')).toBeDefined();
    expect(window.location.hash).toContain('before=7');
  });

  it('says where a reading stopped short, and goes on from there only when asked', async () => {
    const api = signedIn({
      'GET /audit': () => json(200, { records: [], filter: { action: ['auth:SignIn'] }, scanned_to: 40001 }),
    });
    window.location.hash = filteredHref('auth:SignIn', '');
    render(<App />);
    expect(await screen.findByText(/Scanned to record 40,001/)).toBeDefined();
    expect(screen.getByText('No record of this filter is here.')).toBeDefined();
    expect(api.callsTo('GET', '/audit')).toHaveLength(1);
    const more = screen.getByRole('link', { name: 'Go on searching older records' });
    expect(more.getAttribute('href')).toBe('#/audit?action=auth%3ASignIn&before=40001');
  });

  it('shows nothing as filtered from a node that does not filter', async () => {
    signedIn({ 'GET /audit': () => json(200, { records: [delivered(3)], latest_sequence: 3 }) });
    window.location.hash = filteredHref('', HOOK);
    render(<App />);
    expect(await screen.findByText(/cannot filter the trail \(an older release\)/)).toBeDefined();
    expect(screen.queryByText('k3.jpg')).toBeNull();
  });

  it('filters from the newest page by what is chosen or typed, and clears the filter', async () => {
    signedIn({ 'GET /audit': () => json(200, { records: [delivered(3)], latest_sequence: 3, filter: { action: ['admin:*'] } }) });
    window.location.hash = '#/audit';
    render(<App />);
    const form = within(await screen.findByRole('form', { name: 'Filter the records' }));
    fireEvent.change(form.getByLabelText('Action'), { target: { value: 'typed' } });
    fireEvent.change(form.getByLabelText('Action typed'), { target: { value: ' admin:* ' } });
    fireEvent.change(form.getByLabelText('Resource'), { target: { value: HOOK } });
    fireEvent.click(form.getByRole('button', { name: 'Filter' }));
    await waitFor(() => {
      expect(window.location.hash).toBe(filteredHref('admin:*', HOOK));
    });
    const clear = await screen.findByRole('link', { name: 'Clear the filter' });
    expect(clear.getAttribute('href')).toBe('#/audit');
  });
});
