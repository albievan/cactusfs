import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import type { ReactElement } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { answeredPassword, ApiError, wrongPasswordCount } from '../api/client';
import { DeletionsProvider } from '../deletions/DeletionsProvider';
import { CSRF_TOKEN, json, refusal, signedIn, type FakeApi, type Handler } from '../test/fakeApi';
import { codeProblem, formatMinutes, sendProblem, tryAgainIn } from '../ui/emailShare';
import { SHARE_POLL_MS } from '../ui/EmailShareDialog';
import { UploadsProvider } from '../uploads/UploadsProvider';
import { ObjectsScreen } from './ObjectsScreen';

// Sending a file by email from the object browser (PLAN AT.12, ADR-0051).

const CREATED = '2026-12-20T09:00:00Z';
const EXPIRES = '2026-12-20T09:10:00Z';

function renderObjects(screenOfABucket: ReactElement) {
  return render(
    <UploadsProvider>
      <DeletionsProvider>{screenOfABucket}</DeletionsProvider>
    </UploadsProvider>,
  );
}

/** Whether sending by email is on, as the API says it. */
function available(enabled = true, reason?: string, masked: string | null = 'a***@example.com') {
  // null: the caller has no address, and the API leaves the field out.
  return () =>
    json(200, { enabled, reason, link_ttl_minutes: 60, max_object_bytes: 2 * 1024 ** 3, sender_email_masked: masked ?? undefined });
}

/** A share as the API gives it, with what a test changes. */
function shareOf(more: Record<string, unknown> = {}) {
  return {
    id: 'sh-1',
    sender: 'alice',
    bucket: 'photos',
    key: 'report.pdf',
    version_id: 'v1',
    file_name: 'report.pdf',
    archive_name: 'report.pdf.zip',
    size: 2048,
    destination_email: 'bob@example.com',
    status: 'preparing',
    code_requested_at: CREATED,
    created_at: CREATED,
    ...more,
  };
}

/** The bucket photos with one file, report.pdf, and the answers a test adds. */
function bucketWithAFile(routes: Record<string, Handler> = {}): FakeApi {
  return signedIn({
    'GET /buckets/photos/objects': () =>
      json(200, {
        objects: [{ key: 'report.pdf', size: 2048, etag: '"e"', last_modified: CREATED }],
        common_prefixes: [],
        truncated: false,
        access_included: false,
      }),
    ...routes,
  });
}

function dialog(): HTMLElement {
  return screen.getByRole('dialog', { name: 'Email report.pdf' });
}

function typeInto(label: string, value: string) {
  fireEvent.change(within(dialog()).getByLabelText(label), { target: { value } });
}

async function openTheDialogAndAskForACode() {
  fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
  fireEvent.click(within(dialog()).getByRole('button', { name: 'Send a security code to a***@example.com' }));
  await within(dialog()).findByText('a***@example.com');
}

function fillIn(password = 'the password of alice', code = '12345678') {
  typeInto('Send to (email address)', ' bob@example.com ');
  typeInto('Your password', password);
  typeInto('Security code', code);
}

afterEach(() => {
  vi.useRealTimers();
});

describe('the Email button', () => {
  it('is beside Download when the deployment sends files by email', async () => {
    bucketWithAFile({ 'GET /email-shares/availability': available() });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    const button = await screen.findByRole('button', { name: 'Email report.pdf' });
    expect(button.getAttribute('title')).toBeTruthy();
    expect(button.getAttribute('aria-haspopup')).toBe('dialog');
  });

  it.each([
    ['sharing is off', available(false, 'sharing-off')],
    ['mail is not configured', available(false, 'no-mail')],
    ['a node is below level 16', available(false, 'below-level')],
    ['the node does not know the question', () => refusal(404, 'NotFound', 'No such endpoint')],
  ])('is not offered when %s', async (_, answer) => {
    bucketWithAFile({ 'GET /email-shares/availability': answer });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByRole('link', { name: 'Download report.pdf' });
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: 'Email report.pdf' })).toBeNull();
    });
  });
});

