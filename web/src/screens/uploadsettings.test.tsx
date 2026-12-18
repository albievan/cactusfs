import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { CSRF_TOKEN, json, refusal, signedIn, type Call } from '../test/fakeApi';
import { MAX_UPLOAD_LIMIT, SIZE_RULE } from '../ui/size';
import { UploadSettingsCard, UPLOADS_BELOW_LEVEL_13 } from './UploadSettings';

/** That a change was sent as every change of a session is: with the CSRF token and an Idempotency-Key of its own. */
function expectSentAsAChange(call: Call | undefined) {
  expect(call?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);
  expect(call?.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);
}

function amount(): HTMLInputElement {
  return screen.getByLabelText('Default max upload size');
}

function unit(): HTMLSelectElement {
  return screen.getByLabelText('Unit of the default max upload size');
}

function save() {
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
}

describe('Settings › Uploads', () => {
  it('shows the default the deployment has, and saves a new one in bytes as a change', async () => {
    const api = signedIn({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: MAX_UPLOAD_LIMIT }),
      'PUT /settings/uploads': (call) => json(200, JSON.parse(call.body) as unknown),
    });
    render(<UploadSettingsCard />);

    expect(screen.getByRole('heading', { name: 'Uploads', level: 1 })).toBeDefined();
    await waitFor(() => {
      expect(amount().value).toBe('5');
    });
    expect(unit().value).toBe('TiB');
    expect(screen.getByText(/Now 5 TiB \(5,497,558,138,880 bytes\)/)).toBeDefined();
    expect(screen.getByRole('button', { name: 'Save' }).getAttribute('title')).toBeTruthy();

    fireEvent.change(amount(), { target: { value: '1.5' } });
    fireEvent.change(unit(), { target: { value: 'GiB' } });
    expect(screen.getByText('= 1,610,612,736 bytes')).toBeDefined();
    save();
    expect(
      await screen.findByText(
        'Saved: a user without a limit of their own may upload objects of up to 1.5 GiB. Objects already stored stay.',
      ),
    ).toBeDefined();
    const [put] = api.callsTo('PUT', '/settings/uploads');
    expectSentAsAChange(put);
    expect(JSON.parse(put?.body ?? 'null')).toEqual({ default_max_upload_bytes: 1_610_612_736 });
    expect(amount().value).toBe('1.5');
    expect(unit().value).toBe('GiB');

    fireEvent.change(amount(), { target: { value: '2' } });
    save();
    expect(
      await screen.findByText('Saved: a user without a limit of their own may upload objects of up to 2 GiB.'),
    ).toBeDefined();
  });

  it('sends the default as it was read when it is saved unchanged, though it is shown rounded', async () => {
    const odd = 1024 ** 3 + 1;
    const api = signedIn({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: odd }),
      'PUT /settings/uploads': (call) => json(200, JSON.parse(call.body) as unknown),
    });
    render(<UploadSettingsCard />);
    await waitFor(() => {
      expect(amount().value).toBe('1');
    });
    save();
    await waitFor(() => {
      expect(api.callsTo('PUT', '/settings/uploads')).toHaveLength(1);
    });
    expect(JSON.parse(api.callsTo('PUT', '/settings/uploads')[0]?.body ?? 'null')).toEqual({
      default_max_upload_bytes: odd,
    });
  });

  it('sends no default that is not a size from 1 byte to 5 TiB, and says the rule', async () => {
    const api = signedIn({ 'GET /settings/uploads': () => json(200, { default_max_upload_bytes: MAX_UPLOAD_LIMIT }) });
    render(<UploadSettingsCard />);
    await waitFor(() => {
      expect(amount().value).toBe('5');
    });

    for (const typed of ['0', '6', '5.001', '', 'large', '1,5', '1.2345']) {
      fireEvent.change(amount(), { target: { value: typed } });
      save();
      expect((await screen.findByRole('alert')).textContent).toContain(SIZE_RULE);
    }
    expect(api.callsTo('PUT', '/settings/uploads')).toHaveLength(0);
  });

  it('says the API refused a default (400)', async () => {
    signedIn({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: MAX_UPLOAD_LIMIT }),
      'PUT /settings/uploads': () => refusal(400, 'InvalidArgument', 'Invalid argument'),
    });
    render(<UploadSettingsCard />);
    await waitFor(() => {
      expect(amount().value).toBe('5');
    });
    fireEvent.change(amount(), { target: { value: '3' } });
    save();
    expect((await screen.findByRole('alert')).textContent).toContain(SIZE_RULE);
  });

  it('becomes read-only once the API refuses a change with 403 (admin:PutUploadSettings)', async () => {
    signedIn({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: 8 * 1024 ** 2 }),
      'PUT /settings/uploads': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    render(<UploadSettingsCard />);
    await waitFor(() => {
      expect(amount().value).toBe('8');
    });
    fireEvent.change(amount(), { target: { value: '16' } });
    save();

    expect(await screen.findByText(/You may not change the default upload limit/)).toBeDefined();
    expect(screen.queryByLabelText('Default max upload size')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    const shown = screen.getByText('Default max upload size').closest('div') as HTMLElement;
    expect(within(shown).getByText('8 MiB')).toBeDefined();
  });

  it('stays changeable when a 403 is for the CSRF token', async () => {
    signedIn({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: MAX_UPLOAD_LIMIT }),
      'PUT /settings/uploads': () => refusal(403, 'CSRFTokenInvalid', 'CSRF token invalid'),
    });
    render(<UploadSettingsCard />);
    await waitFor(() => {
      expect(amount().value).toBe('5');
    });
    save();
    await screen.findByRole('alert');
    expect(amount()).toBeDefined();
  });

  it('says, without an alert, that a caller may not read it (403)', async () => {
    signedIn({ 'GET /settings/uploads': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<UploadSettingsCard />);
    expect(await screen.findByText('You may not read the settings of uploads.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByLabelText('Default max upload size')).toBeNull();
  });

  it('says that the deployment is below level 13 (503), where there are no upload limits yet', async () => {
    signedIn({ 'GET /settings/uploads': () => refusal(503, 'Unavailable', 'Service unavailable') });
    render(<UploadSettingsCard />);
    expect(await screen.findByText(UPLOADS_BELOW_LEVEL_13)).toBeDefined();
    expect(screen.queryByLabelText('Default max upload size')).toBeNull();
  });

  it('says the same of a change answered 503', async () => {
    signedIn({
      'GET /settings/uploads': () => json(200, { default_max_upload_bytes: MAX_UPLOAD_LIMIT }),
      'PUT /settings/uploads': () => refusal(503, 'Unavailable', 'Service unavailable'),
    });
    render(<UploadSettingsCard />);
    await waitFor(() => {
      expect(amount().value).toBe('5');
    });
    save();
    expect((await screen.findByRole('alert')).textContent).toContain(UPLOADS_BELOW_LEVEL_13);
  });

  it('offers to ask again when it could not be read otherwise', async () => {
    const api = signedIn({ 'GET /settings/uploads': () => refusal(500, 'InternalError', 'Internal error') });
    render(<UploadSettingsCard />);
    fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));
    await waitFor(() => {
      expect(api.callsTo('GET', '/settings/uploads')).toHaveLength(2);
    });
  });
});
