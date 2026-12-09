import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { App } from '../App';
import { fakeApi, json, noContent, problem, refusal } from '../test/fakeApi';
import { MailSettingsCard } from './MailSettings';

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
      expect((screen.getByLabelText('Relay host') as HTMLInputElement).value).toBe('smtp.example.com');
    });
    expect(screen.getByText(/Relay password: set/)).toBeDefined();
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

  it('says when email is not set up, and is hidden from whoever may not read it', async () => {
    fakeApi({ 'GET /mail/settings': () => refusal(404, 'NoSuchEntity', 'No such entity') });
    const { unmount } = render(<MailSettingsCard />);
    expect(await screen.findByText(/Email is not set up/)).toBeDefined();
    unmount();

    fakeApi({ 'GET /mail/settings': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<MailSettingsCard />);
    await waitFor(() => {
      expect(screen.queryByRole('heading', { name: 'Email' })).toBeNull();
    });
  });
});
