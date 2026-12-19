import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from 'react';

import {
  api,
  unwrap,
  type PolicyDocument,
  type PolicyFault,
  type SubBucket,
  type SubBucketSummary,
} from '../api/client';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatPolicyDocument, formatTime, POLICY_SIZE_HINT, typedPolicy, type TypedPolicy } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { PolicyBuilder } from '../ui/PolicyBuilder';
import {
  askAtSave,
  CHANGED_WHILE_CHECKED,
  checkingOf,
  NOT_SAVED_NOTICE,
  usePolicyTools,
  usePolicyValidation,
  useRefusal,
  useSharedPolicyTools,
  type PolicyTools,
} from '../ui/policyHooks';
import { ProblemNotice } from '../ui/ProblemNotice';
import { firstOf, Fold, LoadFailure, olderNode, onCode, refused } from '../ui/sections';
import {
  canHoldSubBuckets,
  childPath,
  depthOf,
  FOLDER_PAGE_SIZE,
  makeFolderSubBucket,
  MAX_SUB_BUCKET_PATH_BYTES,
  pathOf,
  readLevelFolders,
  SUB_BUCKET_PAGE_SIZE,
  unregisteredFolders,
  useDebounced,
  useSubBucketDepth,
  useSubBucketPages,
  useSubBucketsChanged,
  type SubBucketPages,
} from '../ui/subBucketPages';
import { PathCrumbs } from '../ui/SubBucketTree';
import { bucketArn, CopyableName } from './BucketLinks';
import { BucketPolicyEditor } from './BucketPolicyEditor';

/** The rule of a sub-bucket's name, as the contract has it (`SubBucketNameValue`): one level of a path. */
export const SUB_BUCKET_NAME_RULE =
  "1 to 63 lower-case letters, digits and hyphens, beginning and ending with a letter or digit: one level, without a slash. A sub-bucket inside another is made from that one's details.";

/**
 * How many sub-buckets a bucket could have before metadata level 11 lifted
 * the limit (ADR-0017, ADR-0043). It is only said, of a refusal: the API counts.
 */
const MOST_SUB_BUCKETS_BEFORE_LEVEL_11 = 10;

const SUB_BUCKETS_ON_AN_OLDER_NODE = olderNode('Sub-buckets are');
const POLICIES_ON_AN_OLDER_NODE = olderNode('Bucket policies are');

/** The key that makes a fresh editor whenever the document it shows changes. */
function editorKey(document: PolicyDocument | undefined): string {
  return document === undefined ? '-' : formatPolicyDocument(document);
}

/**
 * The policy of a bucket (ADR-0011), folded until it is asked for: made,
 * changed and removed (after a question) with the policy builder beside its
 * JSON. What the caller may read, set or remove is the API's to say.
 */
export function BucketPolicySection({ bucket }: { bucket: string }) {
  return (
    <Fold title="Bucket policy" what="the policy of this bucket">
      <BucketPolicyBody bucket={bucket} />
    </Fold>
  );
}

function BucketPolicyBody({ bucket }: { bucket: string }) {
  const load = useCallback(
    (signal: AbortSignal) => unwrap(api.GET('/buckets/{bucket}/policy', { params: { path: { bucket } }, signal })),
    [bucket],
  );
  const policy = useLoad(load);
  const action = useAction();
  // The catalogue, read once for the page when a policy is first touched, never as it is shown.
  const tools = useSharedPolicyTools();

  if (policy.data === undefined && policy.loading) {
    return <Loading />;
  }
  if (policy.data === undefined && !refused(policy.error)) {
    return (
      <LoadFailure
        error={policy.error}
        explain={POLICIES_ON_AN_OLDER_NODE}
        onRetry={policy.reload}
        what="the policy of this bucket"
      />
    );
  }

  const document = policy.data?.document;
  const save = async (typed: TypedPolicy) => {
    await unwrap(
      api.PUT('/buckets/{bucket}/policy', {
        params: { path: { bucket } },
        body: { document: typed.document },
        bodySerializer: () => typed.body,
      }),
    );
    policy.reload();
  };
  const remove = async () => {
    await unwrap(api.DELETE('/buckets/{bucket}/policy', { params: { path: { bucket } } }));
    policy.reload();
  };

  return (
    <>
      {policy.data === undefined ? (
        <p className="bucket-facts-note">
          You may not read the policy of this bucket. A policy saved here replaces the one it has.
        </p>
      ) : document === undefined ? (
        <p className="bucket-facts-note">
          This bucket has no policy: only the policies of the callers decide what they may do with it.
        </p>
      ) : null}
      {policy.data !== undefined && policy.error !== null ? (
        <LoadFailure
          error={policy.error}
          explain={POLICIES_ON_AN_OLDER_NODE}
          onRetry={policy.reload}
          what="the policy of this bucket"
        />
      ) : null}
      <BucketPolicyEditor
        key={editorKey(document)}
        place={{ kind: 'bucket', bucket }}
        label={`Policy of bucket ${bucket} as JSON`}
        initial={document}
        tools={tools}
        action={action}
        explain={POLICIES_ON_AN_OLDER_NODE}
        saveTitle="Set this policy in place of the one the bucket has"
        onSave={save}
        // Offered whenever there may be a policy to remove: one the caller
        // may not read may still be one they may remove.
        remove={
          policy.data !== undefined && document === undefined
            ? undefined
            : {
                question: `Remove the policy of bucket ${bucket}?`,
                run: remove,
              }
        }
      />
    </>
  );
}

