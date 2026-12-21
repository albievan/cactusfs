import { useCallback, useId, useState, type FormEvent } from 'react';

import { api, ApiError, unwrap, type EmailShare, type EmailShareStatus } from '../api/client';
import { routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { STATUS_BADGES, STATUS_LABELS, STATUSES, VOID_REASONS, worded } from '../ui/emailShare';
import { formatBytes, formatTime } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { LoadFailure, NO_SUCH_ENDPOINT, refused, Said } from '../ui/sections';

/** How many shares a page asks for. */
export const SHARES_PAGE_SIZE = 50;

/** What is said of a 404 `NotFound` or a 503: the node that answered, or a member, is of a release before sharing. */
export const SHARES_NEED_LEVEL_16 =
  'The list of files sent by email needs every node of the deployment to be of a release that has it (metadata level 16). Finish the upgrade, then try again.';

/** The filters of the list, as typed. */
interface Filters {
  sender: string;
  status: EmailShareStatus | '';
  bucket: string;
  /** `datetime-local` values: the reader's own time. */
  from: string;
  to: string;
}

const NO_FILTERS: Filters = { sender: '', status: '', bucket: '', from: '', to: '' };

/** An instant of the API from a `datetime-local` value, or undefined for none, or one that does not read. */
function instantOf(local: string): string | undefined {
  if (local === '') {
    return undefined;
  }
  const at = new Date(local);
  return Number.isNaN(at.getTime()) ? undefined : at.toISOString();
}

/** The query of a page of the list. */
function queryOf(filters: Filters, after: string | undefined) {
  return {
    sender: filters.sender.trim() === '' ? undefined : filters.sender.trim(),
    status: filters.status === '' ? undefined : filters.status,
    bucket: filters.bucket.trim() === '' ? undefined : filters.bucket.trim(),
    from: instantOf(filters.from),
    to: instantOf(filters.to),
    after,
    limit: SHARES_PAGE_SIZE,
  };
}

/** The pages read so far: the shares, oldest page first, and the `after` of the next. */
interface Read {
  shares: EmailShare[];
  next: string | undefined;
}

/**
 * Email shares (PLAN AT.14, ADR-0051 item 11): the table of files sent by
 * email, newest first - who sent which object version to which address,
 * when, where each stands and, once downloaded, when and from which
 * address. Every user sees their own; whoever holds `admin:ListEmailShares`
 * sees every user's: the API decides which it gives, and this shows what it
 * gave. A share that is preparing or sent can be revoked, which the API
 * judges as well.
 */
export function EmailSharesScreen() {
  const id = useId();
  const [typed, setTyped] = useState<Filters>(NO_FILTERS);
  const [filters, setFilters] = useState<Filters>(NO_FILTERS);
  const [more, setMore] = useState<Read | null>(null);
  const moreAction = useAction();
  const action = useAction();
  const [said, setSaid] = useState<string | null>(null);

  const load = useCallback(
    async (signal: AbortSignal): Promise<Read> => {
      const page = await unwrap(api.GET('/email-shares', { params: { query: queryOf(filters, undefined) }, signal }));
      return { shares: page.shares, next: page.next };
    },
    [filters],
  );
  const loaded = useLoad(load);
  const read = more ?? loaded.data;

  const apply = (event: FormEvent) => {
    event.preventDefault();
    setMore(null);
    setSaid(null);
    setFilters({ ...typed });
  };

  const clear = () => {
    setTyped(NO_FILTERS);
    setMore(null);
    setSaid(null);
    setFilters(NO_FILTERS);
  };

  const readMore = () => {
    const now = read;
    if (now?.next === undefined) {
      return;
    }
    const after = now.next;
    void moreAction.run(async () => {
      const page = await unwrap(api.GET('/email-shares', { params: { query: queryOf(filters, after) } }));
      setMore({ shares: [...now.shares, ...page.shares], next: page.next });
    });
  };

  const revoke = (share: EmailShare) => {
    setSaid(null);
    void action.run(async () => {
      try {
        const now = await unwrap(api.POST('/email-shares/{id}/revoke', { params: { path: { id: share.id } } }));
        const shown = read;
        if (shown !== undefined) {
          setMore({ shares: shown.shares.map((one) => (one.id === now.id ? now : one)), next: shown.next });
        }
        setSaid(`Revoked: the link of ${share.file_name} sent to ${share.destination_email} no longer works.`);
      } catch (error) {
        if (error instanceof ApiError && error.problem.status === 410) {
          setMore(null);
          loaded.reload();
          throw worded(error, 'This share has ended already: it was downloaded, expired, voided or revoked.');
        }
        if (error instanceof ApiError && error.problem.status === 404) {
          throw worded(error, 'This share is not there any more, or you may not revoke it.');
        }
        throw error;
      }
    });
  };

  return (
    <>
      <h1 id="email-shares">Email shares</h1>
      <p className="text-body-secondary">
        Files sent by email: to whom, when, and whether they were downloaded. You see the files you sent; an administrator
        who may list them all (admin:ListEmailShares) sees every user’s. A link that is preparing or sent can be revoked.
      </p>
      <section className="card card-body panel" aria-labelledby={`${id}-filters`}>
        <h2 id={`${id}-filters`} className="visually-hidden">
          Filters
        </h2>
        <form className="form-grid email-share-filters" onSubmit={apply} aria-label="Filter the email shares">
          <div className="field">
            <label className="field-label" htmlFor={`${id}-sender`}>
              Sender
            </label>
            <input
              id={`${id}-sender`}
              className="form-control"
              name="sender"
              autoCapitalize="none"
              spellCheck={false}
              value={typed.sender}
              onChange={(event) => {
                setTyped({ ...typed, sender: event.target.value });
              }}
            />
          </div>
          <div className="field">
            <label className="field-label" htmlFor={`${id}-status`}>
              Status
            </label>
            <select
              id={`${id}-status`}
              className="form-select"
              name="status"
              value={typed.status}
              onChange={(event) => {
                setTyped({ ...typed, status: event.target.value as EmailShareStatus | '' });
              }}
            >
              <option value="">Any</option>
              {STATUSES.map((status) => (
                <option key={status} value={status}>
                  {STATUS_LABELS[status]}
                </option>
              ))}
            </select>
          </div>
          <div className="field">
            <label className="field-label" htmlFor={`${id}-bucket`}>
              Bucket
            </label>
            <input
              id={`${id}-bucket`}
              className="form-control"
              name="bucket"
              autoCapitalize="none"
              spellCheck={false}
              value={typed.bucket}
              onChange={(event) => {
                setTyped({ ...typed, bucket: event.target.value });
              }}
            />
          </div>
          <div className="field">
            <label className="field-label" htmlFor={`${id}-from`}>
              Made from
            </label>
            <input
              id={`${id}-from`}
              className="form-control"
              name="from"
              type="datetime-local"
              value={typed.from}
              onChange={(event) => {
                setTyped({ ...typed, from: event.target.value });
              }}
            />
          </div>
          <div className="field">
            <label className="field-label" htmlFor={`${id}-to`}>
              Made before
            </label>
            <input
              id={`${id}-to`}
              className="form-control"
              name="to"
              type="datetime-local"
              value={typed.to}
              onChange={(event) => {
                setTyped({ ...typed, to: event.target.value });
              }}
            />
          </div>
          <div className="form-actions d-flex flex-wrap gap-2">
            <button type="submit" className="btn btn-primary" title="Show the shares that match these filters">
              <i className="bi bi-funnel" aria-hidden="true" /> <span className="btn-text">Filter</span>
            </button>
            <button type="button" className="btn btn-outline-secondary" onClick={clear} title="Show every share again">
              <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Clear</span>
            </button>
          </div>
        </form>
      </section>
      <section className="card card-body panel" aria-labelledby={`${id}-list`}>
        <h2 id={`${id}-list`}>Shares</h2>
        {read === undefined && loaded.loading ? (
          <Loading />
        ) : read === undefined && refused(loaded.error) ? (
          <p className="bucket-facts-note">You may not list the files sent by email.</p>
        ) : read === undefined ? (
          <LoadFailure
            error={loaded.error}
            explain={(problem) =>
              (problem.status === 404 && problem.code === NO_SUCH_ENDPOINT) || problem.status === 503 ? SHARES_NEED_LEVEL_16 : undefined
            }
            onRetry={loaded.reload}
            what="the email shares"
          />
        ) : (
          <>
            <ProblemNotice error={action.error ?? moreAction.error} />
            <Said text={said} />
            {read.shares.length === 0 ? (
              <p>No files were sent by email{filters === NO_FILTERS ? '' : ' that match these filters'}.</p>
            ) : (
              <div className="table-responsive">
                <ShareTable shares={read.shares} busy={action.busy} onRevoke={revoke} />
              </div>
            )}
            {read.next === undefined ? null : (
              <div className="pager">
                <button
                  type="button"
                  className="btn btn-outline-secondary"
                  disabled={moreAction.busy}
                  onClick={readMore}
                  title="Show older shares"
                >
                  <i className="bi bi-chevron-down" aria-hidden="true" /> <span className="btn-text">Show more</span>
                </button>
              </div>
            )}
          </>
        )}
      </section>
    </>
  );
}

interface ShareTableProps {
  shares: EmailShare[];
  busy: boolean;
  onRevoke: (share: EmailShare) => void;
}

/** The table of shares: a row each, its cells labelled for the narrow layout. */
function ShareTable({ shares, busy, onRevoke }: ShareTableProps) {
  return (
    <table className="table table-hover align-middle grid email-share-table">
      <thead>
        <tr>
          <th scope="col">Made</th>
          <th scope="col">Sender</th>
          <th scope="col">File</th>
          <th scope="col">Destination</th>
          <th scope="col">Status</th>
          <th scope="col">Size</th>
          <th scope="col">Code requested</th>
          <th scope="col">Sent</th>
          <th scope="col">Expires</th>
          <th scope="col">Downloaded</th>
          <th scope="col">Recipient IP</th>
          <th scope="col">Ended</th>
          <th scope="col">Actions</th>
        </tr>
      </thead>
      <tbody>
        {shares.map((share) => (
          <tr key={share.id}>
            <td data-label="Made">{formatTime(share.created_at)}</td>
            <td data-label="Sender">
              {share.sender}
              {share.sender_email === undefined ? null : <span className="d-block text-body-secondary small">{share.sender_email}</span>}
            </td>
            <td data-label="File" className="email-share-file">
              <a
                className="btn btn-link-row"
                href={routeHref(['buckets', share.bucket], prefixOf(share.key) === '' ? {} : { prefix: prefixOf(share.key) })}
                title="Open the folder the file is in"
              >
                <i className="bi bi-file-earmark" aria-hidden="true" />
                {share.bucket}/{share.key}
              </a>
              <span className="d-block text-body-secondary small" title="The version sent">
                Version {share.version_id}
              </span>
            </td>
            <td data-label="Destination">{share.destination_email}</td>
            <td data-label="Status" className="text-nowrap">
              <span className={`badge ${STATUS_BADGES[share.status]}`}>{STATUS_LABELS[share.status]}</span>
              {share.void_reason === undefined ? null : (
                <span className="d-block text-body-secondary small">{
                    // A reason of a later release is shown as the server names it.
                    (VOID_REASONS as Partial<Record<string, string>>)[share.void_reason] ?? share.void_reason
                  }</span>
              )}
              {share.otp_failures === undefined ? null : (
                <span className="d-block text-body-secondary small">
                  {share.otp_failures === 1 ? '1 wrong password' : `${String(share.otp_failures)} wrong passwords`}
                </span>
              )}
            </td>
            <td data-label="Size" className="text-nowrap">
              {formatBytes(share.size)}
              {share.archive_size === undefined ? null : (
                <span className="d-block text-body-secondary small">ZIP {formatBytes(share.archive_size)}</span>
              )}
            </td>
            <td data-label="Code requested">{formatTime(share.code_requested_at)}</td>
            <td data-label="Sent">{formatTime(share.sent_at)}</td>
            <td data-label="Expires">{formatTime(share.expires_at)}</td>
            <td data-label="Downloaded">{formatTime(share.downloaded_at)}</td>
            <td data-label="Recipient IP">{share.recipient_ip ?? '-'}</td>
            <td data-label="Ended">{formatTime(share.ended_at)}</td>
            <td data-label="Actions">
              {share.status === 'preparing' || share.status === 'sent' ? (
                <ConfirmButton
                  label="Revoke"
                  question={`Revoke the link of ${share.file_name} sent to ${share.destination_email}?`}
                  disabled={busy}
                  onConfirm={() => {
                    onRevoke(share);
                  }}
                />
              ) : (
                '-'
              )}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

/** The folder a key is in, as the object browser's prefix: everything up to its last `/`. */
function prefixOf(key: string): string {
  const slash = key.lastIndexOf('/');
  return slash === -1 ? '' : key.slice(0, slash + 1);
}
