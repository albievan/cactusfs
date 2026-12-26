import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { CSRF_TOKEN, json, refusal, signedIn } from '../test/fakeApi';
import { THROTTLE_STATUS_EVERY_MS, ThrottleStatusPanel } from './ThrottleStatus';
import { THROTTLING_BELOW_LEVEL_20, THROTTLING_CHANGED, ThrottlingScreen } from './ThrottlingScreen';
import { limitWords, milliOf, RATE_RULE, RATE_SMALLEST, rateText, type ThrottleSettings } from './throttleWords';

// Settings › Platform › Throttling (ADR-0059, PLAN BR.15, BR.16).

function settings(over: Partial<ThrottleSettings> = {}): ThrottleSettings {
  return {
    revision: 3,
    enabled: true,
    mode: 'divided',
    defaults: {
      user: { rate_milli: 0 },
      access_key: { rate_milli: 0 },
      address: { rate_milli: 0 },
      bucket: { rate_milli: 0 },
    },
    queue: { enabled: false, max_wait_ms: 5000, depth: 100, node_capacity: 10000 },
    entries: [],
    ...over,
  };
}

function nodeStatus(node: string, over: Record<string, unknown> = {}) {
  return {
    node,
    enforcing: true,
    enabled: true,
    revision: 3,
    gateways: 2,
    queued: 1,
    capacity: 10000,
    queued_by_scope: { user: 1, access_key: 0, address: 0, bucket: 0, sub_bucket: 0 },
    counters: { admitted: 10, admitted_after_wait: 2, refused_queue_off: 3, refused_wait: 1, refused_full: 0, cancelled: 0 },
    wait_ms: { p50: 20, p95: 80, max: 120 },
    limiters: 7,
    ...over,
  };
}

afterEach(() => {
  vi.useRealTimers();
});

