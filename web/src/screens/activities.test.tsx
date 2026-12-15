import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import type { Activity } from '../api/client';
import { NoticesProvider } from '../notices/NoticesProvider';
import { fakeApi, json, problem } from '../test/fakeApi';
import { ActivitiesScreen } from './ActivitiesScreen';

// Settings › Platform › Activities (PLAN Goal AG): every node's background
// work with who started it, its threads and connections, each node's load,
// and the kill switch where the server says the caller may use it.

function activity(id: string, more: Partial<Activity> = {}): Activity {
  return {
    id,
    node: 'node-1',
    kind: 'delete-all',
    bucket: 'photos',
    initiator: { user: 'alice', via: 'console' },
    state: 'running',
    created_at: '2026-12-13T10:00:00Z',
    total: -1,
    listed: 2000,
    deleted: 1200,
    failed: 3,
    skipped: 0,
    refusals: [{ reason: 'the object is locked', count: 3 }],
    threads: 12,
    connections: 9,
    bytes: 0,
    bytes_total: -1,
    may_cancel: true,
    ...more,
  };
}

const RUNNING = activity('a-running');
const BY_KEY = activity('a-key', {
  kind: 'delete-keys',
  bucket: 'docs',
  initiator: { user: 'bob', access_key_id: 'AKBOB', via: 'api-key' },
  total: 40,
  listed: 40,
  deleted: 10,
  failed: 0,
  refusals: [],
  threads: 2,
  connections: 2,
  node: 'node-2',
  may_cancel: false,
});
const FINISHED = activity('a-done', {
  state: 'cancelled',
  initiator: { access_key_id: 'ROOTKEY', via: 'root' },
  prefix: '2024/',
  total: 50,
  listed: 50,
  deleted: 20,
  failed: 0,
  skipped: 30,
  refusals: [],
  threads: 0,
  connections: 0,
  stop_reason: 'stopped by root',
  may_cancel: false,
});

function list(activities: Activity[]) {
  return {
    nodes: [
      { node: 'node-1', uploads: 2, downloads: 1, budget: 22, max: 32, threads: 12, connections: 9 },
      { node: 'node-2', uploads: 0, downloads: 0, budget: 32, max: 32, threads: 2, connections: 2 },
    ],
    unreachable: ['node-3'],
    activities,
  };
}

function rows(table: HTMLElement) {
  return within(table).getAllByRole('row').slice(1);
}

const UPLOAD = activity('a-upload', {
  kind: 'upload',
  bucket: 'media',
  initiator: { user: 'carol', via: 'console' },
  total: -1,
  listed: 0,
  deleted: 0,
  failed: 0,
  refusals: [],
  threads: 1,
  connections: 1,
  bytes: 1048576,
  bytes_total: 4194304,
});
const SCRUB = activity('a-scrub', {
  kind: 'scrub',
  bucket: '',
  initiator: { via: 'service', service: 'scrub' },
  total: -1,
  listed: 120,
  deleted: 119,
  failed: 1,
  refusals: [{ reason: 'failed', count: 1 }],
  threads: 1,
  connections: 1,
  bytes: 2048,
  may_cancel: true,
});

