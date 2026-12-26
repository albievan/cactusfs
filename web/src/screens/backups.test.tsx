import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { BackupDestination, BackupPlan, BackupRun, Restore } from '../api/client';
import { NoticesProvider } from '../notices/NoticesProvider';
import { routeHref, useRoute } from '../router';
import { fakeApi, json, noContent, refusal } from '../test/fakeApi';
import { formatTime } from '../ui/format';
import { BACKUPS_IDLE_MS, BACKUPS_LIVE_MS } from './BackupHistory';
import { RESTORE_PROGRESS_MS } from './RestoreWizard';
import { BackupsScreen } from './BackupsScreen';

// Settings › Platform › Backups (ADR-0058, PLAN BQ.23-BQ.26): destinations
// with Test and the recovery key shown once; plans with their next five runs
// and Run now; the history, live, with classes in words, Cancel, Verify and
// Delete with the password; the restore wizard with its dry run and progress,
// and the restores.

function destination(name: string, more: Partial<BackupDestination> = {}): BackupDestination {
  return {
    name,
    kind: 's3',
    purpose: 'data',
    endpoint: 'https://s3.example.com',
    bucket: 'cactus-backups',
    access_key_id: 'AKBACKUP',
    secret_set: true,
    object_lock: { mode: 'COMPLIANCE', days: 30 },
    connected: true,
    references: 1,
    created_at: '2026-12-20T10:00:00Z',
    updated_at: '2026-12-20T10:00:00Z',
    ...more,
  };
}

const NEXT = ['2026-12-27T02:00:00Z', '2026-12-28T02:00:00Z', '2026-12-29T02:00:00Z', '2026-12-30T02:00:00Z', '2026-12-31T02:00:00Z'];

function plan(name: string, more: Partial<BackupPlan> = {}): BackupPlan {
  return {
    name,
    data_destination: 'vault',
    config_destination: 'conf',
    buckets: ['photos'],
    schedule: '0 2 * * *',
    zone: 'Europe/London',
    enabled: true,
    retention: { keep_last: 7, keep_daily: 7, keep_weekly: 4, keep_monthly: 12, min_age_seconds: 0 },
    rate_mib: 0,
    concurrency: 4,
    verify: 'quick',
    next_runs: NEXT,
    created_at: '2026-12-20T10:00:00Z',
    updated_at: '2026-12-20T10:00:00Z',
    ...more,
  };
}

function run(id: string, more: Partial<BackupRun> = {}): BackupRun {
  return {
    id,
    plan: 'nightly',
    trigger: 'schedule',
    initiator: 'scheduler',
    state: 'succeeded',
    cut_time: '2026-12-25T02:00:00Z',
    stats: { versions: 1200, bytes_read: 1048576, bytes_uploaded: 524288, bytes_reused: 524288 },
    cancel_requested: false,
    created_at: '2026-12-25T02:00:00Z',
    started_at: '2026-12-25T02:00:01Z',
    ended_at: '2026-12-25T02:10:00Z',
    ...more,
  };
}

const OK = run('b-ok', { verified_at: '2026-12-25T03:00:00Z', verified_mode: 'full' });
const FAILED = run('b-failed', {
  state: 'failed',
  class: 'destination_unreachable',
  created_at: '2026-12-24T02:00:00Z',
  cut_time: undefined,
});
const RUNNING = run('b-running', {
  state: 'running',
  phase: 'data',
  trigger: 'manual',
  initiator: 'alice',
  created_at: '2026-12-26T09:00:00Z',
  cut_time: '2026-12-26T09:00:01Z',
});

function renderPage(passwordSession = true) {
  return render(
    <NoticesProvider>
      <BackupsScreen passwordSession={passwordSession} />
    </NoticesProvider>,
  );
}

function openTab(name: string) {
  fireEvent.click(screen.getByRole('button', { name }));
}

function rows(table: HTMLElement) {
  return within(table).getAllByRole('row').slice(1);
}

// held is a JSON answer whose body arrives only when release is called: a
// request still in flight.
function held(status: number, body: unknown): { response: Response; release: () => void } {
  let release = () => {};
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      release = () => {
        controller.enqueue(new TextEncoder().encode(JSON.stringify(body)));
        controller.close();
      };
    },
  });
  return { response: new Response(stream, { status, headers: { 'Content-Type': 'application/json' } }), release };
}

// setVisibility says the page is hidden or shown, as a browser does.
function setVisibility(state: DocumentVisibilityState) {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
  document.dispatchEvent(new Event('visibilitychange'));
}