describe('Settings › Platform › Throttling', () => {
  it('shows the settings, and saves a change with the revision it was based on', async () => {
    const api = signedIn({
      'GET /settings/throttling': () =>
        json(200, settings({ entries: [{ scope: 'bucket', key: 'gone', rate_milli: 500, exists: false }] })),
      'GET /users': () => json(200, [{ name: 'alice', created_at: '2026-10-01T00:00:00Z' }]),
      'PUT /settings/throttling': (call) => json(200, { ...(JSON.parse(call.body) as ThrottleSettings), revision: 4 }),
    });
    render(<ThrottlingScreen />);

    expect(screen.getByRole('heading', { name: 'Throttling', level: 1 })).toBeDefined();
    expect(await screen.findByText('Revision 3')).toBeDefined();
    // An entry that names nothing now is kept and said so.
    const entries = within(screen.getByRole('table', { name: 'Entries' }));
    expect(entries.getByText('No such bucket now')).toBeDefined();
    expect(entries.getByText('0.5 requests a second')).toBeDefined();

    fireEvent.change(screen.getByLabelText('Requests a second, user default'), { target: { value: '2.5' } });
    fireEvent.change(screen.getByLabelText('Burst, user default'), { target: { value: '5' } });
    fireEvent.change(screen.getByLabelText('How gateways share a rate'), { target: { value: 'per_node' } });
    // A new entry: alice at one request every two seconds, refused at once.
    fireEvent.change(screen.getByLabelText('User'), { target: { value: 'alice' } });
    fireEvent.change(screen.getByLabelText('Requests a second'), { target: { value: '0.5' } });
    fireEvent.change(screen.getByLabelText('When held back'), { target: { value: 'off' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add entry' }));
    // The entry that names nothing now is removed.
    fireEvent.click(screen.getByRole('button', { name: 'Remove the entry of bucket gone' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByText('Saved as revision 4. Every gateway applies it within about a second.')).toBeDefined();
    const [put] = api.callsTo('PUT', '/settings/throttling');
    expect(put?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
    expect(put?.headers.get('Idempotency-Key')).toBeTruthy();
    const body = JSON.parse(put?.body ?? 'null') as ThrottleSettings;
    expect(body.revision).toBe(3);
    expect(body.mode).toBe('per_node');
    expect(body.defaults.user).toEqual({ rate_milli: 2500, burst: 5, queue: 'inherit' });
    expect(body.entries).toEqual([{ scope: 'user', key: 'alice', rate_milli: 500, queue: 'off' }]);
    expect(screen.getByText('Revision 4')).toBeDefined();
  });

  it('says when the settings changed since they were read (409), and reloads them', async () => {
    let revision = 3;
    const api = signedIn({
      'GET /settings/throttling': () => json(200, settings({ revision })),
      'PUT /settings/throttling': () => refusal(409, 'Conflict', 'Conflict'),
    });
    render(<ThrottlingScreen />);
    await screen.findByText('Revision 3');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(THROTTLING_CHANGED)).toBeDefined();
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);

    revision = 7;
    fireEvent.click(screen.getByRole('button', { name: 'Reload the settings' }));
    expect(await screen.findByText('Revision 7')).toBeDefined();
    expect(api.callsTo('GET', '/settings/throttling')).toHaveLength(2);
    expect(screen.queryByText(THROTTLING_CHANGED)).toBeNull();
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('shows the settings without offering a change to whoever may not make one (403)', async () => {
    signedIn({
      'GET /settings/throttling': () => json(200, settings()),
      'PUT /settings/throttling': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    render(<ThrottlingScreen />);
    await screen.findByText('Revision 3');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(/You may not change the throttling settings/)).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
  });

  it.each([
    [503, 'Unavailable', THROTTLING_BELOW_LEVEL_20],
    [403, 'AccessDenied', 'You may not read the throttling settings (it needs admin:GetThrottleSettings).'],
  ])('says why the settings cannot be read (%s)', async (status, code, words) => {
    signedIn({ 'GET /settings/throttling': () => refusal(status, code, 'No') });
    render(<ThrottlingScreen />);
    expect(await screen.findByText(words)).toBeDefined();
  });

  it('refuses a rate that is no number before anything is sent', async () => {
    const api = signedIn({ 'GET /settings/throttling': () => json(200, settings()) });
    render(<ThrottlingScreen />);
    await screen.findByText('Revision 3');
    fireEvent.change(screen.getByLabelText('Requests a second, bucket default'), { target: { value: 'fast' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(`Bucket: ${RATE_RULE}`)).toBeDefined();
    expect(api.callsTo('PUT', '/settings/throttling')).toHaveLength(0);
  });

  it('refuses an entry whose rate would round to no limit, before it is added', async () => {
    const api = signedIn({ 'GET /settings/throttling': () => json(200, settings()) });
    render(<ThrottlingScreen />);
    await screen.findByText('Revision 3');
    fireEvent.change(screen.getByLabelText('Scope'), { target: { value: 'address' } });
    fireEvent.change(screen.getByLabelText('Address'), { target: { value: '203.0.113.0/24' } });
    fireEvent.change(screen.getByLabelText('Requests a second'), { target: { value: '0.0004' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add entry' }));
    expect(await screen.findByText(RATE_SMALLEST)).toBeDefined();
    // Not added: no entry shows the network.
    expect(screen.queryByText('203.0.113.0/24')).toBeNull();
    expect(api.callsTo('PUT', '/settings/throttling')).toHaveLength(0);
  });

  it('offers the buckets for a sub-bucket entry', async () => {
    signedIn({
      'GET /settings/throttling': () => json(200, settings()),
      'GET /users': () => json(200, []),
      'GET /buckets': () => json(200, [{ name: 'photos', created_at: '2026-10-01T00:00:00Z' }]),
    });
    render(<ThrottlingScreen />);
    await screen.findByText('Revision 3');
    fireEvent.change(screen.getByLabelText('Scope'), { target: { value: 'sub_bucket' } });
    const bucket = (await screen.findByLabelText('Bucket')) as HTMLSelectElement;
    await waitFor(() => {
      expect(within(bucket).getByRole('option', { name: 'photos' })).toBeDefined();
    });
  });

  it('explains which limits a request would meet', async () => {
    const api = signedIn({
      'GET /settings/throttling': () => json(200, settings()),
      'GET /throttling/explain': () =>
        json(200, {
          enabled: true,
          mode: 'divided',
          gateways: 2,
          revision: 3,
          limits: [
            { scope: 'user', key: 'alice', entry: 'alice', interval_us: 2_000_000, burst: 1, queue: false, max_wait_ms: 5000, queue_depth: 100 },
          ],
        }),
    });
    render(<ThrottlingScreen />);
    fireEvent.click(screen.getByRole('button', { name: 'Explain' }));
    fireEvent.change(await screen.findByLabelText('User'), { target: { value: 'alice' } });
    fireEvent.submit(screen.getByRole('form', { name: 'Explain a request' }));
    const limits = within(await screen.findByRole('table', { name: 'Limits that apply' }));
    expect(limits.getByText('Entry alice')).toBeDefined();
    expect(limits.getByText('0.5 requests a second, bursts of 1')).toBeDefined();
    expect(limits.getByText('Refused at once')).toBeDefined();
    expect(screen.getByText(/divided among 2 gateways/)).toBeDefined();
    expect(api.callsTo('GET', '/throttling/explain')[0]?.query.get('user')).toBe('alice');
    expect(api.callsTo('GET', '/throttling/explain')[0]?.query.has('bucket')).toBe(false);
  });
});

describe('the status of throttling', () => {
  it('shows every node, names those that did not answer, and asks again every 5 s', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const api = signedIn({
      'GET /throttling/status': () =>
        json(200, { nodes: [nodeStatus('node-1'), nodeStatus('node-2', { enforcing: false, overflow: true })], unanswered: ['node-3'] }),
    });
    render(<ThrottleStatusPanel />);
    const nodes = within(await screen.findByRole('table', { name: 'Throttling on each node' }));
    expect(nodes.getByText('node-1')).toBeDefined();
    expect(nodes.getByText('No - break glass, or below metadata level 20')).toBeDefined();
    expect(nodes.getAllByText('12 (2 after a wait)')).toHaveLength(2);
    expect(nodes.getByText('7 (full: new keys share an overflow limiter)')).toBeDefined();
    expect(screen.getByRole('status').textContent).toContain('Did not answer: node-3');
    expect(api.callsTo('GET', '/throttling/status')[0]?.query.get('top')).toBe('false');

    await act(async () => {
      vi.advanceTimersByTime(THROTTLE_STATUS_EVERY_MS);
      await Promise.resolve();
    });
    await waitFor(() => {
      expect(api.callsTo('GET', '/throttling/status')).toHaveLength(2);
    });
  });

  it('asks for the busiest keys only when the toggle is on', async () => {
    const api = signedIn({
      'GET /throttling/status': (call) =>
        json(200, {
          nodes: [
            nodeStatus(
              'node-1',
              call.query.get('top') === 'true' ? { top: [{ scope: 'user', key: 'alice', requests: 42, queued: 1 }] } : {},
            ),
          ],
          unanswered: [],
        }),
    });
    render(<ThrottleStatusPanel />);
    await screen.findByRole('table', { name: 'Throttling on each node' });
    expect(screen.queryByText('Busiest keys')).toBeNull();
    fireEvent.click(screen.getByRole('switch', { name: /Show the busiest keys/ }));
    const top = within(await screen.findByRole('table', { name: 'Busiest keys on node-1' }));
    expect(top.getByText('alice')).toBeDefined();
    expect(top.getByText('42')).toBeDefined();
    expect(api.callsTo('GET', '/throttling/status').at(-1)?.query.get('top')).toBe('true');
  });

  it('says so to whoever may not read it', async () => {
    signedIn({ 'GET /throttling/status': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<ThrottleStatusPanel />);
    expect(await screen.findByText(/You may not read the status of throttling/)).toBeDefined();
  });
});

describe('the words and numbers of throttling', () => {
  it.each([
    ['1.5', 1500],
    ['', 0],
    ['0.001', 1],
    ['0.0005', 1],
    ['0', 0],
    [' 2 ', 2000],
  ])('reads %j requests a second as %d thousandths', (text, milli) => {
    expect(milliOf(text)).toBe(milli);
  });

  it.each(['-1', 'fast', 'Infinity'])('refuses %j', (text) => {
    expect(() => milliOf(text)).toThrow(RATE_RULE);
  });

  it.each(['0.0004', '0.0001', '1e-9'])('refuses %j, which would round to no limit', (text) => {
    expect(() => milliOf(text)).toThrow(RATE_SMALLEST);
  });

  it('says rates and limits', () => {
    expect(rateText(500)).toBe('0.5');
    expect(limitWords({ rate_milli: 0 })).toBe('No limit');
    expect(limitWords({ rate_milli: 1000 })).toBe('1 request a second');
    expect(limitWords({ rate_milli: 4000, burst: 8 })).toBe('4 requests a second, bursts of 8');
  });
});
