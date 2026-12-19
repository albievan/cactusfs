import { useState } from 'react';

import { api, unwrap, type APIKey } from '../api/client';
import { routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatTime } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { LoadFailure, NO_SUCH_ENDPOINT, refused, Said } from '../ui/sections';

/** What is said to a caller the API refused the list of every key (403). */
export const ALL_KEYS_REFUSED =
  'You may not list every API key: it needs admin:ListAPIKeys on the users as a whole (arn:cactusfs:admin:::user), which cluster-admin and auditor have. The keys of one user are on that user’s page.';

/** What is said of a 404 `NotFound`: the node that answered is of a release before `GET /keys`. */
export const ALL_KEYS_NEED_0_12 =
  'The list of every API key needs every node of the deployment to run 0.12.0: the node that answered is of an older release. Finish the upgrade, then try again.';

/** Every key, and when it was read: whether a key has expired is told against that time. */
interface KeysRead {
  keys: APIKey[];
  readAt: number;
}

async function loadAllKeys(signal: AbortSignal): Promise<KeysRead> {
  const keys = await unwrap(api.GET('/keys', { signal }));
  return { keys, readAt: Date.now() };
}

/** Whether a key had expired when the list was read. */
function expired(key: APIKey, readAt: number): boolean {
  if (key.expires_at === undefined) {
    return false;
  }
  const at = new Date(key.expires_at).getTime();
  return !Number.isNaN(at) && at <= readAt;
}

/**
 * Users › API keys (PLAN AP.7): every API key of the deployment with its
 * owner, never its secret (`GET /keys`), and a way to revoke one. Keys are
 * made on the page of their user. Who may list them all, and revoke which,
 * is the API's to say: a 403 says what is needed, a 404 from a node of an
 * older release that the upgrade is not done.
 */
export function AllApiKeys() {
  const loaded = useLoad(loadAllKeys);
  const action = useAction();
  const [said, setSaid] = useState<string | null>(null);

  const revoke = (key: APIKey) => {
    setSaid(null);
    void action.run(async () => {
      await unwrap(api.DELETE('/keys/{access_key_id}', { params: { path: { access_key_id: key.access_key_id } } }));
      setSaid(`Revoked key ${key.access_key_id} of ${key.owner}.`);
      loaded.reload();
    });
  };

  const data = loaded.data;
  return (
    <section className="card card-body panel" aria-labelledby="all-api-keys">
      <h2 id="all-api-keys">All API keys</h2>
      <p className="text-body-secondary">
        Every API key of the deployment, with the user it belongs to. A key is made on the page of its user, where its
        secret is shown once.
      </p>
      {data === undefined && loaded.loading ? (
        <Loading />
      ) : data === undefined && refused(loaded.error) ? (
        <p className="bucket-facts-note">{ALL_KEYS_REFUSED}</p>
      ) : data === undefined ? (
        <LoadFailure
          error={loaded.error}
          explain={(problem) => (problem.status === 404 && problem.code === NO_SUCH_ENDPOINT ? ALL_KEYS_NEED_0_12 : undefined)}
          onRetry={loaded.reload}
          what="every API key"
        />
      ) : (
        <>
          <ProblemNotice error={action.error ?? loaded.error} />
          <Said text={said} />
          {data.keys.length === 0 ? (
            <p>There are no API keys.</p>
          ) : (
            <div className="table-responsive">
              <KeyTable read={data} busy={action.busy} onRevoke={revoke} />
            </div>
          )}
        </>
      )}
    </section>
  );
}

interface KeyTableProps {
  read: KeysRead;
  busy: boolean;
  onRevoke: (key: APIKey) => void;
}

function KeyTable({ read, busy, onRevoke }: KeyTableProps) {
  return (
    <table className="table table-hover align-middle grid">
      <thead>
        <tr>
          <th scope="col">Access key ID</th>
          <th scope="col">Owner</th>
          <th scope="col">Description</th>
          <th scope="col">Created</th>
          <th scope="col">Expires</th>
          <th scope="col">Last used</th>
          <th scope="col">State</th>
          <th scope="col">Actions</th>
        </tr>
      </thead>
      <tbody>
        {read.keys.map((key) => {
          const gone = expired(key, read.readAt);
          return (
            <tr key={key.access_key_id}>
              <td data-label="Access key ID" className="text-nowrap">
                <code>{key.access_key_id}</code>
              </td>
              <td data-label="Owner" className="text-nowrap">
                <a
                  className="btn btn-link-row"
                  href={routeHref(['users', key.owner])}
                  title="Open the user this key belongs to: their roles, groups and keys"
                >
                  <i className="bi bi-person" aria-hidden="true" />
                  {key.owner}
                </a>
              </td>
              <td data-label="Description">{key.description || '-'}</td>
              <td data-label="Created">{formatTime(key.created_at)}</td>
              <td data-label="Expires">{key.expires_at === undefined ? 'Never' : formatTime(key.expires_at)}</td>
              <td data-label="Last used">{key.last_used_at === undefined ? 'Never' : formatTime(key.last_used_at)}</td>
              <td data-label="State" className="text-nowrap">
                <span className={`badge ${gone ? 'text-bg-secondary' : 'text-bg-success'}`}>{gone ? 'Expired' : 'Active'}</span>
              </td>
              <td data-label="Actions">
                <ConfirmButton
                  label="Revoke"
                  question={`Revoke key ${key.access_key_id} of ${key.owner}?`}
                  disabled={busy}
                  onConfirm={() => {
                    onRevoke(key);
                  }}
                />
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}