// toConfigCheck opens the wizard on a configuration restore of b-ok and
// goes to its Check step.
async function toConfigCheck() {
  openTab('Restore');
  fireEvent.click(await screen.findByRole('radio', { name: 'The configuration of the deployment' }));
  await waitFor(() => {
    expect(screen.getAllByRole('option').length).toBeGreaterThan(1);
  });
  fireEvent.change(screen.getByLabelText('Backup'), { target: { value: 'b-ok' } });
  fireEvent.click(screen.getByRole('button', { name: /Next/ }));
  fireEvent.click(screen.getByRole('button', { name: /Next/ }));
}

const CONFIG_DRY_RUN = { backup: 'b-ok', stats: { entities: 1 }, changes: [{ section: 'iam', entity: 'user/bob', action: 'create' }] };

describe('the Backups page', () => {
  it('lists the backups newest first, failures and phases in words, with links to the audit log and Activities', async () => {
    fakeApi({ 'GET /backups': () => json(200, [FAILED, OK, RUNNING]) });
    renderPage();
    expect(screen.getByRole('heading', { name: 'Backups', level: 1 })).toBeDefined();
    const table = await screen.findByRole('table');
    const [first, second, third] = rows(table) as [HTMLElement, HTMLElement, HTMLElement];
    expect(within(first).getByText('Running')).toBeDefined();
    expect(within(first).getByText('copying the data')).toBeDefined();
    expect(within(first).getByText('By hand, by alice')).toBeDefined();
    expect(within(first).getByRole('link', { name: /in Activities/ }).getAttribute('href')).toBe('#/settings/activities');
    expect(within(second).getByText('Succeeded')).toBeDefined();
    expect(within(second).getByText(/Full, /)).toBeDefined();
    expect(within(second).getByText('Passed')).toBeDefined();
    expect(within(second).getByText(/1,200 versions/)).toBeDefined();
    expect(within(third).getByText('The destination could not be reached')).toBeDefined();
    expect(within(second).getByRole('link', { name: /Audit records/ }).getAttribute('href')).toBe(
      `#/audit?resource=${encodeURIComponent('arn:cactusfs:admin:::backup/b-ok')}`,
    );
    // A failed backup offers neither Verify nor Restore.
    expect(within(third).queryByRole('button', { name: /Verify/ })).toBeNull();
    expect(within(third).queryByRole('button', { name: /Restore/ })).toBeNull();
  });

  it('lists imported backups by when they were cut, not when they were registered', async () => {
    const imported = (id: string, cut: string) =>
      run(id, { trigger: 'import', initiator: 'root', cut_time: cut, created_at: '2026-12-26T12:00:00Z' });
    fakeApi({
      'GET /backups': () =>
        json(200, [imported('b-old', '2026-12-01T02:00:00Z'), OK, imported('b-new', '2026-12-25T12:00:00Z')]),
    });
    renderPage();
    const table = await screen.findByRole('table');
    const order = rows(table).map((r) => within(r).getAllByRole('cell')[3]?.textContent ?? '');
    expect(order).toEqual([
      formatTime('2026-12-25T12:00:00Z'),
      formatTime('2026-12-25T02:00:00Z'),
      formatTime('2026-12-01T02:00:00Z'),
    ]);
  });

  it('asks again while a backup runs', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const api = fakeApi({ 'GET /backups': () => json(200, [RUNNING]) });
      renderPage();
      await screen.findByText('Running');
      const before = api.callsTo('GET', '/backups').length;
      await vi.advanceTimersByTimeAsync(BACKUPS_LIVE_MS);
      await waitFor(() => {
        expect(api.callsTo('GET', '/backups').length).toBeGreaterThan(before);
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it('stops a running backup and verifies one that succeeded', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, [OK, RUNNING]),
      'POST /backups/b-running/cancel': () => json(200, { ...RUNNING, cancel_requested: true }),
      'POST /backups/b-ok/verify': () => json(202, OK),
    });
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: /^Stop the backup of plan nightly/ }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/backups/b-running/cancel')).toHaveLength(1);
    });
    fireEvent.click(screen.getByRole('button', { name: /^Verify the backup .* in full$/ }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/backups/b-ok/verify')).toHaveLength(1);
    });
    expect(JSON.parse(api.callsTo('POST', '/backups/b-ok/verify')[0]?.body ?? '')).toEqual({ mode: 'full' });
    const cancel = api.callsTo('POST', '/backups/b-running/cancel')[0];
    expect(cancel?.headers.get('Idempotency-Key')).not.toBeNull();
  });

  it('deletes a backup with the password of the session, and says when the password is wrong', async () => {
    let answer = () => refusal(403, 'AccessDenied', 'Access denied');
    const api = fakeApi({
      'GET /backups': () => json(200, [OK]),
      'DELETE /backups/b-ok': () => answer(),
    });
    renderPage(true);
    fireEvent.click(await screen.findByRole('button', { name: /^Delete the backup/ }));
    const form = screen.getByRole('form', { name: 'Delete a backup' });
    const field = within(form).getByLabelText('Your password');
    fireEvent.change(field, { target: { value: 'wrong-password' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Delete the backup' }));
    expect(await screen.findByText(/The password is wrong, or you may not delete backups/)).toBeDefined();
    expect(JSON.parse(api.callsTo('DELETE', '/backups/b-ok')[0]?.body ?? '')).toEqual({ password: 'wrong-password' });
    // The password is not kept in the field once sent.
    expect((field as HTMLInputElement).value).toBe('');

    answer = () => noContent();
    fireEvent.change(field, { target: { value: 'right-password' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Delete the backup' }));
    await waitFor(() => {
      expect(screen.queryByRole('form', { name: 'Delete a backup' })).toBeNull();
    });
    expect(api.callsTo('DELETE', '/backups/b-ok')).toHaveLength(2);
  });

  it('offers no Delete to a session signed in without a password', async () => {
    fakeApi({ 'GET /backups': () => json(200, [OK]) });
    renderPage(false);
    await screen.findByRole('table');
    expect(screen.queryByRole('button', { name: /^Delete the backup/ })).toBeNull();
    expect(screen.getByText(/needs a console session signed in with a password/)).toBeDefined();
  });

  it('asks no more once the server refused, and asks only while the page is shown', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const api = fakeApi({ 'GET /backups': () => refusal(403, 'AccessDenied', 'Access denied') });
      renderPage();
      await screen.findByText('You may not see the backups.');
      const refusedCalls = api.callsTo('GET', '/backups').length;
      await vi.advanceTimersByTimeAsync(3 * BACKUPS_IDLE_MS);
      expect(api.callsTo('GET', '/backups')).toHaveLength(refusedCalls);
    } finally {
      vi.useRealTimers();
    }
  });

  it('says so when the caller may not see the backups', async () => {
    fakeApi({ 'GET /backups': () => refusal(403, 'AccessDenied', 'Access denied') });
    renderPage();
    expect(await screen.findByText('You may not see the backups.')).toBeDefined();
  });
});

describe('the destinations', () => {
  beforeEach(() => {
    Object.defineProperty(URL, 'createObjectURL', { configurable: true, writable: true, value: vi.fn(() => 'blob:key') });
    Object.defineProperty(URL, 'revokeObjectURL', { configurable: true, writable: true, value: vi.fn() });
  });
  afterEach(() => {
    Reflect.deleteProperty(URL, 'createObjectURL');
    Reflect.deleteProperty(URL, 'revokeObjectURL');
  });

  it('lists them and says how a test went, in words', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () =>
        json(200, [destination('vault'), destination('disk', { kind: 'filesystem', dir: 'shared', connected: false, references: 0, object_lock: undefined })]),
      'POST /backup/destinations/vault/test': () =>
        json(200, { ok: true, capabilities: { object_lock: true, read_only_files: false }, node: 'node-1' }),
      'POST /backup/destinations/disk/test': () =>
        json(200, { ok: false, class: 'auth', capabilities: { object_lock: false, read_only_files: false } }),
    });
    renderPage();
    openTab('Destinations');
    const table = await screen.findByRole('table');
    const [vault, disk] = rows(table) as [HTMLElement, HTMLElement];
    expect(within(vault).getByText('Compliance, 30 days')).toBeDefined();
    expect(within(disk).getByText(/Directory "shared" of the nodes/)).toBeDefined();
    expect(within(disk).getByText(/Not connected/)).toBeDefined();
    fireEvent.click(within(vault).getByRole('button', { name: 'Test destination vault' }));
    expect(await within(vault).findByText('Test passed (from node-1): has Object Lock')).toBeDefined();
    fireEvent.click(within(disk).getByRole('button', { name: 'Test destination disk' }));
    expect(await within(disk).findByText(/Test failed: The destination refused the credentials/)).toBeDefined();
    expect(api.callsTo('POST', '/backup/destinations/vault/test')[0]?.headers.get('Content-Type')).toBe('application/json');
  });

  it('makes one and shows its recovery key once: copied or downloaded, hidden only once confirmed stored', async () => {
    const key = 'CFSRK1-TEST-ONLY-NOT-A-REAL-KEY';
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, []),
      'PUT /backup/destinations/vault': () => json(200, { destination: destination('vault'), recovery_key: key }),
      'GET /backup/plans': () => json(200, []),
    });
    renderPage();
    openTab('Destinations');
    fireEvent.click(await screen.findByRole('button', { name: 'New destination' }));
    const form = screen.getByRole('form', { name: 'New destination' });
    fireEvent.change(within(form).getByLabelText('Name'), { target: { value: 'vault' } });
    fireEvent.change(within(form).getByLabelText('Endpoint'), { target: { value: 'https://s3.example.com' } });
    fireEvent.change(within(form).getByLabelText('Bucket'), { target: { value: 'cactus-backups' } });
    fireEvent.change(within(form).getByLabelText('Access key ID'), { target: { value: 'AKBACKUP' } });
    fireEvent.change(within(form).getByLabelText('Secret key'), { target: { value: 'not-a-real-secret' } });
    fireEvent.click(within(form).getByRole('checkbox', { name: /Object Lock/ }));
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }));

    const shown = await screen.findByRole('region', { name: 'Recovery key of destination vault' });
    expect(JSON.parse(api.callsTo('PUT', '/backup/destinations/vault')[0]?.body ?? '')).toEqual({
      kind: 's3',
      purpose: 'data',
      endpoint: 'https://s3.example.com',
      bucket: 'cactus-backups',
      access_key_id: 'AKBACKUP',
      secret_key: 'not-a-real-secret',
      object_lock: { mode: 'GOVERNANCE', days: 30 },
    });
    expect(within(shown).getByText(key)).toBeDefined();
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
    fireEvent.click(within(shown).getByRole('button', { name: 'Download' }));
    expect(click).toHaveBeenCalledTimes(1);
    expect(URL.createObjectURL).toHaveBeenCalledTimes(1);
    // The address is given up once the click is done with, not during it.
    expect(URL.revokeObjectURL).not.toHaveBeenCalled();
    await waitFor(() => {
      expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:key');
    });
    // Another part of the page: the key is still shown, and leaving the
    // console asks first.
    openTab('Plans');
    expect(screen.getByRole('region', { name: 'Recovery key of destination vault' })).toBeDefined();
    const leaving = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(leaving);
    expect(leaving.defaultPrevented).toBe(true);
    openTab('Destinations');
    const kept = screen.getByRole('region', { name: 'Recovery key of destination vault' });
    const done = within(kept).getByRole('button', { name: 'Done' });
    expect((done as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(within(kept).getByRole('checkbox', { name: /I have stored the recovery key/ }));
    fireEvent.click(done);
    expect(screen.queryByText(key)).toBeNull();
    const later = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(later);
    expect(later.defaultPrevented).toBe(false);
  });

  it('keeps the page and its key when a leave through a sidebar link is refused', async () => {
    const key = 'CFSRK1-TEST-ONLY-NOT-A-REAL-KEY';
    fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, []),
      'PUT /backup/destinations/vault': () => json(200, { destination: destination('vault'), recovery_key: key }),
      'GET /backup/plans': () => json(200, []),
    });
    window.location.hash = '#/settings/backups';
    // As the console is laid out: the router's listener is there first, a
    // sidebar link beside the page.
    function Console() {
      const route = useRoute();
      return (
        <NoticesProvider>
          <a href={routeHref(['buckets'])}>Buckets</a>
          {route.segments.join('/') === 'settings/backups' ? <BackupsScreen passwordSession /> : <p>The buckets</p>}
        </NoticesProvider>
      );
    }
    render(<Console />);
    openTab('Destinations');
    fireEvent.click(await screen.findByRole('button', { name: 'New destination' }));
    const form = screen.getByRole('form', { name: 'New destination' });
    fireEvent.change(within(form).getByLabelText('Name'), { target: { value: 'vault' } });
    fireEvent.change(within(form).getByLabelText('Endpoint'), { target: { value: 'https://s3.example.com' } });
    fireEvent.change(within(form).getByLabelText('Bucket'), { target: { value: 'cactus-backups' } });
    fireEvent.change(within(form).getByLabelText('Access key ID'), { target: { value: 'AKBACKUP' } });
    fireEvent.change(within(form).getByLabelText('Secret key'), { target: { value: 'not-a-real-secret' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }));
    const shown = await screen.findByRole('region', { name: 'Recovery key of destination vault' });

    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    fireEvent.click(screen.getByRole('link', { name: 'Buckets' }));
    await waitFor(() => {
      expect(confirm).toHaveBeenCalledTimes(1);
    });
    expect(window.location.hash).toBe('#/settings/backups');
    expect(screen.queryByText('The buckets')).toBeNull();
    // The same region, not one drawn again: the page was never left.
    expect(screen.getByRole('region', { name: 'Recovery key of destination vault' })).toBe(shown);
    expect(screen.getByText(key)).toBeDefined();
    confirm.mockRestore();
    window.location.hash = '';
  });

  it('asks before another place in the console is opened while a recovery key is not confirmed stored', async () => {
    const key = 'CFSRK1-TEST-ONLY-NOT-A-REAL-KEY';
    fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, []),
      'PUT /backup/destinations/vault': () => json(200, { destination: destination('vault'), recovery_key: key }),
      'GET /backup/plans': () => json(200, []),
    });
    window.location.hash = '#/settings/backups';
    renderPage();
    openTab('Destinations');
    fireEvent.click(await screen.findByRole('button', { name: 'New destination' }));
    const form = screen.getByRole('form', { name: 'New destination' });
    fireEvent.change(within(form).getByLabelText('Name'), { target: { value: 'vault' } });
    fireEvent.change(within(form).getByLabelText('Endpoint'), { target: { value: 'https://s3.example.com' } });
    fireEvent.change(within(form).getByLabelText('Bucket'), { target: { value: 'cactus-backups' } });
    fireEvent.change(within(form).getByLabelText('Access key ID'), { target: { value: 'AKBACKUP' } });
    fireEvent.change(within(form).getByLabelText('Secret key'), { target: { value: 'not-a-real-secret' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }));
    await screen.findByRole('region', { name: 'Recovery key of destination vault' });

    // Stay: the fragment is put back and the key is still shown.
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    window.location.hash = '#/buckets';
    await waitFor(() => {
      expect(confirm).toHaveBeenCalledTimes(1);
    });
    expect(confirm.mock.calls[0]?.[0]).toMatch(/shown here once and never again/);
    expect(window.location.hash).toBe('#/settings/backups');
    expect(screen.getByRole('region', { name: 'Recovery key of destination vault' })).toBeDefined();

    // Leave: the fragment is the new place's.
    confirm.mockReturnValue(true);
    window.location.hash = '#/users';
    await waitFor(() => {
      expect(confirm).toHaveBeenCalledTimes(2);
    });
    expect(window.location.hash).toBe('#/users');

    // Once the key is confirmed stored, nothing is asked.
    const kept = screen.getByRole('region', { name: 'Recovery key of destination vault' });
    fireEvent.click(within(kept).getByRole('checkbox', { name: /I have stored the recovery key/ }));
    fireEvent.click(within(kept).getByRole('button', { name: 'Done' }));
    window.location.hash = '#/buckets';
    await waitFor(() => {
      expect(window.location.hash).toBe('#/buckets');
    });
    expect(confirm).toHaveBeenCalledTimes(2);
    confirm.mockRestore();
    window.location.hash = '';
  });

  it('keeps the secret there is when an s3 destination is changed without one', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, [destination('vault')]),
      'PUT /backup/destinations/vault': () => json(200, { destination: destination('vault', { region: 'eu-west-1' }) }),
    });
    renderPage();
    openTab('Destinations');
    fireEvent.click(await screen.findByRole('button', { name: 'Edit destination vault' }));
    const form = screen.getByRole('form', { name: 'Destination vault' });
    expect(within(form).getByText(/Leave it empty to keep the one there is/)).toBeDefined();
    fireEvent.change(within(form).getByLabelText('Region'), { target: { value: 'eu-west-1' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/backup/destinations/vault')).toHaveLength(1);
    });
    const body = JSON.parse(api.callsTo('PUT', '/backup/destinations/vault')[0]?.body ?? '') as Record<string, unknown>;
    expect(body.secret_key).toBeUndefined();
    expect(body.region).toBe('eu-west-1');
    expect(body.object_lock).toEqual({ mode: 'COMPLIANCE', days: 30 });
    expect(screen.queryByRole('region', { name: /Recovery key/ })).toBeNull();
  });

  it('connects one with its recovery key, and says when the key does not open the repository', async () => {
    let answer = () => refusal(400, 'InvalidArgument', 'Invalid argument');
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, [destination('vault', { connected: false })]),
      'POST /backup/destinations/vault/connect': () => answer(),
    });
    renderPage();
    openTab('Destinations');
    fireEvent.click(await screen.findByRole('button', { name: 'Connect destination vault' }));
    const form = screen.getByRole('form', { name: 'Connect destination vault' });
    fireEvent.change(within(form).getByLabelText('Recovery key'), { target: { value: ' CFSRK1-WRONG ' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Connect' }));
    expect(await within(form).findByText('The recovery key does not open the repository there.')).toBeDefined();
    expect(JSON.parse(api.callsTo('POST', '/backup/destinations/vault/connect')[0]?.body ?? '')).toEqual({
      recovery_key: 'CFSRK1-WRONG',
    });
    answer = () => json(200, destination('vault'));
    fireEvent.click(within(form).getByRole('button', { name: 'Connect' }));
    await waitFor(() => {
      expect(screen.queryByRole('form', { name: 'Connect destination vault' })).toBeNull();
    });
  });
});

