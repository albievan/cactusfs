import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { App } from '../App';
import { CSRF_TOKEN, json, refusal, signedIn, type Call } from '../test/fakeApi';
import { EmailSharesScreen, SHARES_NEED_LEVEL_16, SHARES_PAGE_SIZE } from './EmailShares';
import { SHARING_BELOW_LEVEL_16, SHARING_RULES, SharingSettingsCard } from './SharingSettings';

// Settings › Sharing and the list of files sent by email (PLAN AT.14, ADR-0051).

const SETTINGS = {
  enabled: true,
  link_ttl_minutes: 60,
  max_object_bytes: 2 * 1024 ** 3,
  max_shares_per_day: 20,
  record_retention_days: 90,
};

function expectSentAsAChange(call: Call | undefined) {
  expect(call?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
  expect(call?.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);
}

function field(label: string): HTMLInputElement {
  return screen.getByLabelText(label);
}

function save() {
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
}

describe('Settings › Sharing', () => {
  it('is a place under Settings', async () => {
    signedIn({ 'GET /settings/sharing': () => json(200, SETTINGS) });
    window.location.hash = '#/settings/sharing';
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Sharing', level: 1 })).toBeDefined();
    const sections = within(screen.getByRole('navigation', { name: 'Sections' }));
    const link = sections.getByRole('link', { name: 'Sharing' });
    expect(link.getAttribute('href')).toBe('#/settings/sharing');
    expect(link.getAttribute('aria-current')).toBe('page');
  });

  it('shows the settings the deployment has, and saves them all as a change', async () => {
    const api = signedIn({
      'GET /settings/sharing': () => json(200, SETTINGS),
      'PUT /settings/sharing': (call) => json(200, JSON.parse(call.body) as unknown),
    });
    render(<SharingSettingsCard />);
    await waitFor(() => {
      expect(field('Link expiry (minutes)').value).toBe('60');
    });
    const toggle = screen.getByRole('switch', { name: 'Allow sending files by email' }) as HTMLInputElement;
    expect(toggle.checked).toBe(true);
    expect(field('Largest file').value).toBe('2');
    expect((screen.getByLabelText('Unit of the largest file') as HTMLSelectElement).value).toBe('GiB');
    expect(field('Files per user a day').value).toBe('20');
    expect(field('Keep records (days)').value).toBe('90');
    expect(field('Link expiry (minutes)').getAttribute('min')).toBe('5');
    expect(field('Link expiry (minutes)').getAttribute('max')).toBe('1440');

    fireEvent.change(field('Link expiry (minutes)'), { target: { value: '1440' } });
    fireEvent.change(field('Largest file'), { target: { value: '512' } });
    fireEvent.change(screen.getByLabelText('Unit of the largest file'), { target: { value: 'MiB' } });
    fireEvent.change(field('Files per user a day'), { target: { value: '5' } });
    fireEvent.change(field('Keep records (days)'), { target: { value: '365' } });
    save();
    expect(
      await screen.findByText('Saved: files of up to 512 MiB can be sent by email; a link works for 24 hours.'),
    ).toBeDefined();
    const [put] = api.callsTo('PUT', '/settings/sharing');
    expectSentAsAChange(put);
    expect(JSON.parse(put?.body ?? 'null')).toEqual({
      enabled: true,
      link_ttl_minutes: 1440,
      max_object_bytes: 512 * 1024 ** 2,
      max_shares_per_day: 5,
      record_retention_days: 365,
    });

    fireEvent.click(toggle);
    save();
    expect(await screen.findByText(/Saved: files cannot be sent by email/)).toBeDefined();
    expect(JSON.parse(api.callsTo('PUT', '/settings/sharing')[1]?.body ?? 'null')).toMatchObject({ enabled: false });
  });

  it('sends the largest file as it was read when it is saved unchanged, though it is shown rounded', async () => {
    const odd = 2 * 1024 ** 3 + 1;
    const api = signedIn({
      'GET /settings/sharing': () => json(200, { ...SETTINGS, max_object_bytes: odd }),
      'PUT /settings/sharing': (call) => json(200, JSON.parse(call.body) as unknown),
    });
    render(<SharingSettingsCard />);
    await waitFor(() => {
      expect(field('Largest file').value).toBe('2');
    });
    save();
    await waitFor(() => {
      expect(api.callsTo('PUT', '/settings/sharing')).toHaveLength(1);
    });
    expect(JSON.parse(api.callsTo('PUT', '/settings/sharing')[0]?.body ?? 'null')).toMatchObject({ max_object_bytes: odd });
  });

  it.each([
    ['Link expiry (minutes)', ''],
    ['Files per user a day', '1.5'],
    ['Keep records (days)', 'many'],
    ['Largest file', '1,5'],
  ])('sends nothing when %s is %j, and says the rules', async (label, typed) => {
    const api = signedIn({ 'GET /settings/sharing': () => json(200, SETTINGS) });
    render(<SharingSettingsCard />);
    await waitFor(() => {
      expect(field('Link expiry (minutes)').value).toBe('60');
    });
    fireEvent.change(field(label), { target: { value: typed } });
    save();
    expect((await screen.findByRole('alert')).textContent).toContain(SHARING_RULES);
    expect(api.callsTo('PUT', '/settings/sharing')).toHaveLength(0);
  });

  it('says the rules when the API refuses a value (400)', async () => {
    signedIn({
      'GET /settings/sharing': () => json(200, SETTINGS),
      'PUT /settings/sharing': () => refusal(400, 'InvalidArgument', 'Invalid request'),
    });
    render(<SharingSettingsCard />);
    await waitFor(() => {
      expect(field('Link expiry (minutes)').value).toBe('60');
    });
    fireEvent.change(field('Link expiry (minutes)'), { target: { value: '4' } });
    save();
    expect((await screen.findByRole('alert')).textContent).toContain(SHARING_RULES);
  });

  it('becomes read-only once the API refuses a change with 403 (admin:PutSharingSettings)', async () => {
    signedIn({
      'GET /settings/sharing': () => json(200, SETTINGS),
      'PUT /settings/sharing': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    render(<SharingSettingsCard />);
    await waitFor(() => {
      expect(field('Link expiry (minutes)').value).toBe('60');
    });
    save();
    expect(await screen.findByText(/You may not change the settings of sharing/)).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.getByText('1 hour')).toBeDefined();
    expect(screen.getByText('2 GiB')).toBeDefined();
  });

  it('says, without an alert, that a caller may not read it (403)', async () => {
    signedIn({ 'GET /settings/sharing': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<SharingSettingsCard />);
    expect(await screen.findByText('You may not read the settings of sharing.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says that the deployment is below level 16 (503)', async () => {
    signedIn({ 'GET /settings/sharing': () => refusal(503, 'ServiceUnavailable', 'Temporarily unavailable') });
    render(<SharingSettingsCard />);
    expect(await screen.findByText(SHARING_BELOW_LEVEL_16)).toBeDefined();
  });
});

/** A share as the API lists it, with what a test changes. */
function shareOf(id: string, more: Record<string, unknown> = {}) {
  return {
    id,
    sender: 'alice',
    sender_email: 'alice@example.com',
    bucket: 'photos',
    key: '2026/report.pdf',
    version_id: 'v1',
    file_name: 'report.pdf',
    archive_name: 'report.pdf.zip',
    size: 2048,
    archive_size: 1024,
    destination_email: 'bob@example.com',
    status: 'sent',
    code_requested_at: '2026-12-20T08:58:00Z',
    created_at: '2026-12-20T09:00:00Z',
    sent_at: '2026-12-20T09:00:05Z',
    expires_at: '2026-12-20T10:00:05Z',
    ...more,
  };
}

describe('Email shares', () => {
  it('is a section of the console', async () => {
    signedIn({ 'GET /email-shares': () => json(200, { shares: [] }) });
    window.location.hash = '#/email-shares';
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Email shares', level: 1 })).toBeDefined();
    const sections = within(screen.getByRole('navigation', { name: 'Sections' }));
    expect(sections.getByRole('link', { name: 'Email shares' }).getAttribute('aria-current')).toBe('page');
    expect(await screen.findByText('No files were sent by email.')).toBeDefined();
  });

  it('lists the shares with every column of the record', async () => {
    const api = signedIn({
      'GET /email-shares': () =>
        json(200, {
          shares: [
            shareOf('s1'),
            shareOf('s2', {
              status: 'downloaded',
              downloaded_at: '2026-12-20T09:30:00Z',
              ended_at: '2026-12-20T09:30:00Z',
              recipient_ip: '203.0.113.7',
            }),
            shareOf('s3', { status: 'voided', void_reason: 'wrong-passwords', otp_failures: 5 }),
            shareOf('s4', { status: 'voided', void_reason: 'source-deleted' }),
          ],
        }),
    });
    render(<EmailSharesScreen />);
    const table = await screen.findByRole('table');
    const headers = within(table)
      .getAllByRole('columnheader')
      .map((header) => header.textContent);
    expect(headers).toEqual([
      'Made',
      'Sender',
      'File',
      'Destination',
      'Status',
      'Size',
      'Code requested',
      'Sent',
      'Expires',
      'Downloaded',
      'Recipient IP',
      'Ended',
      'Actions',
    ]);
    const rows = within(table).getAllByRole('row').slice(1);
    expect(rows).toHaveLength(4);
    const first = within(rows[0] as HTMLElement);
    expect(first.getByText('alice@example.com')).toBeDefined();
    expect(first.getByRole('link', { name: 'photos/2026/report.pdf' }).getAttribute('href')).toBe('#/buckets/photos?prefix=2026%2F');
    expect(first.getByText('Version v1')).toBeDefined();
    expect(first.getByText('Sent')).toBeDefined();
    expect(first.getByText('ZIP 1.0 KiB')).toBeDefined();
    expect(first.getByRole('button', { name: 'Revoke' })).toBeDefined();
    const second = within(rows[1] as HTMLElement);
    expect(second.getByText('Downloaded')).toBeDefined();
    expect(second.getByText('203.0.113.7')).toBeDefined();
    expect(second.queryByRole('button', { name: 'Revoke' })).toBeNull();
    const third = within(rows[2] as HTMLElement);
    expect(third.getByText('too many wrong one-time passwords')).toBeDefined();
    expect(third.getByText('5 wrong passwords')).toBeDefined();
    // Deleting the file sent voids its link (open question 115).
    expect(within(rows[3] as HTMLElement).getByText('the file was deleted before it was downloaded')).toBeDefined();
    for (const cell of within(rows[0] as HTMLElement).getAllByRole('cell')) {
      expect(cell.getAttribute('data-label')).toBeTruthy();
    }
    expect(api.callsTo('GET', '/email-shares')[0]?.query.get('limit')).toBe(String(SHARES_PAGE_SIZE));
  });

  it('filters by sender, status, bucket and time', async () => {
    const api = signedIn({ 'GET /email-shares': () => json(200, { shares: [] }) });
    render(<EmailSharesScreen />);
    await screen.findByText('No files were sent by email.');
    fireEvent.change(screen.getByLabelText('Sender'), { target: { value: ' carol ' } });
    fireEvent.change(screen.getByLabelText('Status'), { target: { value: 'downloaded' } });
    fireEvent.change(screen.getByLabelText('Bucket'), { target: { value: 'photos' } });
    fireEvent.change(screen.getByLabelText('Made from'), { target: { value: '2026-12-01T00:00' } });
    fireEvent.change(screen.getByLabelText('Made before'), { target: { value: '2026-12-21T00:00' } });
    fireEvent.click(screen.getByRole('button', { name: 'Filter' }));
    await waitFor(() => {
      expect(api.callsTo('GET', '/email-shares')).toHaveLength(2);
    });
    const query = api.callsTo('GET', '/email-shares')[1]?.query;
    expect(query?.get('sender')).toBe('carol');
    expect(query?.get('status')).toBe('downloaded');
    expect(query?.get('bucket')).toBe('photos');
    expect(query?.get('from')).toBe(new Date('2026-12-01T00:00').toISOString());
    expect(query?.get('to')).toBe(new Date('2026-12-21T00:00').toISOString());
    expect(await screen.findByText('No files were sent by email that match these filters.')).toBeDefined();

    fireEvent.click(screen.getByRole('button', { name: 'Clear' }));
    await waitFor(() => {
      expect(api.callsTo('GET', '/email-shares')).toHaveLength(3);
    });
    expect(api.callsTo('GET', '/email-shares')[2]?.query.has('sender')).toBe(false);
  });

  it('shows more with the next page', async () => {
    const api = signedIn({
      'GET /email-shares': (call) =>
        call.query.get('after') === 'cursor-1'
          ? json(200, { shares: [shareOf('s2', { destination_email: 'carol@example.com' })] })
          : json(200, { shares: [shareOf('s1')], next: 'cursor-1' }),
    });
    render(<EmailSharesScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Show more' }));
    expect(await screen.findByText('carol@example.com')).toBeDefined();
    expect(screen.getByText('bob@example.com')).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();
    expect(api.callsTo('GET', '/email-shares')).toHaveLength(2);
  });

  it('revokes a share once it is confirmed, and shows it revoked', async () => {
    const api = signedIn({
      'GET /email-shares': () => json(200, { shares: [shareOf('s1')] }),
      'POST /email-shares/s1/revoke': () => json(200, shareOf('s1', { status: 'revoked', ended_at: '2026-12-20T09:10:00Z' })),
    });
    render(<EmailSharesScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, revoke' }));
    expect(await screen.findByText(/Revoked: the link of report.pdf sent to bob@example.com no longer works/)).toBeDefined();
    expect(within(screen.getByRole('table')).getByText('Revoked')).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Revoke' })).toBeNull();
    expectSentAsAChange(api.callsTo('POST', '/email-shares/s1/revoke')[0]);
  });

  it.each([
    [410, 'ShareGone', /has ended already/],
    [404, 'NoSuchEntity', /not there any more, or you may not revoke it/],
  ])('words a refused revocation (%i)', async (status, code, words) => {
    signedIn({
      'GET /email-shares': () => json(200, { shares: [shareOf('s1')] }),
      'POST /email-shares/s1/revoke': () => refusal(status, code, 'Refused'),
    });
    render(<EmailSharesScreen />);
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, revoke' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(words);
  });

  it('says a node below level 16', async () => {
    signedIn({ 'GET /email-shares': () => refusal(503, 'ServiceUnavailable', 'Temporarily unavailable') });
    render(<EmailSharesScreen />);
    expect((await screen.findByRole('alert')).textContent).toContain(SHARES_NEED_LEVEL_16);
  });
});
