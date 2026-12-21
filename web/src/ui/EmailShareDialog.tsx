import { useEffect, useId, useRef, useState, type FormEvent, type KeyboardEvent } from 'react';
import { createPortal } from 'react-dom';

import { api, sendEmailShare, unwrap, type EmailShare, type EmailShareCodeIssued } from '../api/client';
import { routeHref } from '../router';
import { codeGone, codeProblem, formatMinutes, MAX_MESSAGE_CHARACTERS, NO_EMAIL_ADDRESS, sendProblem } from './emailShare';
import { formatBytes, formatTime } from './format';
import { ProblemNotice } from './ProblemNotice';
import { reasonOf } from './reason';
import { SecretInput } from './SecretInput';
import { formatSize } from './size';

// What the keyboard goes round, inside the dialog.
const FOCUSABLE = 'a[href], button:not([disabled]), input:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

/** How often a share that is being prepared is asked after. */
export const SHARE_POLL_MS = 2000;

/** The digits of a security code, as the API mails it. */
const CODE_DIGITS = 8;

interface EmailShareDialogProps {
  /** The bucket the file is in. */
  bucket: string;
  /** The file's key. */
  objectKey: string;
  /** The file's name, as the row shows it. */
  name: string;
  /** Its size in bytes, as the listing has it. */
  size: number;
  /** How long a link works, as the API said it, in minutes. */
  linkMinutes: number;
  /** The largest file the caller may send, as the API said it: their own limit, or the deployment's. */
  maxObjectBytes: number;
  /** How many files the caller may send in 24 hours, as the API said it; undefined when not told. */
  maxSharesPerDay?: number;
  /** The sender's own address, masked as the API gives it (`a***@example.com`); undefined when they have none. */
  senderEmailMasked?: string;
  /** Puts the dialog away. Whatever was sent goes on without it. */
  onClose: () => void;
}

/** Where the dialog is: before the code, typing what is sent, or following the share. */
type Stage = { kind: 'ask' } | { kind: 'send'; issued: EmailShareCodeIssued } | { kind: 'follow'; share: EmailShare };

/**
 * "Email <file>" (PLAN AT.12, ADR-0051): a modal dialog that sends one file
 * to an email address in three steps. First a security code is mailed to the
 * sender's own registered address; then the destination, the sender's
 * password and that code are sent together, and the SERVER judges all three;
 * then the share is followed until it was sent, or failed. The recipient gets
 * a one-time link and, in a second email, a one-time password that both
 * opens the download and decompresses the ZIP.
 *
 * The password and the code are in their fields only, and are sent once. The
 * password field is emptied when it was sent. Nothing of either is kept, said
 * or logged.
 *
 * While it is open the rest of the page is inert, the keyboard stays in the
 * dialog, and Escape puts it aside - unless a request is on its way.
 */