describe('the Activities page', () => {
  it('says of a stored deletion that it resumes, and that one whose node is silent waits to be resumed', async () => {
    const stored = activity('a-stored', { durable: true });
    const orphan = activity('a-orphan', { durable: true, node: 'node-3', threads: 0, connections: 0 });
    fakeApi({ 'GET /activities': () => json(200, list([stored, orphan])) });
    render(
      <NoticesProvider>
        <ActivitiesScreen />
      </NoticesProvider>,
    );
    const running = within(await screen.findByRole('region', { name: 'Running' }));
    const [first, second] = rows(running.getByRole('table'));
    expect(first?.querySelector('[data-label="State"]')?.textContent).toBe('RunningResumes if its node stops');
    expect(second?.querySelector('[data-label="State"]')?.textContent).toBe('RunningWaiting to be resumed');
  });

  it("shows uploads by their bytes and the node's own work by the objects it dealt with", async () => {
    fakeApi({ 'GET /activities': () => json(200, list([UPLOAD, SCRUB])) });
    render(
      <NoticesProvider>
        <ActivitiesScreen />
      </NoticesProvider>,
    );
    const running = within(await screen.findByRole('region', { name: 'Running' }));
    const [upload, scrub] = rows(running.getByRole('table'));
    const text = (row: HTMLElement | undefined, label: string) =>
      (row as HTMLElement).querySelector(`[data-label="${label}"]`)?.textContent ?? '';
    expect(text(upload, 'Activity')).toBe('Upload in media');
    expect(text(upload, 'Started by')).toBe('carolconsole');
    expect(text(upload, 'Progress')).toContain('1.0 MiB of 4.0 MiB');
    expect(text(scrub, 'Activity')).toBe('Scrub');
    expect(text(scrub, 'Started by')).toBe('the nodescrub');
    expect(text(scrub, 'Progress')).toContain('119 objects dealt with · 1 failed');
    expect(within(scrub as HTMLElement).getByRole('button', { name: 'Kill' })).toBeDefined();
    expect(screen.getByLabelText('Progress of Scrub of every bucket').getAttribute('value')).toBeNull();
    // A browser without Background Fetch is told to keep its tab open while it uploads.
    expect(screen.getByRole('note').textContent).toContain('keep the tab open until your uploads are over');
  });

  it('names the work of name transformations, counts what it dealt with, and says what it skipped in words', async () => {
    const copying = activity('a-transform', {
      kind: 'transform',
      bucket: 'photos',
      initiator: { via: 'service', service: 'transform' },
      deleted: 40,
      failed: 2,
      refusals: [
        { reason: 'no_match', count: 5 },
        { reason: 'quota', count: 1 },
        { reason: 'something_new', count: 3 },
      ],
    });
    const run = activity('a-run', {
      kind: 'transform-run',
      bucket: 'photos',
      prefix: 'incoming/',
      deleted: 7,
      failed: 1,
      copied: 4,
      already: 1,
      refusals: [{ reason: 'owner_gone', count: 2 }],
    });
    const older = activity('a-older-run', { kind: 'transform-run', bucket: 'docs', deleted: 3, failed: 0, refusals: [] });
    fakeApi({ 'GET /activities': () => json(200, list([copying, run, older])) });
    render(
      <NoticesProvider>
        <ActivitiesScreen />
      </NoticesProvider>,
    );
    const running = within(await screen.findByRole('region', { name: 'Running' }));
    const [first, second, third] = rows(running.getByRole('table'));
    const text = (row: HTMLElement | undefined, label: string) =>
      (row as HTMLElement).querySelector(`[data-label="${label}"]`)?.textContent ?? '';
    expect(text(first, 'Activity')).toBe('Transformation in photos');
    expect(text(first, 'Progress')).toContain('Dealt with: 40 · 2 failed');
    expect(text(first, 'Progress')).toContain(
      'Skipped: no enabled rule fits the name (5); the target bucket has no room left under its quota (1); something_new (3)',
    );
    expect(text(second, 'Activity')).toBe('Transformation run in photos under incoming/');
    expect(text(second, 'Progress')).toContain('Copied: 4 · copied before: 1 · dealt with: 7 · 1 failed');
    // From a node of an older release, which does not count copies: 0.
    expect(text(third, 'Progress')).toContain('Copied: 0 · copied before: 0 · dealt with: 3');
    expect(text(second, 'Progress')).toContain(
      'Skipped: the owner of the rules no longer has the access they set them with (2)',
    );
    expect(text(second, 'Progress')).not.toContain('deleted');
  });

  it('shows who started each activity, how far it is, its threads and connections, and each node\'s load', async () => {
    fakeApi({ 'GET /activities': () => json(200, list([RUNNING, BY_KEY, FINISHED])) });
    render(
      <NoticesProvider>
        <ActivitiesScreen />
      </NoticesProvider>,
    );
    expect(await screen.findByRole('heading', { name: 'Activities', level: 1 })).toBeDefined();
    const running = within(await screen.findByRole('region', { name: 'Running' }));
    const [first, second] = rows(running.getByRole('table'));
    const cells = (row: HTMLElement | undefined) =>
      Object.fromEntries(
        within(row as HTMLElement)
          .getAllByRole('cell')
          .map((cell) => [cell.getAttribute('data-label'), cell.textContent]),
      );
    expect(cells(first)).toMatchObject({
      Activity: 'Delete all in photos',
      'Started by': 'aliceconsole',
      Node: 'node-1',
      Threads: '12',
      Connections: '9',
      State: 'Running',
    });
    expect(cells(first).Progress).toContain('1 200 deleted · 3 not deleted · of at least 2 000');
    expect(cells(first).Progress).toContain('the object is locked (3)');
    expect(cells(second)).toMatchObject({ 'Started by': 'bobAPI key AKBOB', Node: 'node-2', Threads: '2', Connections: '2' });
    // The kill switch is where the server says the caller may stop it, and nowhere else.
    expect(within(first as HTMLElement).getByRole('button', { name: 'Kill' })).toBeDefined();
    expect(within(second as HTMLElement).queryByRole('button', { name: 'Kill' })).toBeNull();

    const finished = within(screen.getByRole('region', { name: 'Finished' }));
    const [done] = rows(finished.getByRole('table'));
    expect(cells(done)).toMatchObject({ Activity: 'Delete all in photos under 2024/', 'Started by': 'rootroot key ROOTKEY' });
    expect(cells(done).State).toBe('Stoppedstopped by root');
    expect(cells(done).Progress).toContain('20 deleted · 30 not begun · of 50');

    const nodes = within(screen.getByRole('table', { name: 'The load of each node' }));
    expect(nodes.getByText('22', { exact: false })).toBeDefined();
    const [one, , three] = rows(screen.getByRole('table', { name: 'The load of each node' }));
    expect(one?.textContent).toBe('node-12112 of 22 (most 32)9');
    expect(three?.textContent).toContain('Did not answer');
  });

  it('kills an activity after asking, and shows it as it then stands', async () => {
    let state: Activity[] = [RUNNING];
    const api = fakeApi({
      'GET /activities': () => json(200, list(state)),
      'POST /activities/a-running/cancel': () => {
        state = [{ ...RUNNING, state: 'cancelling', may_cancel: false }];
        return json(202, state[0]);
      },
    });
    render(
      <NoticesProvider>
        <ActivitiesScreen />
      </NoticesProvider>,
    );
    const running = within(await screen.findByRole('region', { name: 'Running' }));
    fireEvent.click(running.getByRole('button', { name: 'Kill' }));
    // It asks first: nothing is sent yet.
    const question = running.getByRole('group', { name: 'Stop Delete all in photos? What is not deleted yet stays.' });
    expect(api.callsTo('POST', '/activities/a-running/cancel')).toHaveLength(0);
    fireEvent.click(within(question).getByRole('button', { name: 'Yes, kill' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/activities/a-running/cancel')).toHaveLength(1);
    });
    await waitFor(() => {
      expect(running.getByText('Stopping')).toBeDefined();
    });
    expect(running.queryByRole('button', { name: 'Kill' })).toBeNull();
  });

  it('says why when the activities cannot be read, and that nothing runs when nothing does', async () => {
    let fail = true;
    fakeApi({
      'GET /activities': () => (fail ? problem(403, 'Access denied') : json(200, list([]))),
    });
    render(
      <NoticesProvider>
        <ActivitiesScreen />
      </NoticesProvider>,
    );
    expect((await screen.findByRole('alert')).textContent).toContain('Access denied');
    fail = false;
    fireEvent.click(screen.getByRole('button', { name: 'Reload' }));
    expect(await screen.findByText('Nothing is running.')).toBeDefined();
    expect(screen.getByText('Nothing has finished in the last day.')).toBeDefined();
  });
});