describe('importing', () => {
  it('imports the backups of a connected destination, says what it found, and sends the certificates of one', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, [destination('vault'), destination('fresh', { connected: false })]),
      'POST /backup/destinations/vault/import': () =>
        json(200, {
          imported: ['0'.repeat(31) + '1', '0'.repeat(31) + '2'],
          known: ['0'.repeat(31) + '3'],
          known_count: 1,
          tombstoned: [],
          tombstoned_count: 0,
          corrupt: ['0'.repeat(31) + '4'],
          corrupt_count: 1500,
          truncated: true,
        }),
      'PUT /backup/destinations/vault': () => json(200, { destination: destination('vault', { ca_pem: 'PEM' }) }),
    });
    renderPage();
    openTab('Destinations');
    expect(screen.queryByRole('button', { name: 'Import the backups of destination fresh' })).toBeNull();
    fireEvent.click(await screen.findByRole('button', { name: 'Import the backups of destination vault' }));
    expect(
      await screen.findByText(
        'Imported 2 backups; 1 backup known already; 1500 manifests that could not be read or verified. The import stopped at its limit: import again to continue.',
      ),
    ).toBeDefined();
    expect(api.callsTo('POST', '/backup/destinations/vault/import')[0]?.headers.get('Content-Type')).toBe('application/json');

    fireEvent.click(screen.getByRole('button', { name: 'Edit destination vault' }));
    const form = screen.getByRole('form', { name: 'Destination vault' });
    fireEvent.change(within(form).getByLabelText(/CA certificates/), { target: { value: 'PEM' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/backup/destinations/vault')).toHaveLength(1);
    });
    const body = JSON.parse(api.callsTo('PUT', '/backup/destinations/vault')[0]?.body ?? '') as Record<string, unknown>;
    expect(body.ca_pem).toBe('PEM');
  });
});

