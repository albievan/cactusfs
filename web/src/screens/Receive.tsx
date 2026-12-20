import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from 'react';

import { API_BASE, api, ApiError, unwrap, type ReceiveFacts } from '../api/client';
import { parseHash, routeHref } from '../router';
import { BrandLockup } from '../ui/BrandLockup';
import { tryAgainIn, worded } from '../ui/emailShare';
import { formatBytes, formatTime } from '../ui/format';
import { ProblemNotice } from '../ui/ProblemNotice';

// The recipient's page of a file sent by email (PLAN AT.13, ADR-0051):
// `#/receive?token=<64 hex>`, opened from the link of the first email, before
// anybody signs in and without a session. The token of the link and the
// one-time password of the second email are the recipient's credentials; the
// API judges both, and this page only carries them and says its answers.

/** The place of the recipient's page, as the link of the email names it. */
export const RECEIVE_SEGMENT = 'receive';

/** Where the download is posted to: a real form, so that the browser streams the file to disk itself. */
export const RECEIVE_DOWNLOAD_ACTION = `${API_BASE}/email-shares/receive/download`;

/** How often the page asks how a download it began stands. */
export const RECEIVE_POLL_MS = 3000;

/**
 * Whether an address is the recipient's page, and the token it carries
 * (null when it carries none, as after the page took it out of the address).
 */
export function receiveOf(hash: string): { token: string | null } | null {
  const route = parseHash(hash);
  if (route.segments[0] !== RECEIVE_SEGMENT) {
    return null;
  }
  const token = route.query.get('token');
  return { token: token === null || token === '' ? null : token };
}

/** The sentence both emails say, said here as well: the one-time password is used twice. */
export const SAME_PASSWORD =
  'Use this same one-time password twice: to authorize the download, and to open (decompress) the ZIP file.';

/** Which tools open the ZIP file, as the emails say. */
const TOOLS =
  'The ZIP file is encrypted with AES-256. Open it with 7-Zip, WinZip, WinRAR or PeaZip on Windows, Keka or The Unarchiver on macOS, or bsdtar; the zip tool built into Windows cannot open it.';

/** What the page knows of the link: asked for, the facts, or why there are none. */
type Look =
  | { kind: 'loading' }
  | { kind: 'facts'; facts: ReceiveFacts }
  | { kind: 'unknown' }
  | { kind: 'limited'; error: ApiError }
  | { kind: 'failed'; error: unknown };

/** Where the download stands, as far as this page began it. */
type Download = { kind: 'idle' } | { kind: 'claiming' } | { kind: 'started' };

interface ReceiveProps {
  /** The token of the link, taken out of the address; null when the address carried none. */
  token: string | null;
}

/**
 * The page a recipient downloads a file sent to them from: the brand, the
 * file's facts, the one-time password, and Download. Nothing of the console
 * is shown, nor which release answers.
 *
 * The token is taken out of the address at once and kept in memory only, so
 * that it is not left in the browser's history; a reload of the page has
 * none, and asks for the link from the email again.
 */
export function Receive({ token }: ReceiveProps) {
  // Out of the address bar at once: the token is the page's, not the
  // history's. The place stays `#/receive`, which names this page.
  useEffect(() => {
    if (window.location.hash !== `#/${RECEIVE_SEGMENT}`) {
      window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}#/${RECEIVE_SEGMENT}`);
    }
  }, []);

  return (
    <div className="lockscreen receive">
      <main className="lockscreen-dialog receive-panel" aria-labelledby="receive-title">
        <div className="lockscreen-brand">
          <BrandLockup compact />
        </div>
        {token === null ? <NoToken /> : <ReceiveLink token={token} />}
      </main>
    </div>
  );
}

/** What a page opened without a token says: it was opened before, and the link is to be opened again. */
function NoToken() {
  return (
    <>
      <h1 id="receive-title" className="lockscreen-title">
        Open the link from your email
      </h1>
      <p className="lockscreen-why">
        This page needs the link from the email you received. Open that link again; for your safety it is taken out of
        the address bar once the page has it, so reloading this page does not keep it.
      </p>
    </>
  );
}

