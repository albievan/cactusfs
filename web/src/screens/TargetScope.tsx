import { useCallback, useState } from 'react';

import { api, unwrap } from '../api/client';
import { useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { refused } from '../ui/sections';
import { SubBucketTree } from '../ui/SubBucketTree';

/**
 * What adding an entry to the buckets of a target makes of them (ADR-0056):
 * the entries with it, in the order they were added, and what is said of
 * it. An entry there already is not added again; a sub-bucket whose bucket
 * is listed whole is covered by it and is not added; a bucket added whole
 * takes the place of its sub-buckets that were listed. Whether the API takes
 * the list is the API's to say.
 */
export function withEntry(entries: readonly string[], entry: string): { entries: string[]; said: string } {
  const slash = entry.indexOf('/');
  if (entries.includes(entry)) {
    return { entries: [...entries], said: `${entry} is listed already.` };
  }
  if (slash !== -1) {
    const bucket = entry.slice(0, slash);
    if (entries.includes(bucket)) {
      return { entries: [...entries], said: `${entry} is covered already: the whole of bucket ${bucket} is listed.` };
    }
    // A sub-bucket inside one listed is covered by it too.
    const outer = entries.find((one) => one.includes('/') && entry.startsWith(`${one}/`));
    if (outer !== undefined) {
      return { entries: [...entries], said: `${entry} is covered already: ${outer} is listed.` };
    }
    const inner = entries.filter((one) => one.startsWith(`${entry}/`));
    const kept = entries.filter((one) => !inner.includes(one));
    return {
      entries: [...kept, entry],
      said: inner.length === 0 ? `Added ${entry}.` : `Added ${entry}, which covers ${inner.join(', ')}.`,
    };
  }
  const covered = entries.filter((one) => one.startsWith(`${entry}/`));
  const kept = entries.filter((one) => !covered.includes(one));
  return {
    entries: [...kept, entry],
    said: covered.length === 0 ? `Added ${entry}.` : `Added bucket ${entry} whole, which covers ${covered.join(', ')}.`,
  };
}

function loadBucketNames(signal: AbortSignal): Promise<string[]> {
  return unwrap(api.GET('/buckets', { signal })).then((buckets) => buckets.map((one) => one.name));
}

interface TargetScopeProps {
  /** The entries the field holds now. */
  entries: readonly string[];
  /** While true, nothing is added. */
  disabled: boolean;
  /** Called with the entries once one is added, and with what is said of it. */
  onChange: (entries: string[], said: string) => void;
}

/**
 * Where a webhook or a NATS target is told from, chosen from the tree of a
 * bucket's sub-buckets (ADR-0056 item 1): a bucket, then the bucket itself
 * or a sub-bucket at any depth, added to the list beside it one at a time -
 * so a target may be told of several sub-buckets of several buckets. Closed
 * at first; opened, it lists the buckets the caller may see. A target that
 * replicates to another deployment is scoped to whole buckets only, and is
 * not offered this. Who may see which bucket, and whether a sub-bucket is
 * there, are the API's to say.
 */
export function TargetScope({ entries, disabled, onChange }: TargetScopeProps) {
  const [open, setOpen] = useState(false);
  if (!open) {
    return (
      <div className="field-full">
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          disabled={disabled}
          title="Choose a bucket or a sub-bucket of one from its tree, and add it to the list"
          onClick={() => {
            setOpen(true);
          }}
        >
          <i className="bi bi-diagram-3" aria-hidden="true" /> <span className="btn-text">Choose from the tree of sub-buckets</span>
        </button>
      </div>
    );
  }
  return (
    <ScopePicker
      entries={entries}
      disabled={disabled}
      onChange={onChange}
      onClose={() => {
        setOpen(false);
      }}
    />
  );
}

function ScopePicker({ entries, disabled, onChange, onClose }: TargetScopeProps & { onClose: () => void }) {
  const load = useCallback((signal: AbortSignal) => loadBucketNames(signal), []);
  const buckets = useLoad(load);
  const [bucket, setBucket] = useState('');
  const [path, setPath] = useState('');
  const entry = bucket === '' ? '' : path === '' ? bucket : `${bucket}/${path}`;

  return (
    <div className="field-full card card-body" role="group" aria-label="Choose where the target is told from">
      {buckets.data === undefined && buckets.loading ? <Loading /> : null}
      {buckets.data === undefined && refused(buckets.error) ? (
        <p className="bucket-facts-note">You may not list the buckets: type the names in the field.</p>
      ) : buckets.error === null ? null : (
        <ProblemNotice error={buckets.error} />
      )}
      {buckets.data === undefined ? null : buckets.data.length === 0 ? (
        <p className="bucket-facts-note">There is no bucket to choose.</p>
      ) : (
        <>
          <label className="field">
            <span>Bucket</span>
            <select
              className="form-select"
              name="scope_bucket"
              value={bucket}
              disabled={disabled}
              onChange={(event) => {
                setBucket(event.target.value);
                setPath('');
              }}
            >
              <option value="">Choose a bucket</option>
              {buckets.data.map((name) => (
                <option key={name} value={name}>
                  {name}
                </option>
              ))}
            </select>
          </label>
          {bucket === '' ? null : (
            <SubBucketTree
              bucket={bucket}
              value={path}
              disabled={disabled}
              label={`Where in bucket ${bucket} the target is told from`}
              crumbsLabel="Where the target is told from"
              onChange={(chosen) => {
                setPath(chosen);
              }}
            />
          )}
        </>
      )}
      <div className="d-flex flex-wrap gap-2">
        <button
          type="button"
          className="btn btn-outline-primary btn-sm"
          disabled={disabled || entry === ''}
          title="Add what is chosen to the buckets of the target"
          onClick={() => {
            const next = withEntry(entries, entry);
            onChange(next.entries, next.said);
          }}
        >
          <i className="bi bi-plus-lg" aria-hidden="true" />{' '}
          <span className="btn-text">{entry === '' ? 'Add' : path === '' ? `Add bucket ${bucket} whole` : `Add ${entry}`}</span>
        </button>
        <button type="button" className="btn btn-outline-secondary btn-sm" title="Close the tree" onClick={onClose}>
          <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Close the tree</span>
        </button>
      </div>
    </div>
  );
}