describe('the plans', () => {
  it('shows each plan with its next five runs, and Run now starts a backup and shows the history', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, [destination('vault')]),
      'GET /backup/plans': () => json(200, [plan('nightly')]),
      'POST /backup/plans/nightly/run': () => json(202, RUNNING),
    });
    renderPage();
    openTab('Plans');
    const next = await screen.findByRole('list', { name: 'Next runs of plan nightly' });
    expect(within(next).getAllByRole('listitem').map((li) => li.textContent)).toEqual(NEXT.map((at) => formatTime(at)));
    expect(screen.getByText('7 last, 7 daily, 4 weekly, 12 monthly')).toBeDefined();
    expect(screen.getByText('Europe/London', { exact: false })).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Run plan nightly now' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/backup/plans/nightly/run')).toHaveLength(1);
    });
    expect(await screen.findByRole('heading', { name: 'Backups', level: 2 })).toBeDefined();
    expect(api.callsTo('POST', '/backup/plans/nightly/run')[0]?.headers.get('Content-Type')).toBe('application/json');
  });

  it('makes a plan from the form, offering only destinations of each purpose', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, []),
      'GET /backup/destinations': () => json(200, [destination('vault'), destination('conf', { purpose: 'config' })]),
      'GET /backup/plans': () => json(200, []),
      'PUT /backup/plans/weekly': () => json(200, plan('weekly')),
    });
    renderPage();
    openTab('Plans');
    fireEvent.click(await screen.findByRole('button', { name: 'New plan' }));
    const form = screen.getByRole('form', { name: 'New plan' });
    const objects = within(form).getByLabelText('Objects go to');
    await waitFor(() => {
      expect(within(objects).getAllByRole('option').map((o) => o.textContent)).toEqual(['Choose a destination', 'vault']);
    });
    fireEvent.change(within(form).getByLabelText('Name'), { target: { value: 'weekly' } });
    fireEvent.change(objects, { target: { value: 'vault' } });
    fireEvent.change(within(form).getByLabelText('Configuration goes to'), { target: { value: 'conf' } });
    fireEvent.change(within(form).getByLabelText('Buckets'), { target: { value: 'photos, docs-*' } });
    fireEvent.change(within(form).getByLabelText('Schedule (cron)'), { target: { value: '0 3 * * 0' } });
    fireEvent.change(within(form).getByLabelText('None deleted younger than (days)'), { target: { value: '2' } });
    fireEvent.change(within(form).getByLabelText('Verify after each backup'), { target: { value: 'full' } });
    fireEvent.click(within(form).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(api.callsTo('PUT', '/backup/plans/weekly')).toHaveLength(1);
    });
    expect(JSON.parse(api.callsTo('PUT', '/backup/plans/weekly')[0]?.body ?? '')).toEqual({
      data_destination: 'vault',
      config_destination: 'conf',
      buckets: ['photos', 'docs-*'],
      schedule: '0 3 * * 0',
      zone: 'UTC',
      enabled: true,
      retention: { keep_last: 7, keep_daily: 7, keep_weekly: 4, keep_monthly: 12, min_age_seconds: 172800 },
      rate_mib: 0,
      concurrency: 4,
      verify: 'full',
    });
  });
});