/**
 * The sub-buckets of a bucket (ADR-0017), folded until they are asked for:
 * the list, a sub-bucket's policy, creating one and deleting an empty one.
 * The API decides who may see and change what; the console shows what it
 * was told, and says so where it was refused.
 */
export function SubBucketsSection({ bucket }: { bucket: string }) {
  return (
    <Fold title="Sub-buckets" what="the sub-buckets of this bucket">
      <SubBucketsBody bucket={bucket} />
    </Fold>
  );
}

function SubBucketsBody({ bucket }: { bucket: string }) {
  // The beginning of the names shown: a bucket may have thousands of sub-buckets.
  const [filter, setFilter] = useState('');
  // Asked for once the typing stops, not at every key.
  const asked = useDebounced(filter);
  const list = useSubBucketPages(bucket, asked);
  const changed = useSubBucketsChanged();
  const removal = useAction();
  // The catalogue, read once for the page when a policy is first touched, never as it is shown.
  const tools = useSharedPolicyTools();
  const [open, setOpen] = useState<string | null>(null);
  // What holds the list: where the keyboard goes back to from a closed panel.
  const listRef = useRef<HTMLDivElement>(null);
  // The sub-bucket the last deletion was of: what its error is said of.
  const [deleting, setDeleting] = useState('');
  const shown = list.items;

  const remove = (name: string) => {
    setDeleting(name);
    void removal.run(async () => {
      try {
        await unwrap(api.DELETE('/buckets/{bucket}/subbuckets/{name}', { params: { path: { bucket, name } } }));
        setOpen((current) => (current === name ? null : current));
        // The row, with the button the keyboard was on, goes: the list takes it.
        listRef.current?.focus();
      } finally {
        // Deleted or not, the list says what is there now - and so do the folders of the object browser.
        list.reload();
        changed();
      }
    });
  };

  // Closed, a panel hands the keyboard back to the button that opened it, or
  // to the list when that row is no longer there.
  const close = (name: string) => {
    setOpen(null);
    const opener = [...(listRef.current?.querySelectorAll<HTMLButtonElement>('button[data-sub-bucket]') ?? [])].find(
      (button) => button.dataset.subBucket === name,
    );
    (opener ?? listRef.current)?.focus();
  };

  const explainDeletion = firstOf(
    SUB_BUCKETS_ON_AN_OLDER_NODE,
    onCode(
      'SubBucketNotEmpty',
      notEmptyWords(deleting),
    ),
    onCode('NoSuchSubBucket', `Sub-bucket ${deleting} is not there any more.`),
  );

  return (
    <>
      <p className="form-hint">
        A sub-bucket is a named first-level prefix of the bucket: its objects are the keys that begin with its name and
        a slash, and S3 clients address them as keys of the bucket. A bucket may have any number of them, each with a
        policy of its own; they are listed a page at a time. A sub-bucket may hold sub-buckets of its own, as deep as
        the deployment allows: open one to see and make them.
      </p>
      <label className="field sub-bucket-filter">
        <span>Names beginning with</span>
        <input
          className="form-control"
          type="search"
          name="sub_bucket_filter"
          maxLength={63}
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          value={filter}
          onChange={(event) => {
            setFilter(event.target.value);
          }}
        />
      </label>
      <div
        ref={listRef}
        className="sub-bucket-list"
        role="region"
        aria-label={`Sub-buckets of bucket ${bucket}`}
        tabIndex={-1}
      >
        <SubBucketList
          list={shown}
          filter={asked}
          loading={list.loading}
          error={list.error}
          onRetry={list.reload}
          busy={removal.busy}
          onOpen={setOpen}
          onDelete={remove}
        />
        <LoadMoreSubBuckets pages={list} />
      </div>
      <ProblemNotice error={removal.error} explain={explainDeletion} />
      <FoldersNotSubBuckets bucket={bucket} pages={list} filter={asked} />
      {open === null ? null : (
        <SubBucketPanel
          key={open}
          bucket={bucket}
          name={open}
          tools={tools}
          onClose={() => {
            close(open.split('/')[0] ?? open);
          }}
          onOpen={setOpen}
          onChanged={list.reload}
        />
      )}
      <CreateSubBucket bucket={bucket} shown={shown} tools={tools} onCreated={list.reload} />
    </>
  );
}

/** What is said of a sub-bucket that is not deleted because something is in it (409 `SubBucketNotEmpty`). */
function notEmptyWords(path: string): string {
  return `Sub-bucket ${path} is not empty: the bucket holds objects, older versions, delete markers or uploads in progress under "${path}/", or a sub-bucket inside it. Only an empty sub-bucket is deleted, and its keys are never deleted with it: delete them, and the sub-buckets inside it, first.`;
}

/**
 * The button that asks for the next page of sub-buckets, where one follows,
 * and why the last ask failed.
 */
