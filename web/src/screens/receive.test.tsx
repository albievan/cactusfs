import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { App } from '../App';
import { fakeApi, json, problem, refusal, SERVER, type Handler } from '../test/fakeApi';
import { formatTime } from '../ui/format';
import { RECEIVE_DOWNLOAD_ACTION, RECEIVE_POLL_MS, receiveOf, SAME_PASSWORD, whenFree } from './Receive';

// The recipient's page of a file sent by email (PLAN AT.13, ADR-0051).

const TOKEN = 'ab'.repeat(32);
const OTP = 'abcde-fghjk-mnpqr-stvwx';

/** What the API says of the link, with what a test changes. */
function factsOf(more: Record<string, unknown> = {}) {
  return {
    file_name: 'report.pdf',
    archive_name: 'report.pdf.zip',
    size: 2048,
    archive_size: 1024,
    sender: 'alice',
    expires_at: '2026-12-20T10:00:00Z',
    status: 'sent',
    downloading: false,
    ...more,
  };
}

/** Opens the page as the link of the email does. */
function openTheLink(routes: Record<string, Handler>) {
  window.location.hash = `#/receive?token=${TOKEN}`;
  const api = fakeApi(routes);
  render(<App />);
  return api;
}

/** Stands in for the browser's posting of the download form, and keeps what it posted. */
function watchTheForm() {
  const posted: { action: string; method: string; ticket: string | null }[] = [];
  vi.spyOn(HTMLFormElement.prototype, 'submit').mockImplementation(function (this: HTMLFormElement) {
    posted.push({
      action: this.getAttribute('action') ?? '',
      method: this.getAttribute('method') ?? '',
      ticket: new FormData(this).get('ticket') as string | null,
    });
  });
  return posted;
}

afterEach(() => {
  vi.useRealTimers();
});

describe('receiveOf', () => {
  it.each([
    [`#/receive?token=${TOKEN}`, { token: TOKEN }],
    ['#/receive', { token: null }],
    ['#/receive?token=', { token: null }],
    ['#/reset-password?token=x', null],
    ['#/buckets', null],
    ['', null],
  ])('reads %s', (hash, expected) => {
    expect(receiveOf(hash)).toEqual(expected);
  });
});