function ReceiveLink({ token }: { token: string }) {
  const [look, setLook] = useState<Look>({ kind: 'loading' });
  const [round, setRound] = useState(0);

  useEffect(() => {
    let current = true;
    unwrap(api.POST('/email-shares/receive', { body: { token } })).then(
      (facts) => {
        if (current) {
          setLook({ kind: 'facts', facts });
        }
      },
      (error: unknown) => {
        if (!current) {
          return;
        }
        if (error instanceof ApiError && error.problem.status === 404) {
          setLook({ kind: 'unknown' });
        } else if (error instanceof ApiError && error.problem.status === 429) {
          setLook({ kind: 'limited', error });
        } else {
          setLook({ kind: 'failed', error });
        }
      },
    );
    return () => {
      current = false;
    };
  }, [token, round]);

  const again = useCallback(() => {
    setRound((value) => value + 1);
  }, []);

  switch (look.kind) {
    case 'loading':
      return (
        <>
          <h1 id="receive-title" className="lockscreen-title">
            A file for you
          </h1>
          <p className="loading" role="status">
            <span className="spinner-border spinner-border-sm" aria-hidden="true" /> Looking up the link…
          </p>
        </>
      );
    case 'unknown':
      return (
        <Ended title="This link does not work">
          The link is not valid, or its record was removed. Check that you opened the whole link from the email, or ask the
          sender to send the file again.
        </Ended>
      );
    case 'limited':
      return (
        <Ended title="Too many attempts">
          Too many attempts were made from your network. Try again {tryAgainIn(look.error)}.
        </Ended>
      );
    case 'failed':
      return (
        <>
          <h1 id="receive-title" className="lockscreen-title">
            A file for you
          </h1>
          <ProblemNotice error={worded(look.error, 'The link could not be looked up. Try again in a moment.')} />
          <button type="button" className="btn btn-outline-secondary" onClick={again}>
            <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Try again</span>
          </button>
        </>
      );
    case 'facts':
      return <Facts token={token} facts={look.facts} onChanged={setLook} />;
  }
}

/** A link that cannot be used: why, and nothing to do but ask the sender. */
function Ended({ title, children }: { title: string; children: ReactNode }) {
  return (
    <>
      <h1 id="receive-title" className="lockscreen-title">
        <i className="bi bi-x-octagon" aria-hidden="true" /> {title}
      </h1>
      <p className="lockscreen-why" role="status">
        {children}
      </p>
    </>
  );
}

interface FactsProps {
  token: string;
  facts: ReceiveFacts;
  /** What the page learnt of the link since: asked again after a download, or after a refusal. */
  onChanged: (look: Look) => void;
}