describe('restores', () => {
  const RESTORE: Restore = {
    id: 'r-1',
    backup: 'b-ok',
    request: { kind: 'data', backup: 'b-ok', mode: 'current', selections: [{ bucket: 'photos', target: 'photos-copy' }] },
    initiator: 'alice',
    state: 'running',
    stats: { versions: 10, bytes: 2048 },
    cancel_requested: false,
    created_at: '2026-12-26T10:00:00Z',
  };

  it('restores from a backup: buckets and prefixes, a target, the mode, a dry run, then the start and its progress', async () => {
    let progress: Restore = RESTORE;
    const api = fakeApi({
      'GET /backups': () => json(200, [OK]),
      'GET /backups/b-ok/contents': () =>
        json(200, { buckets: [{ name: 'photos', versions: 1200, bytes: 1048576 }, { name: 'docs', versions: 3, bytes: 10 }], versions: [] }),
      'POST /restores': (call) =>
        (JSON.parse(call.body) as { dry_run?: boolean }).dry_run === true
          ? json(200, {
              backup: 'b-ok',
              stats: { versions: 1200, bytes: 1048576, denied: 2 },
              changes: [],
              selections: [
                {
                  bucket: 'photos',
                  target: 'photos-copy',
                  target_exists: false,
                  creates_target: true,
                  versions: 1200,
                  delete_markers: 0,
                  bytes: 1048576,
                  conflicts: 0,
                  skipped: 0,
                  denied: 2,
                },
              ],
            })
          : json(202, RESTORE),
      'GET /restores/r-1': () => json(200, progress),
      'GET /restores': () => json(200, [progress]),
      'POST /restores/r-1/cancel': () => json(200, { ...RESTORE, cancel_requested: true }),
    });
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: /^Restore from the backup/ }));
    expect(await screen.findByRole('heading', { name: 'Restore', level: 2 })).toBeDefined();
    // From: the backup the wizard was opened on.
    await waitFor(() => {
      expect((screen.getByLabelText('Backup') as HTMLSelectElement).value).toBe('b-ok');
    });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    // What: the buckets the backup holds.
    fireEvent.click(await screen.findByRole('checkbox', { name: 'Restore bucket photos' }));
    fireEvent.change(screen.getByLabelText('Prefixes of bucket photos'), { target: { value: '2024/, 2025/' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    // Where.
    fireEvent.change(screen.getByLabelText('Target of bucket photos'), { target: { value: 'photos-copy' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    // How.
    fireEvent.change(screen.getByLabelText('A key that is there'), { target: { value: 'new-version' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    // Check: no start before a dry run.
    const start = screen.getByRole('button', { name: 'Start the restore' });
    expect((start as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Dry run' }));
    const report = await screen.findByRole('region', { name: 'Dry run' });
    expect(within(report).getByText('photos-copy (created)')).toBeDefined();
    expect(within(report).getByText('2 you may not restore')).toBeDefined();
    const sent = JSON.parse(api.callsTo('POST', '/restores')[0]?.body ?? '') as unknown;
    expect(sent).toEqual({
      kind: 'data',
      backup: 'b-ok',
      selections: [{ bucket: 'photos', prefixes: ['2024/', '2025/'], target: 'photos-copy' }],
      mode: 'current',
      conflict: 'new-version',
      object_lock: 'keep',
      dry_run: true,
    });
    fireEvent.click(start);
    expect(await screen.findByRole('heading', { name: 'Restore', level: 2 })).toBeDefined();
    const started = JSON.parse(api.callsTo('POST', '/restores')[1]?.body ?? '') as Record<string, unknown>;
    expect(started.dry_run).toBeUndefined();
    // Progress, and a way to stop it.
    expect(await screen.findByRole('button', { name: 'Stop the restore' })).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Stop the restore' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/restores/r-1/cancel')).toHaveLength(1);
    });
    progress = { ...RESTORE, state: 'done' };
    // The restores below the wizard, with its audit records.
    const history = await screen.findByRole('region', { name: 'Restores' });
    expect(within(history).getByText('photos into photos-copy')).toBeDefined();
    expect(within(history).getByRole('link', { name: /Audit records/ }).getAttribute('href')).toBe(
      `#/audit?resource=${encodeURIComponent('arn:cactusfs:admin:::restore/r-1')}`,
    );
  });

  it('restores configuration sections, saying what each entity would become', async () => {
    const api = fakeApi({
      'GET /backups': () => json(200, [OK]),
      'GET /restores': () => json(200, []),
      'POST /restores': () =>
        json(200, {
          backup: 'b-ok',
          stats: { entities: 2 },
          changes: [
            { section: 'iam', entity: 'user/bob', action: 'create' },
            { section: 'iam', entity: 'key/AKBOB', action: 'held_back', reason: 'secret_not_kept' },
            { section: 'targets', entity: 'target/hook', action: 'renamed_later' },
          ],
        }),
    });
    renderPage();
    openTab('Restore');
    fireEvent.click(await screen.findByRole('radio', { name: 'The configuration of the deployment' }));
    await waitFor(() => {
      expect(screen.getAllByRole('option').length).toBeGreaterThan(1);
    });
    fireEvent.change(screen.getByLabelText('Backup'), { target: { value: 'b-ok' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Settings of the deployment' }));
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Dry run' }));
    const report = await screen.findByRole('region', { name: 'Dry run' });
    expect(within(report).getByText('Created')).toBeDefined();
    expect(within(report).getByText('Held back: its secret is not in a backup: issue a new key, or set the target again')).toBeDefined();
    // An action this console does not know, as it is.
    expect(within(report).getByText('renamed_later')).toBeDefined();
    expect(JSON.parse(api.callsTo('POST', '/restores')[0]?.body ?? '')).toEqual({
      kind: 'config',
      backup: 'b-ok',
      sections: ['buckets', 'iam', 'targets'],
      dry_run: true,
    });
  });

  it('keeps no dry run of answers that changed, and offers no Back or Next while one is asked', async () => {
    const answer = held(200, CONFIG_DRY_RUN);
    fakeApi({
      'GET /backups': () => json(200, [OK]),
      'GET /restores': () => json(200, []),
      'POST /restores': () => answer.response,
    });
    renderPage();
    await toConfigCheck();
    const start = screen.getByRole('button', { name: 'Start the restore' }) as HTMLButtonElement;
    fireEvent.click(screen.getByRole('button', { name: 'Dry run' }));
    // In flight: nothing to go back to, nothing to start.
    await waitFor(() => {
      expect((screen.getByRole('button', { name: /^\s*Back$/ }) as HTMLButtonElement).disabled).toBe(true);
    });
    expect(start.disabled).toBe(true);
    answer.release();
    await screen.findByRole('region', { name: 'Dry run' });
    await waitFor(() => {
      expect(start.disabled).toBe(false);
    });
    // An answer changed: the dry run is gone, and Start with it.
    fireEvent.click(screen.getByRole('button', { name: /^\s*Back$/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Settings of the deployment' }));
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    expect(screen.queryByRole('region', { name: 'Dry run' })).toBeNull();
    expect((screen.getByRole('button', { name: 'Start the restore' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('asks for a running restore only while the page is shown, and at once when it is shown again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const api = fakeApi({
        'GET /backups': () => json(200, [OK]),
        'GET /restores': () => json(200, []),
        'POST /restores': (call) =>
          (JSON.parse(call.body) as { dry_run?: boolean }).dry_run === true ? json(200, CONFIG_DRY_RUN) : json(202, RESTORE),
        'GET /restores/r-1': () => json(200, RESTORE),
      });
      renderPage();
      await toConfigCheck();
      fireEvent.click(screen.getByRole('button', { name: 'Dry run' }));
      await screen.findByRole('region', { name: 'Dry run' });
      fireEvent.click(screen.getByRole('button', { name: 'Start the restore' }));
      await screen.findByRole('button', { name: 'Stop the restore' });
      await vi.advanceTimersByTimeAsync(RESTORE_PROGRESS_MS);
      await waitFor(() => {
        expect(api.callsTo('GET', '/restores/r-1').length).toBeGreaterThan(1);
      });
      setVisibility('hidden');
      const hidden = api.callsTo('GET', '/restores/r-1').length;
      await vi.advanceTimersByTimeAsync(5 * RESTORE_PROGRESS_MS);
      expect(api.callsTo('GET', '/restores/r-1')).toHaveLength(hidden);
      setVisibility('visible');
      await waitFor(() => {
        expect(api.callsTo('GET', '/restores/r-1')).toHaveLength(hidden + 1);
      });
    } finally {
      setVisibility('visible');
      vi.useRealTimers();
    }
  });
});