export function EmailShareDialog({
  bucket,
  objectKey,
  name,
  size,
  linkMinutes,
  maxObjectBytes,
  maxSharesPerDay,
  senderEmailMasked,
  onClose,
}: EmailShareDialogProps) {
  const [stage, setStage] = useState<Stage>({ kind: 'ask' });
  const [busy, setBusy] = useState(false);
  const busyNow = useRef(false);
  const [problem, setProblem] = useState<unknown>(null);
  const [destination, setDestination] = useState('');
  const [message, setMessage] = useState('');
  const [password, setPassword] = useState('');
  const [code, setCode] = useState('');
  const backdrop = useRef<HTMLDivElement>(null);
  const dialog = useRef<HTMLDivElement>(null);
  const titleId = useId();
  const fieldId = useId();
  // Whether this is still shown when an answer comes.
  const shown = useRef(true);
  useEffect(() => {
    shown.current = true;
    return () => {
      shown.current = false;
    };
  }, []);

  const closing = useRef(onClose);
  useEffect(() => {
    closing.current = onClose;
  }, [onClose]);

  // While open the rest of the page is inert; when it closes what was made
  // inert here is given back. The keyboard starts on the first control.
  useEffect(() => {
    const own = backdrop.current;
    const made: Element[] = [];
    if (own !== null) {
      for (const sibling of Array.from(document.body.children)) {
        if (sibling !== own && !sibling.hasAttribute('inert')) {
          sibling.setAttribute('inert', '');
          made.push(sibling);
        }
      }
    }
    const overflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    dialog.current?.querySelector<HTMLElement>(FOCUSABLE)?.focus();
    const keepFocus = (event: FocusEvent) => {
      const inside = dialog.current;
      if (inside !== null && event.target instanceof Node && !inside.contains(event.target)) {
        inside.querySelector<HTMLElement>(FOCUSABLE)?.focus();
      }
    };
    document.addEventListener('focusin', keepFocus);
    const escape = (event: globalThis.KeyboardEvent) => {
      if (event.key === 'Escape' && !event.isComposing && !event.defaultPrevented && !busyNow.current) {
        event.preventDefault();
        closing.current();
      }
    };
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('focusin', keepFocus);
      document.removeEventListener('keydown', escape);
      document.body.style.overflow = overflow;
      for (const element of made) {
        element.removeAttribute('inert');
      }
    };
  }, []);

  // A new stage: the keyboard goes to its first field, or its first control.
  useEffect(() => {
    const inside = dialog.current;
    if (inside === null) {
      return;
    }
    (inside.querySelector<HTMLElement>('input:not([disabled])') ?? inside.querySelector<HTMLElement>(FOCUSABLE))?.focus();
  }, [stage.kind]);

  // A share being prepared is asked after until it was sent or failed.
  const followed = stage.kind === 'follow' && stage.share.status === 'preparing' ? stage.share.id : null;
  useEffect(() => {
    if (followed === null) {
      return undefined;
    }
    let current = true;
    const stop = new AbortController();
    const timer = setTimeout(() => {
      unwrap(api.GET('/email-shares/{id}', { params: { path: { id: followed } }, signal: stop.signal })).then(
        (share) => {
          if (current) {
            setStage({ kind: 'follow', share });
          }
        },
        (error: unknown) => {
          if (current) {
            setProblem(error);
            // Asked again a moment later: the share goes on whatever this
            // answer was.
            setStage((now) => (now.kind === 'follow' ? { kind: 'follow', share: { ...now.share } } : now));
          }
        },
      );
    }, SHARE_POLL_MS);
    return () => {
      current = false;
      clearTimeout(timer);
      stop.abort();
    };
  }, [followed, stage]);

  const begin = () => {
    busyNow.current = true;
    setBusy(true);
    setProblem(null);
  };

  const end = () => {
    busyNow.current = false;
    if (shown.current) {
      setBusy(false);
    }
  };

  const askForCode = () => {
    if (busyNow.current) {
      return;
    }
    begin();
    unwrap(api.POST('/email-shares/codes', { body: { bucket, key: objectKey } })).then(
      (issued) => {
        end();
        if (shown.current) {
          setCode('');
          setStage({ kind: 'send', issued });
        }
      },
      (error: unknown) => {
        end();
        if (shown.current) {
          setProblem(codeProblem(error, maxObjectBytes));
        }
      },
    );
  };

  const send = (event: FormEvent) => {
    event.preventDefault();
    if (stage.kind !== 'send' || busyNow.current) {
      return;
    }
    const typed = password;
    // Out of the field as it is sent: from here on it is only in the request.
    setPassword('');
    begin();
    const written = message.trim();
    sendEmailShare({
      request_id: stage.issued.request_id,
      destination_email: destination.trim(),
      password: typed,
      code: code.trim(),
      ...(written === '' ? {} : { message: written }),
    }).then(
      (share) => {
        end();
        if (shown.current) {
          setCode('');
          setStage({ kind: 'follow', share });
        }
      },
      (error: unknown) => {
        end();
        if (!shown.current) {
          return;
        }
        setProblem(sendProblem(error));
        if (codeGone(error)) {
          setCode('');
        }
      },
    );
  };

  // Escape closes; Tab goes round the dialog's own controls.
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    // Escape that puts an input method's suggestions away is not the dialog's.
    if (event.nativeEvent.isComposing) {
      return;
    }
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      if (!busyNow.current) {
        onClose();
      }
      return;
    }
    if (event.key !== 'Tab' || dialog.current === null) {
      return;
    }
    const controls = Array.from(dialog.current.querySelectorAll<HTMLElement>(FOCUSABLE));
    const first = controls[0];
    const last = controls.at(-1);
    if (first === undefined || last === undefined) {
      return;
    }
    if (event.shiftKey && document.activeElement === first) {
      event.preventDefault();
      last.focus();
    } else if (!event.shiftKey && document.activeElement === last) {
      event.preventDefault();
      first.focus();
    }
  };

  const closeButton = (
    <button type="button" className="btn btn-outline-secondary" disabled={busy} onClick={onClose} title="Close this dialog">
      <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">{stage.kind === 'follow' ? 'Close' : 'Cancel'}</span>
    </button>
  );

  return createPortal(
    <div ref={backdrop} className="upgrade-backdrop">
      <div
        ref={dialog}
        className="upgrade-dialog email-share-dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        onKeyDown={onKeyDown}
      >
        <header className="upgrade-head">
          <h2 id={titleId} className="upgrade-title">
            <i className="bi bi-envelope" aria-hidden="true" /> Email {name}
          </h2>
        </header>
        {stage.kind === 'ask' ? (
          <div className="upgrade-form">
            <div className="upgrade-body">
              <div className="upgrade-what">
                <p>
                  <strong>{name}</strong> ({formatBytes(size)}) is packed into a ZIP file encrypted with AES-256 and sent as a
                  one-time link. The recipient gets the link and, in a second email, a one-time password. The same password
                  opens the download and the ZIP file.
                </p>
                <ul>
                  <li>The link works for {formatMinutes(linkMinutes)} after it is sent, and for one download.</li>
                  <li>
                    You may send files of up to {formatSize(maxObjectBytes)}
                    {maxSharesPerDay === undefined || maxSharesPerDay <= 0
                      ? '.'
                      : `, ${String(maxSharesPerDay)} ${maxSharesPerDay === 1 ? 'file' : 'files'} in any 24 hours.`}
                  </li>
                  <li>
                    To confirm it is you, a security code is emailed to your own registered address first
                    {senderEmailMasked === undefined ? '' : ` (${senderEmailMasked})`}. You then type it with your password.
                  </li>
                </ul>
              </div>
              {senderEmailMasked === undefined ? (
                <p className="alert alert-warning mb-0" role="status">
                  {NO_EMAIL_ADDRESS}
                </p>
              ) : null}
              <ProblemNotice error={problem} />
            </div>
            <footer className="upgrade-foot">
              {senderEmailMasked === undefined ? null : (
                <button
                  type="button"
                  className="btn btn-primary"
                  disabled={busy}
                  onClick={askForCode}
                  title="Email a security code to your registered email address"
                >
                  <i className="bi bi-shield-lock" aria-hidden="true" />{' '}
                  <span className="btn-text">Send a security code to {senderEmailMasked}</span>
                </button>
              )}
              {closeButton}
            </footer>
          </div>
        ) : null}
        {stage.kind === 'send' ? (
          <form className="upgrade-form" onSubmit={send} noValidate>
            <div className="upgrade-body">
              <p className="email-share-sent-to" role="status">
                A security code was sent to <strong>{stage.issued.sent_to}</strong>. It works once, until{' '}
                {formatTime(stage.issued.expires_at)}.
              </p>
              <ProblemNotice error={problem} />
              <div className="field">
                <label htmlFor={`${fieldId}-destination`}>Send to (email address)</label>
                <input
                  id={`${fieldId}-destination`}
                  className="form-control"
                  name="destination_email"
                  type="email"
                  inputMode="email"
                  autoComplete="off"
                  autoCapitalize="none"
                  spellCheck={false}
                  required
                  maxLength={254}
                  value={destination}
                  onChange={(event) => {
                    setDestination(event.target.value);
                  }}
                />
              </div>
              <div className="field">
                <label htmlFor={`${fieldId}-message`}>Message to the recipient (optional)</label>
                <textarea
                  id={`${fieldId}-message`}
                  className="form-control email-share-message"
                  name="message"
                  rows={4}
                  maxLength={MAX_MESSAGE_CHARACTERS}
                  aria-describedby={`${fieldId}-message-help`}
                  value={message}
                  onChange={(event) => {
                    setMessage(event.target.value);
                  }}
                />
                <p id={`${fieldId}-message-help`} className="form-hint mb-0">
                  Plain text, shown in the email with the download link. {message.length} of {MAX_MESSAGE_CHARACTERS} characters.
                </p>
              </div>
              <div className="field">
                <label htmlFor={`${fieldId}-password`}>Your password</label>
                <SecretInput
                  id={`${fieldId}-password`}
                  name="password"
                  autoComplete="current-password"
                  value={password}
                  onChange={setPassword}
                />
              </div>
              <div className="field">
                <label htmlFor={`${fieldId}-code`}>Security code</label>
                <input
                  id={`${fieldId}-code`}
                  className="form-control email-share-code"
                  name="code"
                  type="text"
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  pattern="[0-9]*"
                  spellCheck={false}
                  maxLength={CODE_DIGITS}
                  aria-describedby={`${fieldId}-code-help`}
                  value={code}
                  onChange={(event) => {
                    setCode(event.target.value);
                  }}
                />
              </div>
              <p id={`${fieldId}-code-help`} className="form-hint">
                The {CODE_DIGITS} digits from the email we just sent you.{' '}
                <button type="button" className="btn btn-link p-0 align-baseline" disabled={busy} onClick={askForCode}>
                  Send a new code
                </button>
              </p>
            </div>
            <footer className="upgrade-foot">
              <button
                type="submit"
                className="btn btn-primary"
                disabled={busy || destination.trim() === '' || password === '' || code.trim() === ''}
                title="Send the file: the server checks your password and the code"
              >
                <i className="bi bi-send" aria-hidden="true" /> <span className="btn-text">Send</span>
              </button>
              {closeButton}
            </footer>
          </form>
        ) : null}
        {stage.kind === 'follow' ? (
          <div className="upgrade-form">
            <div className="upgrade-body">
              <ShareProgress share={stage.share} linkMinutes={linkMinutes} />
              {problem === null || stage.share.status !== 'preparing' ? null : (
                <p className="form-hint">Could not ask how it stands ({reasonOf(problem, 'the request failed')}); asking again.</p>
              )}
            </div>
            <footer className="upgrade-foot">
              <a className="btn btn-outline-secondary" href={routeHref(['email-shares'])} onClick={onClose} title="The files you sent by email">
                <i className="bi bi-envelope-paper" aria-hidden="true" /> <span className="btn-text">Email shares</span>
              </a>
              {closeButton}
            </footer>
          </div>
        ) : null}
      </div>
    </div>,
    document.body,
  );
}