/** The file's facts, and - while the link can be used - the one-time password and Download. */
function Facts({ token, facts, onChanged }: FactsProps) {
  const id = useId();
  const [otp, setOtp] = useState('');
  const [download, setDownload] = useState<Download>({ kind: 'idle' });
  const [problem, setProblem] = useState<unknown>(null);
  const form = useRef<HTMLFormElement>(null);
  const ticketField = useRef<HTMLInputElement>(null);
  const shown = useRef(true);
  useEffect(() => {
    shown.current = true;
    return () => {
      shown.current = false;
    };
  }, []);

  // A download this page began is asked after, until the link says it was
  // completed - or that it ended otherwise.
  const started = download.kind === 'started' && facts.status === 'sent';
  useEffect(() => {
    if (!started) {
      return undefined;
    }
    let current = true;
    const timer = setInterval(() => {
      unwrap(api.POST('/email-shares/receive', { body: { token } })).then(
        (now) => {
          if (current && now.status !== 'sent') {
            onChanged({ kind: 'facts', facts: now });
          }
        },
        () => undefined,
      );
    }, RECEIVE_POLL_MS);
    return () => {
      current = false;
      clearInterval(timer);
    };
  }, [started, token, onChanged]);

  // The ticket goes out as a real form, and out of the page right after: the
  // browser streams the answer to a file itself, and no secret enters an
  // address or a history.
  const post = (ticket: string) => {
    const sent = form.current;
    const field = ticketField.current;
    if (sent === null || field === null) {
      return;
    }
    field.value = ticket;
    sent.submit();
    field.value = '';
  };

  const claim = (event: FormEvent) => {
    event.preventDefault();
    const typed = otp.trim();
    if (typed === '' || download.kind === 'claiming') {
      return;
    }
    setDownload({ kind: 'claiming' });
    setProblem(null);
    unwrap(api.POST('/email-shares/receive/claim', { body: { token, otp: typed } })).then(
      (claimed) => {
        if (!shown.current) {
          return;
        }
        setDownload({ kind: 'started' });
        post(claimed.ticket);
      },
      (error: unknown) => {
        if (!shown.current) {
          return;
        }
        setDownload({ kind: 'idle' });
        if (error instanceof ApiError && error.problem.status === 410) {
          // The link ended: what it is now is asked, to say how.
          unwrap(api.POST('/email-shares/receive', { body: { token } })).then(
            (now) => {
              onChanged({ kind: 'facts', facts: now });
            },
            () => {
              onChanged({ kind: 'unknown' });
            },
          );
          return;
        }
        setProblem(claimProblem(error));
        if (error instanceof ApiError && error.problem.status === 409) {
          // Held by a download in progress: asked again, to say until when.
          unwrap(api.POST('/email-shares/receive', { body: { token } })).then(
            (now) => {
              onChanged({ kind: 'facts', facts: now });
            },
            () => undefined,
          );
        }
      },
    );
  };

  const live = facts.status === 'sent';
  return (
    <>
      <h1 id="receive-title" className="lockscreen-title">
        {facts.status === 'downloaded' ? 'File downloaded' : 'A file for you'}
      </h1>
      <dl className="receive-facts">
        <div>
          <dt>File</dt>
          <dd>
            {facts.file_name} ({formatBytes(facts.size)})
          </dd>
        </div>
        <div>
          <dt>Download</dt>
          <dd>
            {facts.archive_name} ({formatBytes(facts.archive_size)}), a ZIP file encrypted with AES-256
          </dd>
        </div>
        <div>
          <dt>Sent by</dt>
          <dd>{facts.sender}</dd>
        </div>
        <div>
          <dt>{live ? 'The link works until' : 'The link worked until'}</dt>
          <dd>{formatTime(facts.expires_at)}</dd>
        </div>
      </dl>
      <StatusSaid facts={facts} started={started} />
      {live && !started ? (
        <form className="lockscreen-form" onSubmit={claim} noValidate>
          <ProblemNotice error={problem} />
          <div className="field">
            <label htmlFor={`${id}-otp`}>One-time password</label>
            <input
              id={`${id}-otp`}
              className="form-control receive-otp"
              name="otp"
              type="text"
              autoComplete="off"
              autoCapitalize="characters"
              autoCorrect="off"
              spellCheck={false}
              maxLength={64}
              aria-describedby={`${id}-otp-help`}
              value={otp}
              onChange={(event) => {
                setOtp(event.target.value);
              }}
            />
          </div>
          <p id={`${id}-otp-help`} className="lockscreen-hint">
            From the second email, written like XXXXX-XXXXX-XXXXX-XXXXX. Upper or lower case, with or without the dashes.
          </p>
          <p className="receive-same">
            <i className="bi bi-key" aria-hidden="true" /> {SAME_PASSWORD}
          </p>
          <button
            type="submit"
            className="btn btn-primary lockscreen-submit"
            disabled={otp.trim() === '' || download.kind === 'claiming'}
            title="Check the one-time password and download the file"
          >
            <i className="bi bi-download" aria-hidden="true" /> <span className="btn-text">Download</span>
          </button>
          <p className="lockscreen-hint">The link works for one download. {TOOLS}</p>
        </form>
      ) : null}
      {started ? (
        <div className="lockscreen-form">
          <p className="receive-same">
            <i className="bi bi-key" aria-hidden="true" /> {SAME_PASSWORD}
          </p>
          <p className="lockscreen-hint">{TOOLS}</p>
          <button
            type="button"
            className="btn btn-outline-secondary"
            onClick={() => {
              setDownload({ kind: 'idle' });
              setOtp('');
            }}
            title="If the download did not start or broke off, try again while the link works"
          >
            <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">The download did not finish</span>
          </button>
        </div>
      ) : null}
      {facts.status === 'downloaded' ? <p className="lockscreen-hint">{TOOLS}</p> : null}
      {/* The ticket is posted as a real form: no secret enters an address. */}
      <form ref={form} method="post" action={RECEIVE_DOWNLOAD_ACTION} hidden aria-hidden="true">
        <input ref={ticketField} type="hidden" name="ticket" defaultValue="" />
      </form>
      <a className="lockscreen-hint" href={routeHref([])}>
        Go to the CactusFS console
      </a>
    </>
  );
}

