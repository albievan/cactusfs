import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { CSRF_TOKEN, json, refusal, signedIn, type Call } from '../test/fakeApi';
import {
  DEPTH_BELOW_LEVEL_12,
  DEPTH_RULE,
  NO_LIMIT_BELOW_LEVEL_14,
  SAVED_NO_LIMIT,
  SubBucketSettingsCard,
} from './SubBucketSettings';

/** That a change was sent as every change of a session is: with the CSRF token and an Idempotency-Key of its own. */
function expectSentAsAChange(call: Call | undefined) {
  expect(call?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
  expect(call?.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);
}

function depthField(): HTMLInputElement {
  return screen.getByLabelText('Maximum depth (levels)');
}

function save() {
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
}

describe('Settings › Sub-buckets', () => {
  it('shows the depth the deployment allows, and saves a new one as a change', async () => {
    const api = signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
      'PUT /settings/sub-buckets': (call) => json(200, JSON.parse(call.body) as unknown),
    });
    render(<SubBucketSettingsCard />);

    expect(screen.getByRole('heading', { name: 'Sub-buckets', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });
    // 0 is no limit (ADR-0047).
    expect(depthField().min).toBe('0');
    expect(depthField().max).toBe('15');
    expect(screen.getByRole('button', { name: 'Save' }).getAttribute('title')).toBeTruthy();

    fireEvent.change(depthField(), { target: { value: '4' } });
    save();
    expect(
      await screen.findByText('Saved: sub-buckets may be made at up to 4 levels. Those already deeper stay.'),
    ).toBeDefined();
    const [put] = api.callsTo('PUT', '/settings/sub-buckets');
    expectSentAsAChange(put);
    expect(JSON.parse(put?.body ?? 'null')).toEqual({ max_depth: 4 });
    expect(depthField().value).toBe('4');

    fireEvent.change(depthField(), { target: { value: '6' } });
    save();
    expect(await screen.findByText('Saved: sub-buckets may be made at up to 6 levels.')).toBeDefined();
  });

  it('sends no depth outside 0 to 15, and says the rule', async () => {
    const api = signedIn({ 'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }) });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });

    // 0 is no limit (ADR-0047): it is sent, and tested below.
    for (const typed of ['-1', '16', '2.5', '', 'deep']) {
      fireEvent.change(depthField(), { target: { value: typed } });
      save();
      expect((await screen.findByRole('alert')).textContent).toContain(DEPTH_RULE);
    }
    expect(api.callsTo('PUT', '/settings/sub-buckets')).toHaveLength(0);
  });

  it('says the API refused a depth (400)', async () => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
      'PUT /settings/sub-buckets': () => refusal(400, 'InvalidArgument', 'Invalid argument'),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });
    fireEvent.change(depthField(), { target: { value: '3' } });
    save();
    expect((await screen.findByRole('alert')).textContent).toContain(DEPTH_RULE);
  });

  it('becomes read-only once the API refuses a change with 403 (admin:PutSubBucketSettings)', async () => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 9 }),
      'PUT /settings/sub-buckets': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('9');
    });
    fireEvent.change(depthField(), { target: { value: '3' } });
    save();

    expect(await screen.findByText(/You may not change how deep sub-buckets nest/)).toBeDefined();
    expect(screen.queryByLabelText('Maximum depth (levels)')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    const shown = screen.getByText('Maximum depth').closest('div') as HTMLElement;
    expect(within(shown).getByText('9 levels')).toBeDefined();
  });

  it('stays changeable when a 403 is for the CSRF token', async () => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 9 }),
      'PUT /settings/sub-buckets': () => refusal(403, 'CSRFTokenInvalid', 'CSRF token invalid'),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('9');
    });
    save();
    await screen.findByRole('alert');
    expect(depthField()).toBeDefined();
  });

  it('says, without an alert, that a caller may not read it (403)', async () => {
    signedIn({ 'GET /settings/sub-buckets': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<SubBucketSettingsCard />);
    expect(await screen.findByText('You may not read the settings of sub-buckets.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByLabelText('Maximum depth (levels)')).toBeNull();
  });

  it('says that the deployment is below level 12 (503), where sub-buckets do not nest yet', async () => {
    signedIn({ 'GET /settings/sub-buckets': () => refusal(503, 'Unavailable', 'Service unavailable') });
    render(<SubBucketSettingsCard />);
    expect(await screen.findByText(DEPTH_BELOW_LEVEL_12)).toBeDefined();
    expect(screen.queryByLabelText('Maximum depth (levels)')).toBeNull();
  });

  it('says the same of a change answered 503', async () => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
      'PUT /settings/sub-buckets': () => refusal(503, 'Unavailable', 'Service unavailable'),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });
    save();
    expect((await screen.findByRole('alert')).textContent).toContain(DEPTH_BELOW_LEVEL_12);
  });

  it('offers to ask again when it could not be read otherwise', async () => {
    const api = signedIn({ 'GET /settings/sub-buckets': () => refusal(500, 'InternalError', 'Internal error') });
    render(<SubBucketSettingsCard />);
    fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/sub-buckets')).toHaveLength(2);
    });
  });
});