export function LoadMoreSubBuckets({ pages }: { pages: SubBucketPages }) {
  if (pages.items === undefined) {
    return null;
  }
  return (
    <>
      {pages.moreError === null ? null : (
        <LoadFailure
          error={pages.moreError}
          explain={SUB_BUCKETS_ON_AN_OLDER_NODE}
          onRetry={pages.loadMore}
          what="the next sub-buckets of this bucket"
        />
      )}
      {pages.more && pages.moreError === null ? (
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          title="Show the sub-buckets that follow those shown"
          disabled={pages.loadingMore}
          onClick={pages.loadMore}
        >
          <i className="bi bi-chevron-double-down" aria-hidden="true" />{' '}
          <span className="btn-text">{pages.loadingMore ? 'Loading…' : 'Load more'}</span>
        </button>
      ) : null}
    </>
  );
}

interface SubBucketListProps {
  list: SubBucketSummary[] | undefined;
  /** The sub-bucket the list is of; "" for the first level. Open and Delete are given whole paths. */
  parent?: string;
  /** The beginning of the names asked for; empty for every name. */
  filter: string;
  loading: boolean;
  error: unknown;
  onRetry: () => void;
  busy: boolean;
  onOpen: (name: string) => void;
  onDelete: (name: string) => void;
}

