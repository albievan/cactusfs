import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { App } from '../App';
import { fakeApi, json, noContent, problem, refusal } from '../test/fakeApi';
import { MailSettingsCard, providerOf } from './MailSettings';

// Resetting a password by email, and the settings of email (PLAN Goal W).

function typeInto(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

const TOKEN = 'a'.repeat(64);

describe('forgot password', () => {
  it('is offered only when the deployment sends email', async () => {
    fakeApi({
      'GET /session': () => problem(401, 'Not signed in'),
      'GET /password-reset': () => json(200, { enabled: false }),
    });
    render(<App />);
    await screen.findByRole('heading', { name: 'Sign in' });
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: 'Forgot your password?' })).toBeNull();
    });
  });

  it('asks for a link and says the same whatever was typed', async () => {
    const api = fakeApi({
      'GET /session': () => problem(401, 'Not signed in'),
      'GET /password-reset': () => json(200, { enabled: true }),
      'POST /password-reset': () => new Response(null, { status: 202 }),
    });
    render(<App />);
    fireEvent.click(await screen.findByRole('button', { name: 'Forgot your password?' }));
    typeInto('User name or email address', '  carol@example.com ');
    fireEvent.click(screen.getByRole('button', { name: 'Email me a link' }));
    expect((await screen.findByRole('status')).textContent).toContain('If that names a user with an email address');
    expect(JSON.parse(api.callsTo('POST', '/password-reset')[0]?.body ?? '')).toEqual({ login: 'carol@example.com' });
    fireEvent.click(screen.getByRole('button', { name: 'Back to sign in' }));
    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
  });

  it('sets a new password with a link, and takes the token out of the address', async () => {
    window.location.hash = `#/reset-password?token=${TOKEN}`;
    const api = fakeApi({
      'GET /session': () => problem(401, 'Not signed in'),
      'GET /password-reset': () => json(200, { enabled: true }),
      'POST /password-reset/confirm': () => noContent(),
    });
    render(<App />);
    await screen.findByRole('heading', { name: 'Choose a new password' });
    await waitFor(() => {
      expect(window.location.hash).not.toContain(TOKEN);
    });
    typeInto('New password', 'a brand new password');
    typeInto('The same again', 'a brand new passwor');
    expect(screen.getByText('The two are not the same.')).toBeDefined();
    expect(screen.getByRole('button', { name: 'Set the password' }).hasAttribute('disabled')).toBe(true);
    typeInto('The same again', 'a brand new password');
    fireEvent.click(screen.getByRole('button', { name: 'Set the password' }));
    expect(await screen.findByRole('heading', { name: 'Password changed' })).toBeDefined();
    expect(JSON.parse(api.callsTo('POST', '/password-reset/confirm')[0]?.body ?? '')).toEqual({
      token: TOKEN,
      password: 'a brand new password',
    });
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
  });

  it("says the password was set when only turning off the user's name transformations is left", async () => {
    window.location.hash = `#/reset-password?token=${TOKEN}`;
    fakeApi({
      'GET /session': () => problem(401, 'Not signed in'),
      'GET /password-reset': () => json(200, { enabled: true }),
      'POST /password-reset/confirm': () => refusal(503, 'OwnedNotStopped', 'Name transformations not stopped'),
    });
    render(<App />);
    await screen.findByRole('heading', { name: 'Choose a new password' });
    typeInto('New password', 'a brand new password');
    typeInto('The same again', 'a brand new password');
    fireEvent.click(screen.getByRole('button', { name: 'Set the password' }));
    expect(await screen.findByRole('heading', { name: 'Password changed' })).toBeDefined();
    expect(screen.getByText('Your name transformations could not be turned off yet; they will be retried.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says why a link is refused', async () => {
    window.location.hash = `#/reset-password?token=${TOKEN}`;
    fakeApi({
      'GET /session': () => problem(401, 'Not signed in'),
      'GET /password-reset': () => json(200, { enabled: true }),
      'POST /password-reset/confirm': () =>
        refusal(400, 'InvalidResetToken', 'Invalid link'),
    });
    render(<App />);
    await screen.findByRole('heading', { name: 'Choose a new password' });
    typeInto('New password', 'a brand new password');
    typeInto('The same again', 'a brand new password');
    fireEvent.click(screen.getByRole('button', { name: 'Set the password' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Invalid link');
  });
});

describe('email settings', () => {
  const SAVED = {
    host: 'smtp.example.com',
    port: 587,
    tls: 'starttls',
    username: 'relay',
    from: 'cactusfs@example.com',
    console_url: 'https://console.example.com',
    password_set: true,
    updated_at: '2026-12-09T10:00:00Z',
  };

  it('shows the settings without the password, keeps it unless told, and sends a test', async () => {
    const api = fakeApi({
      'GET /mail/settings': () => json(200, SAVED),
      'PUT /mail/settings': () => json(200, SAVED),
      'POST /mail/settings/test': () => noContent(),
    });
    render(<MailSettingsCard />);
    await waitFor(() => {
      expect((screen.getByLabelText('Host') as HTMLInputElement).value).toBe('smtp.example.com');
    });
    // A server that is no provider's is Custom; the password is never shown.
    expect((screen.getByLabelText('Provider') as HTMLSelectElement).value).toBe('custom');
    expect(screen.getByRole('status', { name: 'Password reset' }).textContent).toContain('Links point to https://console.example.com');
    // The strip folds its details away; its chevron shows them.
    expect(screen.queryByText(/Password set/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Show the details of email' }));
    expect(screen.getByText(/Password set/)).toBeDefined();
    expect(screen.getByRole('button', { name: 'Fold the details of email' }).getAttribute('aria-expanded')).toBe('true');
    expect((screen.getByLabelText('Password') as HTMLInputElement).placeholder).toBe('set \u2014 type to replace');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('Saved.');
    const body = JSON.parse(api.callsTo('PUT', '/mail/settings')[0]?.body ?? '') as Record<string, unknown>;
    expect(body.password).toBeUndefined();
    expect(body).toMatchObject({ host: 'smtp.example.com', port: 587, tls: 'starttls', from: 'cactusfs@example.com' });

    typeInto('Send a test message to', 'albie@example.com');
    fireEvent.click(screen.getByRole('button', { name: 'Send test' }));
    await screen.findByText('A test message went to albie@example.com.');
    expect(JSON.parse(api.callsTo('POST', '/mail/settings/test')[0]?.body ?? '')).toEqual({ to: 'albie@example.com' });
  });

  it('says when email is not set up, and says so to whoever may not read it', async () => {
    fakeApi({ 'GET /mail/settings': () => refusal(404, 'NoSuchEntity', 'No such entity') });
    const { unmount } = render(<MailSettingsCard />);
    expect(await screen.findByText(/Email is not set up/)).toBeDefined();
    expect(screen.getByRole('status', { name: 'Password reset' }).textContent).toContain('off');
    unmount();

    fakeApi({ 'GET /mail/settings': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<MailSettingsCard />);
    expect(await screen.findByText('You may not read the email settings.')).toBeDefined();
    expect(screen.queryByLabelText('Host')).toBeNull();
  });

  it('fills in the server of the provider chosen, and a host typed by hand is Custom', async () => {
    const api = fakeApi({
      'GET /mail/settings': () => refusal(404, 'NoSuchEntity', 'No such entity'),
      'PUT /mail/settings': () => json(200, SAVED),
    });
    render(<MailSettingsCard />);
    const provider = (await screen.findByLabelText('Provider')) as HTMLSelectElement;
    // A new server begins as Gmail's, as in the screenshot Albie gave.
    expect(provider.value).toBe('gmail');
    expect((screen.getByLabelText('Host') as HTMLInputElement).value).toBe('smtp.gmail.com');
    expect((screen.getByLabelText('Use this server for all e-mail') as HTMLInputElement).checked).toBe(true);
    expect([...provider.options].map((option) => option.textContent)).toEqual(['Gmail', 'Outlook / Microsoft 365', 'Custom']);

    fireEvent.change(provider, { target: { value: 'outlook' } });
    expect((screen.getByLabelText('Host') as HTMLInputElement).value).toBe('smtp.office365.com');
    expect((screen.getByLabelText('Port') as HTMLInputElement).value).toBe('587');
    expect((screen.getByLabelText('Security') as HTMLSelectElement).value).toBe('starttls');
    expect(screen.queryByLabelText(/CA certificate/)).toBeNull();

    typeInto('User name', 'storage@example.com');
    typeInto('Password', 'app-password');
    typeInto('Send as', 'storage@example.com');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('Saved.');
    const body = JSON.parse(api.callsTo('PUT', '/mail/settings')[0]?.body ?? '') as Record<string, unknown>;
    expect(body).toMatchObject({
      host: 'smtp.office365.com',
      port: 587,
      tls: 'starttls',
      username: 'storage@example.com',
      password: 'app-password',
      from: 'storage@example.com',
    });
    // Nothing of the provider is sent: it is the server.
    expect(body.provider).toBeUndefined();

    typeInto('Host', 'mail.example.org');
    expect(provider.value).toBe('custom');
    expect(screen.getByLabelText(/CA certificate/)).toBeDefined();

    // Custom chosen over a provider's server is another server: its host goes.
    fireEvent.change(provider, { target: { value: 'gmail' } });
    fireEvent.change(provider, { target: { value: 'custom' } });
    expect((screen.getByLabelText('Host') as HTMLInputElement).value).toBe('');
    // The hint says when the password is needed again, and belongs to it.
    expect(screen.getByLabelText('Password').getAttribute('aria-describedby')).toBe('mail-password-hint');
    expect(document.getElementById('mail-password-hint')?.textContent).toContain('host, port, security');
  });

  it('removes the password only when told, and turns email off', async () => {
    const api = fakeApi({
      'GET /mail/settings': () => json(200, SAVED),
      'PUT /mail/settings': () => json(200, { ...SAVED, password_set: false }),
      'DELETE /mail/settings': () => noContent(),
    });
    render(<MailSettingsCard />);
    const remove = (await screen.findByLabelText('Remove the password')) as HTMLInputElement;
    fireEvent.click(remove);
    expect((screen.getByLabelText('Password') as HTMLInputElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('Saved.');
    const body = JSON.parse(api.callsTo('PUT', '/mail/settings')[0]?.body ?? '') as Record<string, unknown>;
    expect(body.password).toBe('');

    // Switched off and saved, email is off: the settings are removed.
    fireEvent.click(screen.getByLabelText('Use this server for all e-mail'));
    expect(screen.getByLabelText('Host').matches(':disabled')).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(api.callsTo('DELETE', '/mail/settings')).toHaveLength(1);
    });
    expect(api.callsTo('PUT', '/mail/settings')).toHaveLength(1);
  });

  it('saves nothing when switched off with nothing set up, and folds the server away', async () => {
    const api = fakeApi({ 'GET /mail/settings': () => refusal(404, 'NoSuchEntity', 'No such entity') });
    render(<MailSettingsCard />);
    fireEvent.click(await screen.findByLabelText('Use this server for all e-mail'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('Email is off: no link to reset a password is sent.');
    expect(api.callsTo('DELETE', '/mail/settings')).toHaveLength(0);
    expect(api.callsTo('PUT', '/mail/settings')).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: 'Fold the mail server' }));
    expect(screen.queryByLabelText('Host')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Show the mail server' }));
    expect(screen.getByLabelText('Host')).toBeDefined();
  });
});

describe('providerOf', () => {
  it.each([
    ['smtp.gmail.com', 'gmail'],
    [' SMTP.Office365.com ', 'outlook'],
    ['smtp.example.com', 'custom'],
    ['', 'custom'],
  ])('%s is %s', (host, id) => {
    expect(providerOf(host)).toBe(id);
  });
});