/** How a share stands after it was sent off, as the API says it. */
function ShareProgress({ share, linkMinutes }: { share: EmailShare; linkMinutes: number }) {
  switch (share.status) {
    case 'preparing':
      return (
        <p role="status" className="email-share-state">
          <span className="spinner-border spinner-border-sm" aria-hidden="true" /> Packing {share.file_name} and sending it to{' '}
          <strong>{share.destination_email}</strong>… You may close this dialog: it goes on without it.
        </p>
      );
    case 'sent':
      return (
        <div role="status" className="email-share-state">
          <p>
            <i className="bi bi-check-circle-fill text-success" aria-hidden="true" /> Sent to{' '}
            <strong>{share.destination_email}</strong>.
          </p>
          <p>
            They will receive two emails: a one-time link, and a one-time password. The same password authorizes the download and
            opens the ZIP file {share.archive_name}. The link works for one download,{' '}
            {share.expires_at === undefined ? `for ${formatMinutes(linkMinutes)}` : `until ${formatTime(share.expires_at)}`}.
          </p>
        </div>
      );
    case 'failed':
      return (
        <p role="alert" className="alert alert-danger email-share-state">
          The file could not be packed, or the emails could not be sent. Try again later; if it fails again, ask an
          administrator to check the email settings.
        </p>
      );
    default:
      return (
        <p role="status" className="email-share-state">
          The share is {share.status} already.
        </p>
      );
  }
}