describe('the Email dialog', () => {
  it('sends a code, then the destination, the password and the code, and follows the share until it is sent', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let polls = 0;
    const api = bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
      'POST /email-shares': () => json(202, shareOf()),
      'GET /email-shares/sh-1': () => {
        polls += 1;
        return json(200, polls === 1 ? shareOf() : shareOf({ status: 'sent', sent_at: CREATED, expires_at: EXPIRES }));
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
    expect(dialog().getAttribute('aria-modal')).toBe('true');
    expect(within(dialog()).getByText(/The same password opens the download and the ZIP file/)).toBeDefined();
    expect(within(dialog()).getByText(/works for 1 hour after it is sent, and for one download/)).toBeDefined();
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send a security code to a***@example.com' }));

    expect(await within(dialog()).findByText('a***@example.com')).toBeDefined();
    const [asked] = api.callsTo('POST', '/email-shares/codes');
    expect(JSON.parse(asked?.body ?? 'null')).toEqual({ bucket: 'photos', key: 'report.pdf' });
    expect(asked?.headers.get('X-CSRF-Token')).toBe(CSRF_TOKEN);

    const code = within(dialog()).getByLabelText('Security code');
    expect(code.getAttribute('autocomplete')).toBe('one-time-code');
    expect(code.getAttribute('inputmode')).toBe('numeric');
    expect(code.getAttribute('maxlength')).toBe('8');
    const password = within(dialog()).getByLabelText('Your password');
    expect(password.getAttribute('type')).toBe('password');
    expect(password.getAttribute('autocomplete')).toBe('current-password');
    const eye = within(dialog()).getByRole('button', { name: 'Show the password' });
    fireEvent.click(eye);
    expect(password.getAttribute('type')).toBe('text');
    expect(eye.getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(eye);
    expect(password.getAttribute('type')).toBe('password');

    const send = within(dialog()).getByRole('button', { name: 'Send' });
    expect(send.hasAttribute('disabled')).toBe(true);
    fillIn();
    expect(send.hasAttribute('disabled')).toBe(false);
    fireEvent.click(send);

    expect(await within(dialog()).findByText(/Packing report.pdf and sending it to/)).toBeDefined();
    const [sent] = api.callsTo('POST', '/email-shares');
    expect(JSON.parse(sent?.body ?? 'null')).toEqual({
      request_id: 'req-1',
      destination_email: 'bob@example.com',
      password: 'the password of alice',
      code: '12345678',
    });
    expect(sent?.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(SHARE_POLL_MS);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SHARE_POLL_MS);
    });
    expect(await within(dialog()).findByText(/They will receive two emails/)).toBeDefined();
    expect(within(dialog()).getByText('bob@example.com')).toBeDefined();
    expect(api.callsTo('GET', '/email-shares/sh-1')).toHaveLength(2);
    // Sent: it is asked after no more.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SHARE_POLL_MS * 3);
    });
    expect(api.callsTo('GET', '/email-shares/sh-1')).toHaveLength(2);
    expect(within(dialog()).getByRole('link', { name: 'Email shares' }).getAttribute('href')).toBe('#/email-shares');

    fireEvent.click(within(dialog()).getByRole('button', { name: 'Close' }));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('sends what is written to the recipient, trimmed, with its line breaks', async () => {
    const api = bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
      'POST /email-shares': () => json(202, shareOf()),
      'GET /email-shares/sh-1': () => json(200, shareOf()),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    const message = within(dialog()).getByLabelText('Message to the recipient (optional)');
    expect(message.tagName).toBe('TEXTAREA');
    expect(message.getAttribute('maxlength')).toBe('1000');
    fireEvent.change(message, { target: { value: ' Hi Bob,\nas promised. ' } });
    expect(within(dialog()).getByText(/22 of 1000 characters/)).toBeDefined();
    fillIn();
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    await within(dialog()).findByText(/Packing report.pdf/);
    const [sent] = api.callsTo('POST', '/email-shares');
    expect((JSON.parse(sent?.body ?? 'null') as { message?: string }).message).toBe('Hi Bob,\nas promised.');
  });

  it('stays open when Escape ends the composition of an input method', async () => {
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    const message = within(dialog()).getByLabelText('Message to the recipient (optional)');
    fireEvent.keyDown(message, { key: 'Escape', isComposing: true });
    expect(screen.queryByRole('dialog')).not.toBeNull();
    fireEvent.keyDown(message, { key: 'Escape' });
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('keeps the message when the send is refused', async () => {
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
      'POST /email-shares': () => refusal(400, 'InvalidArgument', 'Invalid argument'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    fireEvent.change(within(dialog()).getByLabelText('Message to the recipient (optional)'), { target: { value: 'Hi Bob' } });
    fillIn();
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    expect((await within(dialog()).findByRole('alert')).textContent).toContain('Check the destination email address and the message');
    expect((within(dialog()).getByLabelText('Message to the recipient (optional)') as HTMLTextAreaElement).value).toBe('Hi Bob');
  });

  it('says a share that failed', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
      'POST /email-shares': () => json(202, shareOf()),
      'GET /email-shares/sh-1': () => json(200, shareOf({ status: 'failed', ended_at: CREATED })),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    fillIn();
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    await within(dialog()).findByText(/Packing report.pdf/);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SHARE_POLL_MS);
    });
    expect((await within(dialog()).findByRole('alert')).textContent).toContain('could not be packed');
  });

  it('says one thing of a wrong password or code, empties the password, and counts it as a wrong password', async () => {
    const before = wrongPasswordCount();
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
      'POST /email-shares': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    fillIn('wrong');
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));

    const alert = await within(dialog()).findByRole('alert');
    expect(alert.textContent).toContain('The password or the security code is not right');
    expect((within(dialog()).getByLabelText('Your password') as HTMLInputElement).value).toBe('');
    expect((within(dialog()).getByLabelText('Security code') as HTMLInputElement).value).toBe('12345678');
    expect((within(dialog()).getByLabelText('Send to (email address)') as HTMLInputElement).value).toBe('bob@example.com');
    expect(wrongPasswordCount()).toBe(before + 1);
    expect(answeredPassword({ path: '/email-shares', method: 'POST', wrongPasswords: 0 })).toBe(true);
    expect(answeredPassword({ path: '/email-shares', method: 'GET', wrongPasswords: 0 })).toBe(false);
  });

  it('asks for a new code once the code is gone (410)', async () => {
    let issued = 0;
    const api = bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => {
        issued += 1;
        return json(202, { request_id: `req-${String(issued)}`, expires_at: EXPIRES, sent_to: 'a***@example.com' });
      },
      'POST /email-shares': () => refusal(410, 'SecurityCodeGone', 'The security code is used or expired'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    fillIn();
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    expect((await within(dialog()).findByRole('alert')).textContent).toContain('Ask for a new code');
    expect((within(dialog()).getByLabelText('Security code') as HTMLInputElement).value).toBe('');

    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send a new code' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/email-shares/codes')).toHaveLength(2);
    });
    await waitFor(() => {
      expect(within(dialog()).queryByRole('alert')).toBeNull();
    });
    typeInto('Your password', 'the password of alice');
    typeInto('Security code', '87654321');
    api.on({ 'POST /email-shares': () => json(202, shareOf()) });
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    await within(dialog()).findByText(/Packing report.pdf/);
    expect(JSON.parse(api.callsTo('POST', '/email-shares')[1]?.body ?? 'null')).toMatchObject({ request_id: 'req-2', code: '87654321' });
  });

  it.each([
    [400, 'ShareSseCNotSupported', undefined, /encrypted with a key of its owner/],
    [400, 'NoEmailAddress', undefined, /no email address/],
    [400, 'NoLocalPassword', undefined, /Only users who sign in with a password/],
    // Worded by the code, never by the detail: a malformed request is said as one, whatever its detail says.
    [400, 'InvalidArgument', 'an object under SSE-C; no email address; no password', /the request was not accepted/],
    [403, 'AccessDenied', undefined, /You may not send this file by email/],
    [404, 'NoSuchObject', undefined, /not there any more/],
    [413, 'EntityTooLarge', undefined, /larger than the largest file that can be sent by email \(2 GiB\)/],
    [503, 'ServiceUnavailable', 'sending files by email is turned off', /not available right now/],
  ])('words a refusal of the code (%i %s)', async (status, code, detail, words) => {
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () =>
        new Response(JSON.stringify({ type: 'about:blank', title: 'Refused', status, code, detail }), {
          status,
          headers: { 'Content-Type': 'application/problem+json' },
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send a security code to a***@example.com' }));
    const alert = await within(dialog()).findByRole('alert');
    expect(alert.textContent).toMatch(words);
    // Still at the first step: nothing is asked that cannot be sent.
    expect(within(dialog()).queryByLabelText('Your password')).toBeNull();
  });

  it('says before anything is sent that the account has no email address, and offers no code', async () => {
    const api = bucketWithAFile({ 'GET /email-shares/availability': available(true, undefined, null) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
    expect(within(dialog()).getByText(/Your account has no email address to send the security code to/)).toBeDefined();
    expect(within(dialog()).queryByRole('button', { name: /^Send a security code/ })).toBeNull();
    expect(api.callsTo('POST', '/email-shares/codes')).toHaveLength(0);
  });

  it('names the masked address the code goes to before it is sent', async () => {
    bucketWithAFile({ 'GET /email-shares/availability': available(true, undefined, 'z***@example.org') });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
    expect(within(dialog()).getByRole('button', { name: 'Send a security code to z***@example.org' })).toBeDefined();
  });

  it('gives the one refusal (403) for a wrong code on a request that has expired, and keeps the form', async () => {
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => json(202, { request_id: 'req-1', expires_at: EXPIRES, sent_to: 'a***@example.com' }),
      // The API answers a wrong code on a used, expired or void request as it answers any wrong code.
      'POST /email-shares': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    fillIn('the password of alice', '00000000');
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    const alert = await within(dialog()).findByRole('alert');
    expect(alert.textContent).toContain('The password or the security code is not right');
    expect(alert.textContent).not.toMatch(/expired|used already/);
    expect(within(dialog()).getByLabelText('Security code')).toBeDefined();
    expect(within(dialog()).getByRole('button', { name: 'Send a new code' })).toBeDefined();
  });

  it('gives the one refusal (403) for a request the API does not know or that is not the caller\'s, and a new code goes on', async () => {
    let issued = 0;
    const api = bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => {
        issued += 1;
        return json(202, { request_id: `req-${String(issued)}`, expires_at: EXPIRES, sent_to: 'a***@example.com' });
      },
      // req-1 was purged, or is another user's: the API answers it as a wrong code, never as a gone one (410).
      'POST /email-shares': () => refusal(403, 'AccessDenied', 'Access denied'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await openTheDialogAndAskForACode();
    fillIn();
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    const alert = await within(dialog()).findByRole('alert');
    expect(alert.textContent).toContain('The password or the security code is not right');
    expect(alert.textContent).toContain('ask for a new code');
    expect(alert.textContent).not.toMatch(/no such request|another user|expired|used already/);
    // The code typed stays: the answer does not say the code was what was wrong.
    expect((within(dialog()).getByLabelText('Security code') as HTMLInputElement).value).toBe('12345678');

    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send a new code' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/email-shares/codes')).toHaveLength(2);
    });
    await waitFor(() => {
      expect(within(dialog()).queryByRole('alert')).toBeNull();
    });
    typeInto('Your password', 'the password of alice');
    typeInto('Security code', '87654321');
    api.on({ 'POST /email-shares': () => json(202, shareOf()) });
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send' }));
    await within(dialog()).findByText(/Packing report.pdf/);
    expect(JSON.parse(api.callsTo('POST', '/email-shares')[1]?.body ?? 'null')).toMatchObject({ request_id: 'req-2', code: '87654321' });
  });

  it('says when a code may be asked for again (429)', async () => {
    bucketWithAFile({
      'GET /email-shares/availability': available(),
      'POST /email-shares/codes': () => refusal(429, 'TooManyAttempts', 'Too many attempts', { 'Retry-After': '300' }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Send a security code to a***@example.com' }));
    expect((await within(dialog()).findByRole('alert')).textContent).toContain('Try again in 5 minutes');
  });

  it('closes with Escape and with Cancel, and makes the page inert while open', async () => {
    bucketWithAFile({ 'GET /email-shares/availability': available() });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Email report.pdf' }));
    const root = document.body.firstElementChild;
    expect(root?.hasAttribute('inert')).toBe(true);
    fireEvent.keyDown(dialog(), { key: 'Escape' });
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(root?.hasAttribute('inert')).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: 'Email report.pdf' }));
    fireEvent.click(within(dialog()).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).toBeNull();
  });
});