describe('Settings › Sub-buckets with no limit (ADR-0047, PLAN AP.8)', () => {
  /** What the API answers 0: no limit, said as `unlimited` with `max_depth` 15. */
  const UNLIMITED = { max_depth: 15, unlimited: true };

  function help(): string {
    return document.getElementById(depthField().getAttribute('aria-describedby') ?? '')?.textContent ?? '';
  }

  it('says 0 is no limit under the field', async () => {
    signedIn({ 'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }) });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });
    expect(help()).toContain('0 for no limit; 1 to 15 otherwise; 15 unless set.');
    expect(DEPTH_RULE).toContain('0 for no limit');
  });

  it('saves 0 as a change and says sub-buckets may be made at any depth', async () => {
    const api = signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
      'PUT /settings/sub-buckets': () => json(200, UNLIMITED),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });

    fireEvent.change(depthField(), { target: { value: '0' } });
    save();
    expect(await screen.findByText(SAVED_NO_LIMIT)).toBeDefined();
    expect(SAVED_NO_LIMIT).toBe('Saved: sub-buckets may be made at any depth, a path of up to 959 bytes.');
    const [put] = api.callsTo('PUT', '/settings/sub-buckets');
    expectSentAsAChange(put);
    expect(JSON.parse(put?.body ?? 'null')).toEqual({ max_depth: 0 });
    // Shown as 0 in the field, and as no limit.
    expect(depthField().value).toBe('0');
    expect(screen.getByText('No limit')).toBeDefined();
    expect(help()).toContain('Now no limit');
  });

  it('shows "No limit" when the deployment has none, with 0 in the field', async () => {
    signedIn({ 'GET /settings/sub-buckets': () => json(200, UNLIMITED) });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('0');
    });
    const shown = screen.getByText('Maximum depth').closest('div') as HTMLElement;
    expect(within(shown).getByText('No limit')).toBeDefined();
    expect(help()).toContain('Now no limit: sub-buckets may be made at any depth, a path of up to 959 bytes.');
  });

  it('says those deeper stay when a limit is set where there was none', async () => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, UNLIMITED),
      'PUT /settings/sub-buckets': (call) => json(200, JSON.parse(call.body) as unknown),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('0');
    });
    fireEvent.change(depthField(), { target: { value: '15' } });
    save();
    expect(
      await screen.findByText('Saved: sub-buckets may be made at up to 15 levels. Those already deeper stay.'),
    ).toBeDefined();
    expect(screen.queryByText('No limit')).toBeNull();
  });

  it.each([
    ['503 below metadata level 14', () => refusal(503, 'Unavailable', 'Service unavailable')],
    ['400 from a node of 0.11, which takes 1 to 15 only', () => refusal(400, 'InvalidArgument', 'Invalid argument')],
  ])('says every node must run 0.12.0 when 0 is refused with %s', async (_, answer) => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
      'PUT /settings/sub-buckets': answer,
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('15');
    });
    fireEvent.change(depthField(), { target: { value: '0' } });
    save();
    const alert = (await screen.findByRole('alert')).textContent;
    expect(alert).toContain(NO_LIMIT_BELOW_LEVEL_14);
    expect(NO_LIMIT_BELOW_LEVEL_14).toContain('every node of the deployment runs 0.12.0');
    expect(alert).not.toContain(DEPTH_BELOW_LEVEL_12);
  });

  it('shows "No limit" once it is read-only', async () => {
    signedIn({
      'GET /settings/sub-buckets': () => json(200, UNLIMITED),
      'PUT /settings/sub-buckets': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    render(<SubBucketSettingsCard />);
    await waitFor(() => {
      expect(depthField().value).toBe('0');
    });
    fireEvent.change(depthField(), { target: { value: '3' } });
    save();
    expect(await screen.findByText(/You may not change how deep sub-buckets nest/)).toBeDefined();
    const shown = screen.getByText('Maximum depth').closest('div') as HTMLElement;
    expect(within(shown).getByText('No limit')).toBeDefined();
  });
});
