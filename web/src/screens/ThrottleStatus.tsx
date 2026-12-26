import { useCallback, useId, useState } from 'react';

import { api, unwrap } from '../api/client';
import { usePolling, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { LoadFailure, olderNode, refused } from '../ui/sections';
import { SCOPE_LABELS, type ThrottleNodeStatus, type ThrottleScope } from './throttleWords';

// Settings › Platform › Throttling › Status (ADR-0059 item 31, PLAN BR.16):
// how throttling stands on every node, asked again every 5 s while the page
// is shown, with the nodes that did not answer named. The busiest keys -
// users and addresses, personal data - are asked for only when the toggle
// is on; the API decides whether the caller may see them.

/** How often the status is asked for again. */
export const THROTTLE_STATUS_EVERY_MS = 5000;

const STATUS_ON_AN_OLDER_NODE = olderNode('The status of throttling is');

const SCOPES: ThrottleScope[] = ['user', 'access_key', 'address', 'bucket', 'sub_bucket'];

/** The status of throttling on every node. */
export function ThrottleStatusPanel() {
  const id = useId();
  const [top, setTop] = useState(false);
  const load = useCallback((signal: AbortSignal) => unwrap(api.GET('/throttling/status', { params: { query: { top } }, signal })), [top]);
  const loaded = useLoad(load);
  usePolling(loaded.reload, THROTTLE_STATUS_EVERY_MS);
  const status = loaded.data;

  return (
    <section aria-labelledby={`${id}-heading`}>
      <h2 id={`${id}-heading`}>Status</h2>
      <div className="form-check form-switch mb-3">
        <input
          id={`${id}-top`}
          className="form-check-input"
          type="checkbox"
          role="switch"
          checked={top}
          onChange={(event) => {
            setTop(event.target.checked);
          }}
        />
        <label className="form-check-label" htmlFor={`${id}-top`}>
          Show the busiest keys (users and addresses are personal data)
        </label>
      </div>
      {status === undefined && loaded.loading ? <Loading /> : null}
      {status === undefined && refused(loaded.error) ? (
        <p className="bucket-facts-note">You may not read the status of throttling (it needs admin:GetThrottleStatus).</p>
      ) : status === undefined && loaded.error !== null ? (
        <LoadFailure
          error={loaded.error}
          explain={STATUS_ON_AN_OLDER_NODE}
          onRetry={loaded.reload}
          what="the status of throttling"
        />
      ) : null}
      {status === undefined ? null : (
        <>
          {status.unanswered.length === 0 ? null : (
            <div className="alert alert-warning" role="status">
              Did not answer: {status.unanswered.join(', ')}. Their throttling is not shown.
            </div>
          )}
          <table className="table align-middle grid" aria-label="Throttling on each node">
            <thead>
              <tr>
                <th scope="col">Node</th>
                <th scope="col">Enforcing</th>
                <th scope="col">Revision</th>
                <th scope="col">Gateways</th>
                <th scope="col">Queued</th>
                <th scope="col">Admitted</th>
                <th scope="col">Refused</th>
                <th scope="col">Wait p50 / p95 / max</th>
                <th scope="col">Limiters</th>
              </tr>
            </thead>
            <tbody>
              {status.nodes.map((node) => (
                <NodeRow key={node.node} node={node} />
              ))}
            </tbody>
          </table>
          {top ? <TopKeys nodes={status.nodes} /> : null}
        </>
      )}
    </section>
  );
}

/** Whether a node enforces, in words. */
function enforcingWords(node: ThrottleNodeStatus): string {
  if (!node.enforcing) {
    return 'No - break glass, or below metadata level 20';
  }
  return node.enabled ? 'Yes' : 'Yes, but the settings are off';
}

function NodeRow({ node }: { node: ThrottleNodeStatus }) {
  const c = node.counters;
  const refusedCount = c.refused_queue_off + c.refused_wait + c.refused_full;
  return (
    <tr>
      <td data-label="Node">{node.node}</td>
      <td data-label="Enforcing">{enforcingWords(node)}</td>
      <td data-label="Revision">{node.revision}</td>
      <td data-label="Gateways">{node.gateways}</td>
      <td data-label="Queued">
        {node.queued} of {node.capacity}
      </td>
      <td data-label="Admitted">
        {c.admitted + c.admitted_after_wait}
        {c.admitted_after_wait === 0 ? '' : ` (${String(c.admitted_after_wait)} after a wait)`}
      </td>
      <td data-label="Refused" title={`Queue off ${String(c.refused_queue_off)}, wait too long ${String(c.refused_wait)}, full ${String(c.refused_full)}; left while waiting ${String(c.cancelled)}`}>
        {refusedCount}
      </td>
      <td data-label="Wait p50 / p95 / max">
        {node.wait_ms.p50} / {node.wait_ms.p95} / {node.wait_ms.max} ms
      </td>
      <td data-label="Limiters">
        {node.limiters}
        {node.overflow === true ? ' (full: new keys share an overflow limiter)' : ''}
      </td>
    </tr>
  );
}

/** The busiest keys of each node, by scope. */
function TopKeys({ nodes }: { nodes: ThrottleNodeStatus[] }) {
  const id = useId();
  return (
    <section aria-labelledby={`${id}-top`}>
      <h3 id={`${id}-top`}>Busiest keys</h3>
      {nodes.map((node) => {
        const keys = node.top ?? [];
        return (
          <div key={node.node}>
            <h4>{node.node}</h4>
            {keys.length === 0 ? (
              <p>No busy keys since the last sweep.</p>
            ) : (
              <table className="table table-sm align-middle grid" aria-label={`Busiest keys on ${node.node}`}>
                <thead>
                  <tr>
                    <th scope="col">Scope</th>
                    <th scope="col">Key</th>
                    <th scope="col">Requests</th>
                    <th scope="col">Waiting</th>
                  </tr>
                </thead>
                <tbody>
                  {SCOPES.flatMap((scope) =>
                    keys
                      .filter((k) => k.scope === scope)
                      .map((k) => (
                        <tr key={`${k.scope}:${k.key}`}>
                          <td data-label="Scope">{SCOPE_LABELS[k.scope]}</td>
                          <td data-label="Key">
                            <code>{k.key}</code>
                          </td>
                          <td data-label="Requests">{k.requests}</td>
                          <td data-label="Waiting">{k.queued}</td>
                        </tr>
                      )),
                  )}
                </tbody>
              </table>
            )}
          </div>
        );
      })}
    </section>
  );
}