describe("the recipient's page", () => {
  it('opens before sign-in, takes the token out of the address, and shows the facts and the brand, no version', async () => {
    const api = openTheLink({ 'POST /email-shares/receive': () => json(200, factsOf()) });

    expect(await screen.findByText('report.pdf (2.0 KiB)')).toBeDefined();
    expect(window.location.hash).toBe('#/receive');
    expect(window.location.href).not.toContain(TOKEN);
    expect(JSON.parse(api.callsTo('POST', '/email-shares/receive')[0]?.body ?? 'null')).toEqual({ token: TOKEN });
    // No session is asked for, and nothing of the console is shown.
    expect(api.callsTo('GET', '/session')).toHaveLength(0);
    expect(screen.queryByRole('navigation', { name: 'Sections' })).toBeNull();
    expect(screen.getByRole('img', { name: 'CactusFS' })).toBeDefined();
    expect(document.body.textContent).not.toContain(SERVER.version);
    expect(screen.getByText(/report\.pdf\.zip \(1\.0 KiB\), a ZIP file encrypted with AES-256/)).toBeDefined();
    expect(screen.getByText('alice')).toBeDefined();
    expect(screen.getByRole('heading', { name: 'A file for you', level: 1 })).toBeDefined();
    // The one-time password opens the download and the ZIP: said plainly.
    expect(screen.getByText(SAME_PASSWORD)).toBeDefined();
    expect(SAME_PASSWORD).toContain('to authorize the download, and to open (decompress) the ZIP file');
    const otp = screen.getByLabelText('One-time password');
    expect(otp.getAttribute('autocomplete')).toBe('off');
    expect(screen.getByText(/Upper or lower case, with or without the dashes/)).toBeDefined();
  });

  it('claims the download with the one-time password and posts the ticket as a form, then says it was downloaded', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const posted = watchTheForm();
    let downloaded = false;
    const api = openTheLink({
      'POST /email-shares/receive': () =>
        json(200, downloaded ? factsOf({ status: 'downloaded' }) : factsOf({ downloading: posted.length > 0 })),
      'POST /email-shares/receive/claim': () => json(200, { ticket: 'the-ticket', expires_at: '2026-12-20T09:02:00Z' }),
    });
    const download = await screen.findByRole('button', { name: 'Download' });
    expect(download.hasAttribute('disabled')).toBe(true);
    fireEvent.change(screen.getByLabelText('One-time password'), { target: { value: ` ${OTP} ` } });
    fireEvent.click(download);

    expect(await screen.findByText(/Your download has started/)).toBeDefined();
    expect(JSON.parse(api.callsTo('POST', '/email-shares/receive/claim')[0]?.body ?? 'null')).toEqual({ token: TOKEN, otp: OTP });
    expect(posted).toEqual([{ action: RECEIVE_DOWNLOAD_ACTION, method: 'post', ticket: 'the-ticket' }]);
    expect(RECEIVE_DOWNLOAD_ACTION).toBe('/api/v1/email-shares/receive/download');
    // The ticket is in the page no longer than it takes to post it.
    expect(document.querySelector<HTMLInputElement>('input[name="ticket"]')?.value).toBe('');
    expect(screen.queryByLabelText('One-time password')).toBeNull();

    downloaded = true;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(RECEIVE_POLL_MS);
    });
    expect(await screen.findByRole('heading', { name: 'File downloaded' })).toBeDefined();
    expect(screen.getByText(/This file was downloaded, and the link no longer works/)).toBeDefined();
    expect(screen.queryByText(/Your download has started/)).toBeNull();
  });

  it('lets the download be tried again when it did not finish', async () => {
    watchTheForm();
    openTheLink({
      'POST /email-shares/receive': () => json(200, factsOf()),
      'POST /email-shares/receive/claim': () => json(200, { ticket: 't', expires_at: '2026-12-20T09:02:00Z' }),
    });
    fireEvent.change(await screen.findByLabelText('One-time password'), { target: { value: OTP } });
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    fireEvent.click(await screen.findByRole('button', { name: 'The download did not finish' }));
    expect(((await screen.findByLabelText('One-time password')) as HTMLInputElement).value).toBe('');
  });

  it.each([
    [403, 'AccessDenied', /That one-time password is not right.*After five wrong passwords the link stops working/],
    [429, 'TooManyAttempts', /Too many attempts were made from your network. Try again in 5 minutes/],
  ])('words a refused claim (%i %s) and keeps the form', async (status, code, words) => {
    const posted = watchTheForm();
    openTheLink({
      'POST /email-shares/receive': () => json(200, factsOf()),
      'POST /email-shares/receive/claim': () => refusal(status, code, 'Refused', { 'Retry-After': '300' }),
    });
    fireEvent.change(await screen.findByLabelText('One-time password'), { target: { value: OTP } });
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    expect((await screen.findByRole('alert')).textContent).toMatch(words);
    expect(screen.getByLabelText('One-time password')).toBeDefined();
    expect(posted).toHaveLength(0);
  });

  it('asks again how the link stands when a claim says it is gone (410), and says it was voided', async () => {
    let gone = false;
    openTheLink({
      'POST /email-shares/receive': () => json(200, gone ? factsOf({ status: 'voided' }) : factsOf()),
      'POST /email-shares/receive/claim': () => {
        gone = true;
        return refusal(410, 'ShareGone', 'The file is no longer available');
      },
    });
    fireEvent.change(await screen.findByLabelText('One-time password'), { target: { value: OTP } });
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    expect(await screen.findByText(/This link was cancelled: the one-time password was typed wrong too many times/)).toBeDefined();
    expect(screen.queryByLabelText('One-time password')).toBeNull();
  });

  it.each([
    ['downloaded', /This file was downloaded/],
    ['expired', /This link has expired/],
    ['voided', /This link was cancelled/],
    ['revoked', /The sender cancelled this link/],
    ['failed', /could not be prepared/],
    ['preparing', /still being prepared/],
  ])('says a link that is %s, and offers no download', async (status, words) => {
    openTheLink({ 'POST /email-shares/receive': () => json(200, factsOf({ status })) });
    expect(await screen.findByText(words)).toBeDefined();
    expect(screen.queryByLabelText('One-time password')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Download' })).toBeNull();
    expect(screen.getByText('The link worked until')).toBeDefined();
  });

  it('says a download in progress and when it lets go of the file, and still offers the form', async () => {
    const until = '2026-12-20T09:03:00Z';
    openTheLink({ 'POST /email-shares/receive': () => json(200, factsOf({ downloading: true, claim_expires_at: until })) });
    const said = await screen.findByText(/A download of this file is in progress/);
    expect(said.textContent).toContain(`the link works again from ${formatTime(until)}`);
    expect(said.textContent).not.toContain('about two minutes');
    expect(screen.getByLabelText('One-time password')).toBeDefined();
  });

  it('says "about two minutes" only when the API gives no time', () => {
    expect(whenFree(undefined)).toContain('about two minutes');
    expect(whenFree('2026-12-20T09:03:00Z')).toContain(formatTime('2026-12-20T09:03:00Z'));
  });

  it('words a claim refused because a download holds the file (409), and asks until when', async () => {
    const until = '2026-12-20T09:03:00Z';
    let held = false;
    const posted = watchTheForm();
    const api = openTheLink({
      'POST /email-shares/receive': () => json(200, factsOf(held ? { downloading: true, claim_expires_at: until } : {})),
      'POST /email-shares/receive/claim': () => {
        held = true;
        return refusal(409, 'ShareClaimed', 'A download of the file is in progress');
      },
    });
    fireEvent.change(await screen.findByLabelText('One-time password'), { target: { value: OTP } });
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    expect((await screen.findByRole('alert')).textContent).toContain('A download of this file is in progress already');
    await waitFor(() => {
      expect(document.body.textContent).toContain(`the link works again from ${formatTime(until)}`);
    });
    expect(api.callsTo('POST', '/email-shares/receive')).toHaveLength(2);
    expect(posted).toHaveLength(0);
  });

  it('posts each ticket once: a download tried again claims a new ticket (the API answers a ticket used twice 409)', async () => {
    const posted = watchTheForm();
    let claims = 0;
    const api = openTheLink({
      'POST /email-shares/receive': () => json(200, factsOf()),
      'POST /email-shares/receive/claim': () => {
        claims += 1;
        return json(200, { ticket: `ticket-${String(claims)}`, expires_at: '2026-12-20T09:02:00Z' });
      },
    });
    fireEvent.change(await screen.findByLabelText('One-time password'), { target: { value: OTP } });
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    fireEvent.click(await screen.findByRole('button', { name: 'The download did not finish' }));
    fireEvent.change(await screen.findByLabelText('One-time password'), { target: { value: OTP } });
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    await screen.findByRole('button', { name: 'The download did not finish' });
    expect(posted.map((one) => one.ticket)).toEqual(['ticket-1', 'ticket-2']);
    expect(api.callsTo('POST', '/email-shares/receive/claim')).toHaveLength(2);
    expect(document.querySelector<HTMLInputElement>('input[name="ticket"]')?.value).toBe('');
  });

  it('says a link that names nothing (404)', async () => {
    openTheLink({ 'POST /email-shares/receive': () => refusal(404, 'NoSuchEntity', 'No such entity') });
    expect(await screen.findByRole('heading', { name: 'This link does not work' })).toBeDefined();
  });

  it('says too many attempts (429)', async () => {
    openTheLink({ 'POST /email-shares/receive': () => refusal(429, 'TooManyAttempts', 'Too many attempts', { 'Retry-After': '300' }) });
    expect(await screen.findByRole('heading', { name: 'Too many attempts' })).toBeDefined();
    expect(screen.getByText(/Try again in 5 minutes/)).toBeDefined();
  });

  it('offers to ask again when the link could not be looked up', async () => {
    const api = openTheLink({ 'POST /email-shares/receive': () => problem(500, 'Internal error') });
    fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));
    await waitFor(() => {
      expect(api.callsTo('POST', '/email-shares/receive')).toHaveLength(2);
    });
  });

  it('asks for the link from the email again when the address carries no token', async () => {
    window.location.hash = '#/receive';
    const api = fakeApi({});
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Open the link from your email' })).toBeDefined();
    expect(api.calls).toHaveLength(0);
  });

  it('leaves for the console, which asks who is signed in', async () => {
    const api = openTheLink({
      'POST /email-shares/receive': () => json(200, factsOf()),
      'GET /session': () => problem(401, 'Not signed in'),
      'GET /password-reset': () => json(200, { enabled: false }),
    });
    fireEvent.click(await screen.findByRole('link', { name: 'Go to the CactusFS console' }));
    act(() => {
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    });
    expect(await screen.findByRole('heading', { name: 'Sign in' })).toBeDefined();
    expect(api.callsTo('GET', '/session')).toHaveLength(1);
  });
});