/** The list of sub-buckets, or what is said in its place. */
function SubBucketList({ list, parent = '', filter, loading, error, onRetry, busy, onOpen, onDelete }: SubBucketListProps) {
  if (list === undefined) {
    if (loading) {
      return <Loading />;
    }
    if (refused(error)) {
      // Not a failure: the API shows a caller who can see nothing of the
      // bucket none of its sub-buckets, and does not say whether it is there.
      return (
        <p className="bucket-facts-note">
          {parent === '' ? 'You may not see the sub-buckets of this bucket.' : `You may not see the sub-buckets of ${parent}.`}
        </p>
      );
    }
    return (
      <LoadFailure
        error={error}
        explain={SUB_BUCKETS_ON_AN_OLDER_NODE}
        onRetry={onRetry}
        what="the sub-buckets of this bucket"
      />
    );
  }
  const failed =
    error === null ? null : (
      <LoadFailure
        error={error}
        explain={SUB_BUCKETS_ON_AN_OLDER_NODE}
        onRetry={onRetry}
        what="the sub-buckets of this bucket"
      />
    );
  if (list.length === 0) {
    return (
      <>
        {failed}
        <p>
          {filter === ''
            ? parent === ''
              ? 'There are no sub-buckets you may see.'
              : `There are no sub-buckets you may see inside ${parent}.`
            : `There are no sub-buckets you may see whose names begin with ${filter}.`}
        </p>
      </>
    );
  }
  return (
    <>
      {failed}
      <table className="table table-hover align-middle grid">
        <thead>
          <tr>
            <th scope="col">Name</th>
            <th scope="col">Created</th>
            <th scope="col">Actions</th>
          </tr>
        </thead>
        <tbody>
          {list.map((sub) => {
            const path = pathOf(sub);
            return (
              <tr key={path}>
                <td data-label="Name">{sub.name}</td>
                <td data-label="Created">{formatTime(sub.created_at)}</td>
                <td data-label="Actions">
                  <span className="d-flex flex-wrap gap-2">
                    <button
                      type="button"
                      className="btn btn-outline-secondary"
                      aria-label={`Open sub-bucket ${path}`}
                      data-sub-bucket={path}
                      title="Show and change the policy of this sub-bucket, and the sub-buckets inside it"
                      onClick={() => {
                        onOpen(path);
                      }}
                    >
                      <i className="bi bi-shield-lock" aria-hidden="true" /> <span className="btn-text">Open</span>
                    </button>
                    <ConfirmButton
                      label="Delete"
                      question={`Delete sub-bucket ${path}? Its keys are not deleted with it.`}
                      disabled={busy}
                      onConfirm={() => {
                        onDelete(path);
                      }}
                    />
                  </span>
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </>
  );
}

interface SubBucketPanelProps {
  bucket: string;
  name: string;
  /** The node's catalogue, read once for the section. */
  tools: PolicyTools;
  onClose: () => void;
  /** Opens another sub-bucket in its place: one inside it, or one it is in. */
  onOpen: (path: string) => void;
  /** Called once the sub-bucket changed, so that the list is read again. */
  onChanged: () => void;
}

/**
 * One sub-bucket: where it is, when it was made, and its policy, shown,
 * changed and removed; and the sub-buckets inside it (ADR-0039). Opened, it
 * takes the keyboard to its heading and is scrolled into view.
 */
function SubBucketPanel({ bucket, name, tools, onClose, onOpen, onChanged }: SubBucketPanelProps) {
  const headingId = useId();
  const heading = useRef<HTMLHeadingElement>(null);
  // The sub-bucket a Save or a Remove made anew, when it had been deleted
  // since it was shown: a PUT creates a sub-bucket that is not there.
  const [recreated, setRecreated] = useState<SubBucket | null>(null);
  useEffect(() => {
    const shownHeading = heading.current;
    if (shownHeading === null) {
      return;
    }
    shownHeading.focus();
    // Not every engine has it (jsdom has not); focus alone scrolls in a browser.
    if (typeof shownHeading.scrollIntoView === 'function') {
      shownHeading.scrollIntoView({ block: 'nearest' });
    }
  }, []);
  const load = useCallback(
    (signal: AbortSignal) =>
      unwrap(api.GET('/buckets/{bucket}/subbuckets/{name}', { params: { path: { bucket, name } }, signal })),
    [bucket, name],
  );
  const sub = useLoad(load);
  const action = useAction();
  const explain = firstOf(
    SUB_BUCKETS_ON_AN_OLDER_NODE,
    onCode('NoSuchSubBucket', `Sub-bucket ${name} is not there any more.`),
  );
  const close = (
    <button type="button" className="btn btn-outline-secondary" onClick={onClose} title="Close this sub-bucket">
      <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Close</span>
    </button>
  );

  let body: ReactNode;
  if (sub.data === undefined && sub.loading) {
    body = <Loading />;
  } else if (sub.data === undefined && !refused(sub.error)) {
    body = (
      <>
        <LoadFailure error={sub.error} explain={explain} onRetry={sub.reload} what={`sub-bucket ${name}`} />
        <div className="d-flex flex-wrap gap-2">{close}</div>
      </>
    );
  } else {
    const policy = sub.data?.policy;
    const shownCreated = sub.data?.created_at;
    // A PUT replaces what the sub-bucket is: with a policy it sets it, and
    // without one it removes the one it had (the contract's SubBucketPut).
    // It also creates a sub-bucket that is not there: one deleted since it
    // was shown comes back. Its time of creation in the answer then differs
    // from the one shown - as it does when someone else deleted and created
    // it meanwhile, or when the server could not read it back (it answers
    // the time of the request) - so what is said is what was seen, not who
    // caused it. Until the contract has a precondition (open for Albie), it is
    // said rather than prevented; one the caller may not read has no time
    // shown, and nothing can be told of it.
    const put = async (raw: string, document: PolicyDocument | undefined) => {
      setRecreated(null);
      const answer = await unwrap(
        api.PUT('/buckets/{bucket}/subbuckets/{name}', {
          params: { path: { bucket, name } },
          body: document === undefined ? {} : { policy: document },
          bodySerializer: () => raw,
        }),
      );
      if (shownCreated !== undefined && answer.created_at !== shownCreated) {
        setRecreated(answer);
      }
      sub.reload();
      onChanged();
    };
    body = (
      <>
        {sub.data === undefined ? (
          <p className="bucket-facts-note">
            You may not read the policy of this sub-bucket. A policy saved here replaces the one it has.
          </p>
        ) : (
          <p className="bucket-facts-note">
            Created {formatTime(sub.data.created_at)}.{' '}
            {policy === undefined
              ? 'It has no policy of its own: the policy of the bucket and those of the callers decide.'
              : 'Its policy is weighed with that of the bucket and those of the callers: a deny in any refuses.'}
          </p>
        )}
        <p className="bucket-facts-note">
          Its objects' resource name:{' '}
          <CopyableName value={`${bucketArn(bucket)}/${name}/*`} label={`the resource name of the objects of ${name}`} />
        </p>
        {sub.data !== undefined && sub.error !== null ? (
          <LoadFailure error={sub.error} explain={explain} onRetry={sub.reload} what={`sub-bucket ${name}`} />
        ) : null}
        <BucketPolicyEditor
          key={editorKey(policy)}
          place={{ kind: 'sub-bucket', bucket, subBucket: name }}
          label={`Policy of sub-bucket ${name} as JSON`}
          initial={policy}
          tools={tools}
          action={action}
          explain={explain}
          saveTitle="Set this policy in place of the one the sub-bucket has"
          onSave={(typed) => put(typed.body, typed.document)}
          remove={
            sub.data !== undefined && policy === undefined
              ? undefined
              : {
                  question: `Remove the policy of sub-bucket ${name}?`,
                  run: () => put('{}', undefined),
                }
          }
        >
          {close}
        </BucketPolicyEditor>
      </>
    );
  }

  return (
    <section className="bucket-subsection" aria-labelledby={headingId}>
      <h4 id={headingId} ref={heading} tabIndex={-1}>
        Sub-bucket {name}
      </h4>
      {name.includes('/') ? (
        <PathCrumbs
          bucket={bucket}
          path={name}
          label={`Where sub-bucket ${name} is`}
          onPick={(path) => {
            if (path === '') {
              onClose();
            } else {
              onOpen(path);
            }
          }}
        />
      ) : null}
      {/* In the page before there is anything to say, so that it is announced when there is. */}
      <div className="notice-region" role="status">
        {recreated === null ? null : <Recreated bucket={bucket} sub={recreated} />}
      </div>
      {body}
      <NestedSubBuckets bucket={bucket} parent={name} tools={tools} onOpen={onOpen} />
    </section>
  );
}

interface NestedSubBucketsProps {
  bucket: string;
  /** The sub-bucket whose sub-buckets are shown. */
  parent: string;
  tools: PolicyTools;
  onOpen: (path: string) => void;
}

/**
 * The sub-buckets inside a sub-bucket (ADR-0039), folded until they are
 * asked for: listed a page at a time with a filter, opened and deleted as
 * those of the bucket are, and a new one made inside it while the
 * deployment's depth allows one there. Whether the caller may is the API's
 * to say; where the depth cannot be read, the API decides that too.
 */
function NestedSubBuckets({ bucket, parent, tools, onOpen }: NestedSubBucketsProps) {
  const bodyId = useId();
  const [open, setOpen] = useState(false);
  return (
    <div className="nested-sub-buckets">
      <h5 className="bucket-subsection-heading">
        <button
          type="button"
          className="bucket-details-toggle"
          aria-expanded={open}
          aria-controls={bodyId}
          title={open ? `Hide the sub-buckets inside ${parent}` : `Show the sub-buckets inside ${parent}`}
          onClick={() => {
            setOpen(!open);
          }}
        >
          <i className={`bi ${open ? 'bi-chevron-down' : 'bi-chevron-right'}`} aria-hidden="true" />
          Sub-buckets inside {parent}
        </button>
      </h5>
      <div id={bodyId} hidden={!open}>
        {open ? <NestedSubBucketsBody bucket={bucket} parent={parent} tools={tools} onOpen={onOpen} /> : null}
      </div>
    </div>
  );
}

function NestedSubBucketsBody({ bucket, parent, tools, onOpen }: NestedSubBucketsProps) {
  const [filter, setFilter] = useState('');
  const asked = useDebounced(filter);
  const list = useSubBucketPages(bucket, asked, SUB_BUCKET_PAGE_SIZE, parent);
  const changed = useSubBucketsChanged();
  const depth = useSubBucketDepth();
  const removal = useAction();
  const [deleting, setDeleting] = useState('');
  const remove = (path: string) => {
    setDeleting(path);
    void removal.run(async () => {
      try {
        await unwrap(api.DELETE('/buckets/{bucket}/subbuckets/{name}', { params: { path: { bucket, name: path } } }));
      } finally {
        list.reload();
        changed();
      }
    });
  };
  const explainDeletion = firstOf(
    SUB_BUCKETS_ON_AN_OLDER_NODE,
    onCode('SubBucketNotEmpty', notEmptyWords(deleting)),
    onCode('NoSuchSubBucket', `Sub-bucket ${deleting} is not there any more.`),
  );
  // With no limit (ADR-0047, maxDepth Infinity) only the bytes of the path bound it.
  const full = depth.maxDepth !== undefined && !canHoldSubBuckets(parent, depth.maxDepth);
  const fullWords =
    depth.maxDepth !== undefined && depthOf(parent) >= depth.maxDepth
      ? `Sub-bucket ${parent} is at level ${String(depthOf(parent))}, the deepest this deployment allows (Settings › Sub-buckets): nothing can be made inside it.`
      : `The path of sub-bucket ${parent} has ${String(parent.length)} bytes: a sub-bucket inside it would pass the ${String(MAX_SUB_BUCKET_PATH_BYTES)} bytes a path may have, so nothing can be made inside it.`;
  return (
    <>
      <label className="field sub-bucket-filter">
        <span>Names beginning with</span>
        <input
          className="form-control"
          type="search"
          name="nested_sub_bucket_filter"
          aria-label={`Sub-buckets inside ${parent} whose names begin with`}
          maxLength={63}
          autoCapitalize="none"
          autoComplete="off"
          spellCheck={false}
          value={filter}
          onChange={(event) => {
            setFilter(event.target.value);
          }}
        />
      </label>
      <div className="sub-bucket-list" role="region" aria-label={`Sub-buckets inside ${parent}`}>
        <SubBucketList
          list={list.items}
          parent={parent}
          filter={asked}
          loading={list.loading}
          error={list.error}
          onRetry={list.reload}
          busy={removal.busy}
          onOpen={onOpen}
          onDelete={remove}
        />
        <LoadMoreSubBuckets pages={list} />
      </div>
      <ProblemNotice error={removal.error} explain={explainDeletion} />
      {depth.loading ? null : full ? (
        <p className="bucket-facts-note">{fullWords}</p>
      ) : (
        <>
          <FoldersNotSubBuckets bucket={bucket} parent={parent} pages={list} filter={asked} />
          <CreateSubBucket bucket={bucket} parent={parent} shown={list.items} tools={tools} onCreated={list.reload} />
        </>
      )}
    </>
  );
}

/** What is said of what a folder is, and what making it a sub-bucket does. */
export const FOLDER_WORDS =
  'A folder is made by uploads and has no policy of its own; making it a sub-bucket keeps its objects where they are and lets it have one.';

interface FoldersNotSubBucketsProps {
  bucket: string;
  /** The sub-bucket whose folders are shown; "" (the default) for the top of the bucket. */
  parent?: string;
  /** The sub-buckets of the level as far as they were read: a folder among them is not offered. */
  pages: SubBucketPages;
  /** The beginning of the names the sub-buckets were asked for: the folders shown begin with it too. */
  filter: string;
}

/**
 * The folders of a level that are not sub-buckets (Albie, 2026-12-18): the
 * common prefixes of the first page of the level's listing whose names a
 * sub-bucket could have, less those the sub-buckets read already are. Each
 * is made a sub-bucket, with no policy, by the call the form "Create a
 * sub-bucket" makes, create only; its objects stay where they are. Shown
 * once the sub-buckets were read. Whether the caller may list the bucket,
 * and create there, is the API's to say: a caller who may not list it is
 * shown no folders.
 */
function FoldersNotSubBuckets({ bucket, parent = '', pages, filter }: FoldersNotSubBucketsProps) {
  const headingId = useId();
  const load = useCallback((signal: AbortSignal) => readLevelFolders(bucket, parent, signal), [bucket, parent]);
  const folders = useLoad(load);
  const action = useAction();
  const changed = useSubBucketsChanged();
  // The folder the last making was of: what its error is said of.
  const [making, setMaking] = useState('');
  const [made, setMade] = useState('');
  const where = parent === '' ? `bucket ${bucket}` : parent;

  if (pages.items === undefined) {
    return null;
  }
  if (folders.data === undefined) {
    if (folders.loading || refused(folders.error)) {
      return null;
    }
    return (
      <p className="bucket-facts-note">
        The folders of {where} could not be read.{' '}
        <button
          type="button"
          className="btn btn-link btn-sm p-0 align-baseline"
          title={`Read the folders of ${where} again`}
          onClick={folders.reload}
        >
          Read the folders again
        </button>
      </p>
    );
  }

  const registered = pages.items;
  const offered = unregisteredFolders(folders.data.names, registered, pages.more, filter);
  // Folders after the last sub-bucket read, left out until the sub-buckets that follow are read.
  const known = new Set(registered.map((one) => one.name));
  const last = registered.at(-1)?.name;
  const held =
    pages.more && folders.data.names.some((name) => !known.has(name) && name.startsWith(filter) && !offered.includes(name));
  const truncated = folders.data.truncated;
  if (offered.length === 0 && !held && !truncated && made === '' && action.error === null) {
    return null;
  }

  const make = (name: string) => {
    const path = childPath(parent, name);
    setMaking(path);
    setMade('');
    void action.run(async () => {
      await makeFolderSubBucket(bucket, path);
      setMade(`${path} is a sub-bucket now: its objects are where they were.`);
      pages.reload();
      changed();
    });
  };
  const place = parent === '' ? `bucket ${bucket}` : `sub-bucket ${parent}`;
  const explain = firstOf(
    SUB_BUCKETS_ON_AN_OLDER_NODE,
    (problem) =>
      problem.status === 403 ? `You may not create sub-buckets in ${place}: ${making} stays a folder.` : undefined,
    onCode('InvalidArgument', `${making} is not a name a sub-bucket can have: ${SUB_BUCKET_NAME_RULE}`),
    onCode(
      'TooManySubBuckets',
      `Bucket ${bucket} has ${String(MOST_SUB_BUCKETS_BEFORE_LEVEL_11)} sub-buckets already, the most a bucket may have while a node of an older release remains: ${making} stays a folder.`,
    ),
    onCode(
      'SubBucketTooDeep',
      `${making} would be deeper than this deployment allows sub-buckets to nest (Settings › Sub-buckets): it stays a folder.`,
    ),
    onCode('NoSuchParentSubBucket', `Sub-bucket ${parent} is not there any more: ${making} stays a folder.`),
  );

  return (
    <section className="bucket-subsection" aria-labelledby={headingId}>
      <h4 id={headingId}>
        {parent === '' ? 'Folders that are not sub-buckets' : `Folders inside ${parent} that are not sub-buckets`}
      </h4>
      <p className="form-hint">{FOLDER_WORDS}</p>
      {offered.length === 0 ? null : (
        <ul className="sub-bucket-folders" aria-label={`Folders of ${where} that are not sub-buckets`}>
          {offered.map((name) => {
            const path = childPath(parent, name);
            return (
              <li key={name} className="sub-bucket-folder">
                <span className="sub-bucket-folder-name">
                  <i className="bi bi-folder" aria-hidden="true" /> {name}/
                </span>
                <button
                  type="button"
                  className="btn btn-outline-primary btn-sm"
                  aria-label={`Make it a sub-bucket: ${path}`}
                  title={`Register ${path}/ as a sub-bucket with no policy; its objects stay where they are`}
                  disabled={action.busy}
                  onClick={() => {
                    make(name);
                  }}
                >
                  <i className="bi bi-folder-plus" aria-hidden="true" />{' '}
                  <span className="btn-text">Make it a sub-bucket</span>
                </button>
              </li>
            );
          })}
        </ul>
      )}
      {held && last !== undefined ? (
        <p className="bucket-facts-note">
          Folders named after {last} are offered once the sub-buckets that follow are loaded.
        </p>
      ) : null}
      {truncated ? (
        <p className="bucket-facts-note">
          Only the first {String(FOLDER_PAGE_SIZE)} keys and folders of {where} were read: there may be more folders,
          not shown here. One of them is made a sub-bucket by its name, below.
        </p>
      ) : null}
      <ProblemNotice error={action.error} explain={explain} />
      <p className="form-hint" role="status">
        {made}
      </p>
    </section>
  );
}

/** Says that a sub-bucket was found created anew after it was shown, and what that means for the keys under it. */
function Recreated({ bucket, sub }: { bucket: string; sub: SubBucket }) {
  return (
    <div className="alert alert-warning notice">
      <p className="notice-title">
        {`Sub-bucket ${sub.name} was created again (${formatTime(sub.created_at)}) after it was shown here; it may have been deleted meanwhile.`}
      </p>
      <p>
        The keys of bucket {bucket} under &quot;{sub.name}/&quot; are its objects, and{' '}
        {sub.policy === undefined
          ? 'it has no policy of its own.'
          : 'the policy just saved is weighed for them with that of the bucket.'}
      </p>
    </div>
  );
}

interface CreateSubBucketProps {
  bucket: string;
  /** The sub-bucket the new one is made inside; "" (the default) for the first level. */
  parent?: string;
  /** The sub-buckets the list shows, when it was read. */
  shown: SubBucketSummary[] | undefined;
  /** The node's catalogue, read once for the section. */
  tools: PolicyTools;
  onCreated: () => void;
  /** The name the form begins with: a prefix of the bucket being made a sub-bucket. */
  initialName?: string;
}

/** Whether a name can be carried by the address of a sub-bucket: not empty, "." or "..". */
function addressable(name: string): boolean {
  return name !== '' && name !== '.' && name !== '..';
}

/**
 * Creates a sub-bucket, with a policy of its own - made with the policy
 * builder beside its JSON - or without. A policy typed is checked as the
 * policy of the sub-bucket named, once there is a name to check it for.
 */
export function CreateSubBucket({ bucket, parent = '', shown, tools, onCreated, initialName = '' }: CreateSubBucketProps) {
  const headingId = useId();
  const ruleId = useId();
  const policyId = useId();
  const action = useAction();
  // The object browser lists the new one among its folders.
  const changed = useSubBucketsChanged();
  const [name, setName] = useState(initialName);
  // The whole path of the sub-bucket the form makes: the name, inside `parent`.
  const path = childPath(parent, name);
  const [text, setText] = useState('');
  // The name the last creation was of: what its error is said of.
  const [creating, setCreating] = useState('');
  // What the last creation made, from the node's answer: said even when the list cannot be read.
  const [made, setMade] = useState('');
  const refusal = useRefusal();
  // The faults the check at creation found, with the text it checked.
  const [checked, setChecked] = useState<{ text: string; faults: PolicyFault[] } | null>(null);
  // The text as it is now, for a creation to see whether it was changed while it was checked.
  const latest = useRef(text);
  useEffect(() => {
    latest.current = text;
  }, [text]);
  // Checked as typed with the builder; once, at creation, without it -
  // unless the node is of an older release (catalogue 404), which has no
  // validation. An empty policy is not checked: the form is only being opened.
  const validation = usePolicyValidation(
    text,
    { kind: 'sub-bucket', bucket, subBucket: path },
    addressable(name) && checkingOf(tools.catalogue) === 'as-typed',
  );

  const create = (event: FormEvent) => {
    event.preventDefault();
    // What the address cannot carry is not sent: an empty name, "." or ".."
    // would make another path of it. Everything else is the API's to judge.
    if (!addressable(name)) {
      action.fail(new Error(`Name the sub-bucket: ${SUB_BUCKET_NAME_RULE}`));
      return;
    }
    // A PUT to a sub-bucket that is there sets its policy in place of the one
    // it has: creating is not the place for that.
    if (shown?.some((sub) => sub.name === name) === true) {
      action.fail(new Error(`Sub-bucket ${path} is there already: open it to change its policy.`));
      return;
    }
    let typed: TypedPolicy | undefined;
    if (text.trim() !== '') {
      try {
        typed = typedPolicy('policy', text);
      } catch (error) {
        action.fail(error);
        return;
      }
    }
    setCreating(path);
    setMade('');
    const sent = text;
    const created = path;
    void action.run(async () => {
      if (typed !== undefined) {
        const asked = await askAtSave(checkingOf(await tools.settled()), validation, sent, {
          kind: 'sub-bucket',
          bucket,
          subBucket: created,
        });
        if (latest.current !== sent) {
          throw new Error(CHANGED_WHILE_CHECKED);
        }
        if (asked.status === 'checked' && !asked.result.valid) {
          setChecked({ text: sent, faults: asked.result.faults });
          throw new Error(NOT_SAVED_NOTICE);
        }
      }
      let answer: SubBucket;
      try {
        answer = await unwrap(
          api.PUT('/buckets/{bucket}/subbuckets/{name}', {
            // Create only: one that is there - though the list could not show it - is refused, never replaced.
            params: { path: { bucket, name: created }, header: { 'If-None-Match': '*' } },
            body: typed === undefined ? {} : { policy: typed.document },
            bodySerializer: () => (typed === undefined ? '{}' : typed.body),
          }),
        );
      } catch (error) {
        refusal.keep(sent, error);
        throw error;
      }
      setName('');
      setText('');
      setMade(`Sub-bucket ${parent === '' ? answer.name : created} created.`);
      onCreated();
      changed();
    });
  };

  const explain = firstOf(
    SUB_BUCKETS_ON_AN_OLDER_NODE,
    onCode('SubBucketExists', `Sub-bucket ${creating} is there already: it was left as it is. Open it to change its policy.`),
    onCode(
      'TooManySubBuckets',
      `Bucket ${bucket} has ${String(MOST_SUB_BUCKETS_BEFORE_LEVEL_11)} sub-buckets already, the most a bucket may have while a node of an older release remains: finish the upgrade, or delete one, before creating ${creating}.`,
    ),
    onCode('InvalidArgument', `${creating} is not a name a sub-bucket can have: ${SUB_BUCKET_NAME_RULE}`),
    onCode('InvalidPolicy', `The policy of ${creating} was refused, and nothing was created.`),
    onCode(
      'SubBucketTooDeep',
      `${creating} would be deeper than this deployment allows sub-buckets to nest (Settings › Sub-buckets): nothing was created.`,
    ),
    onCode('NoSuchParentSubBucket', `Sub-bucket ${parent} is not there any more: nothing was created inside it.`),
    (problem) =>
      problem.status === 503 && parent !== ''
        ? 'A sub-bucket inside a sub-bucket is made once every node is of a release that has them (metadata level 12), and when the metadata can be written: try again later.'
        : undefined,
  );

  return (
    <section className="bucket-subsection" aria-labelledby={headingId}>
      <h4 id={headingId}>{parent === '' ? 'Create a sub-bucket' : `Create a sub-bucket inside ${parent}`}</h4>
      <form className="form-grid" onSubmit={create}>
        <label className="field">
          <span>Sub-bucket name</span>
          <input
            className="form-control"
            name="name"
            required
            maxLength={63}
            autoCapitalize="none"
            autoComplete="off"
            spellCheck={false}
            aria-describedby={ruleId}
            value={name}
            onChange={(event) => {
              setName(event.target.value);
            }}
          />
        </label>
        <p id={ruleId} className="form-hint field-full">
          {SUB_BUCKET_NAME_RULE}
        </p>
        <PolicyBuilder
          id={policyId}
          scope={{ kind: 'sub-bucket', bucket, subBucket: addressable(name) ? path : '' }}
          label="Policy of the sub-bucket as JSON (optional)"
          name="policy"
          rows={8}
          text={text}
          onChange={setText}
          tools={tools}
          validation={validation}
          refused={refusal.faultsFor(text) ?? (checked?.text === text ? checked.faults : undefined)}
          hint={POLICY_SIZE_HINT}
        />
        <div className="field-full">
          <ProblemNotice error={action.error} explain={explain} />
          <p className="form-hint" role="status">
            {made}
          </p>
        </div>
        <div className="form-actions d-flex flex-wrap gap-2">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={action.busy}
            title={parent === '' ? 'Create this sub-bucket' : `Create this sub-bucket inside ${parent}`}
          >
            <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Create sub-bucket</span>
          </button>
        </div>
      </form>
    </section>
  );
}

/** The sub-bucket a prefix of the browser could be: one segment and a slash. */
export function firstLevelName(prefix: string): string | undefined {
  const match = /^([^/]+)\/$/.exec(prefix);
  return match?.[1];
}

/**
 * Making a sub-bucket from the object browser (PLAN Goal U): at the top of a
 * bucket, a new one; at a first-level prefix, that prefix - its keys are
 * adopted, nothing is moved. Deeper nothing is offered here: a sub-bucket
 * inside another is made from that one's details (ADR-0039). The node
 * decides whether the caller may.
 */
export function NewSubBucket({ bucket, prefix }: { bucket: string; prefix: string }) {
  const tools = usePolicyTools(false);
  const [open, setOpen] = useState(false);
  const [done, setDone] = useState('');
  const named = firstLevelName(prefix);
  if (prefix !== '' && named === undefined) {
    return null;
  }
  const label = named === undefined ? 'New sub-bucket' : `Make ${named} a sub-bucket`;
  return (
    <section className="card card-body panel" aria-label={label}>
      {open ? (
        <>
          <CreateSubBucket
            bucket={bucket}
            shown={undefined}
            tools={tools}
            initialName={named ?? ''}
            onCreated={() => {
              setDone(named === undefined ? 'The sub-bucket is made.' : `${named} is a sub-bucket now: its keys are as they were.`);
            }}
          />
          <p className="form-hint" role="status">
            {done}
          </p>
          <div className="d-flex flex-wrap gap-2">
            <button
              type="button"
              className="btn btn-outline-secondary btn-sm"
              onClick={() => {
                setOpen(false);
              }}
            >
              <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Close</span>
            </button>
          </div>
        </>
      ) : (
        <div className="d-flex flex-wrap align-items-center gap-2">
          <button
            type="button"
            className="btn btn-outline-primary"
            onClick={() => {
              setOpen(true);
              setDone('');
            }}
            title={
              named === undefined
                ? 'Register a sub-bucket of this bucket: a first-level prefix with a policy of its own'
                : `Register ${named}/ as a sub-bucket, with a policy of its own; its objects stay where they are`
            }
          >
            <i className="bi bi-folder-plus" aria-hidden="true" /> <span className="btn-text">{label}</span>
          </button>
        </div>
      )}
    </section>
  );
}