/** What the page says of where the link stands, above the form or in its place. */
function StatusSaid({ facts, started }: { facts: ReceiveFacts; started: boolean }) {
  if (started) {
    return (
      <p className="alert alert-info receive-state" role="status">
        <span className="spinner-border spinner-border-sm" aria-hidden="true" /> Your download has started. Keep this page
        open until your browser has saved the file.
      </p>
    );
  }
  switch (facts.status) {
    case 'sent':
      return facts.downloading === true ? (
        <p className="alert alert-info receive-state" role="status">
          A download of this file is in progress. If it is yours, wait for it; {whenFree(facts.claim_expires_at)}
        </p>
      ) : null;
    case 'preparing':
      return (
        <p className="alert alert-info receive-state" role="status">
          The file is still being prepared. Try again in a minute.
        </p>
      );
    case 'downloaded':
      return (
        <p className="alert alert-info receive-state" role="status">
          <i className="bi bi-check-circle" aria-hidden="true" /> This file was downloaded, and the link no longer works.
          Open the ZIP file with the same one-time password. If it was not you, tell the sender.
        </p>
      );
    case 'expired':
      return (
        <p className="alert alert-info receive-state" role="status">
          This link has expired. Ask the sender to send the file again.
        </p>
      );
    case 'voided':
      return (
        <p className="alert alert-info receive-state" role="status">
          This link was cancelled: the one-time password was typed wrong too many times, or the sender may no longer send
          this file. Ask the sender to send it again.
        </p>
      );
    case 'revoked':
      return (
        <p className="alert alert-info receive-state" role="status">
          The sender cancelled this link. Ask them if you still need the file.
        </p>
      );
    case 'failed':
      return (
        <p className="alert alert-info receive-state" role="status">
          This file could not be prepared. Ask the sender to send it again.
        </p>
      );
  }
}

/**
 * When a download in progress lets go of the file if it breaks off, as the
 * API says it (`claim_expires_at`); "about two minutes" from a node that
 * does not say.
 */
export function whenFree(claimExpiresAt: string | undefined): string {
  return claimExpiresAt === undefined
    ? 'if it breaks off, the link works again after about two minutes.'
    : `if it breaks off, the link works again from ${formatTime(claimExpiresAt)}.`;
}

/** Why a download was not opened, in plain words. */
function claimProblem(error: unknown): ApiError | Error {
  if (!(error instanceof ApiError)) {
    return worded(error, 'The server could not be reached. Check your connection and try again.');
  }
  switch (error.problem.status) {
    case 403:
      return worded(
        error,
        'That one-time password is not right. Check it against the second email and try again. After five wrong passwords the link stops working.',
      );
    case 409:
      return worded(error, 'A download of this file is in progress already, so it cannot be started again now.');
    case 429:
      return worded(error, `Too many attempts were made from your network. Try again ${tryAgainIn(error)}.`);
    default:
      return worded(error, 'The download could not be opened. Try again in a moment.');
  }
}