describe('the words of sending', () => {
  it.each([
    [400, 'Check the destination email address'],
    [401, 'Your session has ended'],
    [429, 'Too many attempts'],
    [503, 'not available right now'],
  ])('says a refusal of the send (%i)', (status, words) => {
    const error = new ApiError({ type: 'about:blank', title: 'x', status, code: 'X' }, false, false, 120);
    expect(sendProblem(error).message).toContain(words);
  });

  it('keeps the API problem, request ID included, under the plain title', () => {
    const error = new ApiError({ type: 'about:blank', title: 'Gone', status: 410, code: 'SecurityCodeGone', request_id: 'r-1' });
    const said = sendProblem(error);
    expect(said).toBeInstanceOf(ApiError);
    expect((said as ApiError).problem.request_id).toBe('r-1');
    expect(codeProblem(new TypeError('Failed to fetch')).message).toContain('could not be reached');
  });

  it.each([
    [undefined, 'later'],
    [1, 'in 1 second'],
    [30, 'in 30 seconds'],
    [300, 'in 5 minutes'],
  ])('says when to try again (%s s)', (seconds, words) => {
    expect(tryAgainIn(new ApiError({ type: 'about:blank', title: 'x', status: 429, code: 'TooManyAttempts' }, false, false, seconds))).toBe(words);
  });

  it.each([
    [5, '5 minutes'],
    [60, '1 hour'],
    [90, '90 minutes'],
    [1440, '24 hours'],
  ])('says %i minutes as %s', (minutes, words) => {
    expect(formatMinutes(minutes)).toBe(words);
  });
});
