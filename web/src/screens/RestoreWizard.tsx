import { useCallback, useId, useRef, useState } from 'react';

import { api, unwrap, type BackupRun, type Restore, type RestoreDryRun, type RestoreRequest } from '../api/client';
import { formatTime, parseNames } from '../ui/format';
import { useAction, useLoad, usePolling } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { ProblemNotice } from '../ui/ProblemNotice';
import { olderNode, refused } from '../ui/sections';
import { classInWords, countOf, newestFirst, RESTORE_STATES, restoreAmounts, sizeOf, stateOf } from './backupWords';

// Settings › Platform › Backups › Restore (ADR-0058, PLAN BQ.26): a wizard
// - from which backup, or the newest at a point in time; which buckets and
// prefixes, or which sections of the configuration; into which buckets;
// how - then a dry run the server makes, the start, and the progress. The
// server judges every choice and what the caller may restore.

const BACKUPS_ON_AN_OLDER_NODE = olderNode('Backups are');

/** How often a running restore is asked for. */
export const RESTORE_PROGRESS_MS = 2000;

type Kind = RestoreRequest['kind'];
type Section = NonNullable<RestoreRequest['sections']>[number];

/** The sections of the configuration, in words. */
const SECTIONS: { section: Section; label: string }[] = [
  { section: 'buckets', label: 'Buckets and their settings' },
  { section: 'iam', label: 'Users, groups, roles, policies and API keys' },
  { section: 'targets', label: 'Notification and replication targets' },
  { section: 'settings', label: 'Settings of the deployment' },
];

/** What a configuration restore would do with an entity, in words. */
const ACTIONS: Record<string, string> = {
  create: 'Created',
  exists: 'Left as it is: there is one of that name',
  held_back: 'Held back',
};

/** Why an entity is held back, or what changes in one created, in words. */
const REASONS: Record<string, string> = {
  secret_not_kept: 'its secret is not in a backup: issue a new key, or set the target again',
  rules_disabled_notifications_held_back: 'its rules come back disabled, without its notifications',
  rules_disabled_replication_held_back: 'its rules come back disabled, without its notifications and replication',
  default_admin: 'the default console user is never made again once deleted',
  default_password: 'it comes back without a password',
  bounded_sign_in: 'an API key with a policy of its own restores no user with a password or email address',
  invalid: 'it would be refused as it is',
  sub_bucket_scope: 'a target scoped to a sub-bucket',
  no_store: 'nothing here keeps it',
  unknown_section: 'a section this deployment does not know',
};

/** A code in words, or as it is. */
function wordsOf(table: Record<string, string>, code: string | undefined): string {
  if (code === undefined || code === '') {
    return '';
  }
  return Object.hasOwn(table, code) ? (table[code] ?? code) : code;
}

/** The steps of the wizard; a configuration restore has neither targets nor a mode. */
const STEPS = ['From', 'What', 'Where', 'How', 'Check'] as const;
type Step = (typeof STEPS)[number];

function stepsFor(kind: Kind): Step[] {
  return kind === 'data' ? [...STEPS] : ['From', 'What', 'Check'];
}

/** One bucket chosen, with its prefixes and target as typed. */
interface Choice {
  bucket: string;
  prefixes: string;
  target: string;
}

/** What the wizard has been told. */
interface Answers {
  kind: Kind;
  source: 'backup' | 'at';
  backup: string;
  at: string;
  /** For a point in time, the buckets as typed. */
  typed: string;
  chosen: Choice[];
  sections: Section[];
  mode: NonNullable<RestoreRequest['mode']>;
  conflict: NonNullable<RestoreRequest['conflict']>;
  objectLock: NonNullable<RestoreRequest['object_lock']>;
}

/** The request the answers make. */
export function requestOf(a: Answers, dryRun: boolean): RestoreRequest {
  const request: RestoreRequest = { kind: a.kind };
  if (a.source === 'backup') {
    request.backup = a.backup;
  } else {
    request.at = new Date(a.at).toISOString();
  }
  if (a.kind === 'config') {
    request.sections = a.sections;
  } else {
    request.selections = a.chosen.map((c) => {
      const prefixes = parseNames(c.prefixes);
      const target = c.target.trim();
      return {
        bucket: c.bucket,
        ...(prefixes.length === 0 ? {} : { prefixes }),
        ...(target === '' || target === c.bucket ? {} : { target }),
      };
    });
    request.mode = a.mode;
    if (a.mode === 'current') {
      request.conflict = a.conflict;
    }
    request.object_lock = a.objectLock;
  }
  if (dryRun) {
    request.dry_run = true;
  }
  return request;
}

interface WizardProps {
  /** The backup to start from, when the wizard was opened on one. */
  from?: BackupRun;
  /** Told of a restore started. */
  onStarted?: (restore: Restore) => void;
}

/** The restore wizard. */
export function RestoreWizard({ from, onStarted }: WizardProps) {
  const [answers, setAnswers] = useState<Answers>({
    kind: 'data',
    source: 'backup',
    backup: from?.id ?? '',
    at: '',
    typed: '',
    chosen: [],
    sections: ['buckets', 'iam', 'targets', 'settings'],
    mode: 'current',
    conflict: 'skip',
    objectLock: 'keep',
  });
  const [step, setStep] = useState<Step>('From');
  const [dryRun, setDryRun] = useState<RestoreDryRun | null>(null);
  const [started, setStarted] = useState<Restore | null>(null);
  const action = useAction();
  // The answers' revision: a dry run is kept only if no answer changed
  // while it was asked for.
  const revision = useRef(0);

  // Any change of the answers calls for another dry run.
  const answer = (more: Partial<Answers>) => {
    revision.current += 1;
    setAnswers((now) => ({ ...now, ...more }));
    setDryRun(null);
  };

  const loadRuns = useCallback(
    (signal: AbortSignal) => unwrap(api.GET('/backups', { params: { query: { state: 'succeeded' } }, signal })),
    [],
  );
  const runs = useLoad(loadRuns);
  const succeeded = (runs.data ?? []).slice().sort((a, b) => newestFirst(a.cut_time, b.cut_time));

  if (started !== null) {
    return (
      <RestoreProgress
        restore={started}
        onAnother={() => {
          revision.current += 1;
          setStarted(null);
          setDryRun(null);
          setStep('From');
        }}
      />
    );
  }

  const steps = stepsFor(answers.kind);
  const at = steps.indexOf(step);
  const ready: Record<Step, boolean> = {
    From: answers.source === 'backup' ? answers.backup !== '' : answers.at !== '',
    What: answers.kind === 'config' ? answers.sections.length > 0 : answers.chosen.length > 0,
    Where: true,
    How: true,
    Check: dryRun !== null,
  };
  const go = (to: Step) => {
    setStep(to);
  };

  const check = () => {
    const asked = revision.current;
    void action.run(async () => {
      const result = await unwrap(api.POST('/restores', { body: requestOf(answers, true) }));
      // A dry run answers 200 with what would be done - of the answers it
      // was asked of, which may have changed since.
      if (revision.current === asked) {
        setDryRun(result as RestoreDryRun);
      }
    });
  };
  const start = () => {
    void action.run(
      async () => {
        const result = await unwrap(api.POST('/restores', { body: requestOf(answers, false) }));
        const restore = result as Restore;
        setStarted(restore);
        onStarted?.(restore);
      },
      { done: 'Started a restore', failed: 'Could not start the restore' },
    );
  };

  return (
    <section className="card card-body panel" aria-labelledby="restore-wizard">
      <h2 id="restore-wizard">Restore</h2>
      <ol className="restore-steps d-flex flex-wrap gap-3 list-unstyled" aria-label="Steps">
        {steps.map((s, i) => (
          <li key={s} aria-current={s === step ? 'step' : undefined} className={s === step ? 'fw-bold' : 'text-body-secondary'}>
            {i + 1}. {s}
          </li>
        ))}
      </ol>
      {step === 'From' ? (
        <FromStep answers={answers} answer={answer} runs={succeeded} loading={runs.loading} error={runs.error} />
      ) : null}
      {step === 'What' ? <WhatStep answers={answers} answer={answer} /> : null}
      {step === 'Where' ? <WhereStep answers={answers} answer={answer} /> : null}
      {step === 'How' ? <HowStep answers={answers} answer={answer} /> : null}
      {step === 'Check' ? (
        <div>
          <p>
            A dry run changes nothing: the server says what the restore would do, and what you may not restore.
          </p>
          <button type="button" className="btn btn-outline-primary" disabled={action.busy} onClick={check}>
            <i className="bi bi-search" aria-hidden="true" /> Dry run
          </button>
          {dryRun === null ? null : <DryRunReport report={dryRun} />}
        </div>
      ) : null}
      <ProblemNotice error={action.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      <div className="form-actions d-flex flex-wrap gap-2 mt-3">
        {at > 0 ? (
          <button
            type="button"
            className="btn btn-outline-secondary"
            disabled={action.busy}
            onClick={() => {
              go(steps[at - 1] ?? 'From');
            }}
          >
            <i className="bi bi-arrow-left" aria-hidden="true" /> Back
          </button>
        ) : null}
        {at < steps.length - 1 ? (
          <button
            type="button"
            className="btn btn-primary"
            disabled={!ready[step] || action.busy}
            onClick={() => {
              go(steps[at + 1] ?? 'Check');
            }}
          >
            Next <i className="bi bi-arrow-right" aria-hidden="true" />
          </button>
        ) : (
          <button type="button" className="btn btn-primary" disabled={!ready.Check || action.busy} onClick={start}>
            <i className="bi bi-arrow-counterclockwise" aria-hidden="true" /> Start the restore
          </button>
        )}
      </div>
    </section>
  );
}

interface StepProps {
  answers: Answers;
  answer: (more: Partial<Answers>) => void;
}

/** The first step: what is restored, and from which backup. */
function FromStep({
  answers,
  answer,
  runs,
  loading,
  error,
}: StepProps & { runs: BackupRun[]; loading: boolean; error: unknown }) {
  const backupId = useId();
  return (
    <div className="form-grid">
      <fieldset className="field-full">
        <legend className="form-label">Restore</legend>
        <label className="check">
          <input
            className="form-check-input"
            type="radio"
            name="kind"
            checked={answers.kind === 'data'}
            onChange={() => {
              answer({ kind: 'data' });
            }}
          />{' '}
          Objects of buckets
        </label>
        <label className="check">
          <input
            className="form-check-input"
            type="radio"
            name="kind"
            checked={answers.kind === 'config'}
            onChange={() => {
              answer({ kind: 'config' });
            }}
          />{' '}
          The configuration of the deployment
        </label>
      </fieldset>
      <fieldset className="field-full">
        <legend className="form-label">From</legend>
        <label className="check">
          <input
            className="form-check-input"
            type="radio"
            name="source"
            checked={answers.source === 'backup'}
            onChange={() => {
              answer({ source: 'backup' });
            }}
          />{' '}
          A backup
        </label>
        <label className="check">
          <input
            className="form-check-input"
            type="radio"
            name="source"
            checked={answers.source === 'at'}
            onChange={() => {
              answer({ source: 'at', chosen: [] });
            }}
          />{' '}
          The newest backup at or before a point in time
        </label>
      </fieldset>
      {answers.source === 'backup' ? (
        <div className="field field-full">
          <label className="field-label" htmlFor={backupId}>
            Backup
          </label>
          {loading && runs.length === 0 ? <Loading /> : null}
          <select
            id={backupId}
            className="form-select"
            name="backup"
            value={answers.backup}
            onChange={(event) => {
              answer({ backup: event.target.value, chosen: [] });
            }}
          >
            <option value="">Choose a backup</option>
            {runs.map((r) => (
              <option key={r.id} value={r.id}>
                {r.plan ?? ''} - {formatTime(r.cut_time ?? r.created_at)}
              </option>
            ))}
          </select>
          <ProblemNotice error={error} explain={BACKUPS_ON_AN_OLDER_NODE} />
        </div>
      ) : (
        <label className="field">
          <span>Point in time</span>
          <input
            className="form-control"
            name="at"
            type="datetime-local"
            value={answers.at}
            onChange={(event) => {
              answer({ at: event.target.value });
            }}
          />
        </label>
      )}
    </div>
  );
}

/** The second step: which buckets and prefixes, or which sections. */
function WhatStep({ answers, answer }: StepProps) {
  const bucketsId = useId();
  const hintId = useId();
  if (answers.kind === 'config') {
    return (
      <fieldset>
        <legend className="form-label">Sections of the configuration</legend>
        <p className="form-hint">
          A configuration restore only creates: what the deployment has of the same name is left as it is. Rules come
          back disabled, and API keys and targets without their secrets.
        </p>
        {SECTIONS.map(({ section, label }) => (
          <label key={section} className="check d-block">
            <input
              className="form-check-input"
              type="checkbox"
              checked={answers.sections.includes(section)}
              onChange={(event) => {
                answer({
                  sections: event.target.checked
                    ? [...answers.sections, section]
                    : answers.sections.filter((s) => s !== section),
                });
              }}
            />{' '}
            {label}
          </label>
        ))}
      </fieldset>
    );
  }
  if (answers.source === 'at') {
    return (
      <div className="field field-full">
        <label className="field-label" htmlFor={bucketsId}>
          Buckets
        </label>
        <textarea
          id={bucketsId}
          aria-describedby={hintId}
          className="form-control"
          name="buckets"
          rows={2}
          value={answers.typed}
          onChange={(event) => {
            const typed = event.target.value;
            const names = parseNames(typed);
            answer({
              typed,
              chosen: names.map((bucket) => answers.chosen.find((c) => c.bucket === bucket) ?? { bucket, prefixes: '', target: bucket }),
            });
          }}
        />
        <p id={hintId} className="form-hint mb-0">
          The buckets to restore, as the backup holds them, separated by commas or lines.
        </p>
      </div>
    );
  }
  return <BucketsOfBackup answers={answers} answer={answer} />;
}

/** The buckets a backup holds, to choose from, each with its prefixes. */
function BucketsOfBackup({ answers, answer }: StepProps) {
  const load = useCallback(
    (signal: AbortSignal) =>
      unwrap(api.GET('/backups/{id}/contents', { params: { path: { id: answers.backup } }, signal })),
    [answers.backup],
  );
  const contents = useLoad(load);
  const buckets = contents.data?.buckets ?? [];
  const choice = (bucket: string) => answers.chosen.find((c) => c.bucket === bucket);
  const change = (bucket: string, more: Partial<Choice> | null) => {
    const others = answers.chosen.filter((c) => c.bucket !== bucket);
    if (more === null) {
      answer({ chosen: others });
      return;
    }
    const now = choice(bucket) ?? { bucket, prefixes: '', target: bucket };
    answer({ chosen: [...others, { ...now, ...more }].sort((a, b) => a.bucket.localeCompare(b.bucket)) });
  };
  if (contents.loading && contents.data === undefined) {
    return <Loading />;
  }
  return (
    <div>
      <ProblemNotice error={contents.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      {contents.data !== undefined && buckets.length === 0 ? <p>The backup holds no bucket.</p> : null}
      {buckets.length === 0 ? null : (
        <table className="table align-middle grid">
          <thead>
            <tr>
              <th scope="col">Restore</th>
              <th scope="col">Bucket</th>
              <th scope="col">Holds</th>
              <th scope="col">Only under these prefixes</th>
            </tr>
          </thead>
          <tbody>
            {buckets.map((b) => {
              const chosen = choice(b.name);
              return (
                <tr key={b.name}>
                  <td data-label="Restore">
                    <input
                      className="form-check-input"
                      type="checkbox"
                      aria-label={`Restore bucket ${b.name}`}
                      checked={chosen !== undefined}
                      onChange={(event) => {
                        change(b.name, event.target.checked ? {} : null);
                      }}
                    />
                  </td>
                  <td data-label="Bucket">{b.name}</td>
                  <td data-label="Holds">
                    {countOf(b.versions)} versions, {sizeOf(b.bytes)}
                  </td>
                  <td data-label="Only under these prefixes">
                    <input
                      className="form-control"
                      aria-label={`Prefixes of bucket ${b.name}`}
                      placeholder="Every key"
                      disabled={chosen === undefined}
                      value={chosen?.prefixes ?? ''}
                      onChange={(event) => {
                        change(b.name, { prefixes: event.target.value });
                      }}
                    />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </div>
  );
}

/** The third step: the bucket each is restored into. */
function WhereStep({ answers, answer }: StepProps) {
  return (
    <div>
      <p className="form-hint">
        Each bucket is restored into the bucket of the same name unless another is named. A bucket that is not there is
        created.
      </p>
      <div className="form-grid">
        {answers.chosen.map((c) => (
          <label key={c.bucket} className="field">
            <span>{c.bucket} into</span>
            <input
              className="form-control"
              aria-label={`Target of bucket ${c.bucket}`}
              autoCapitalize="none"
              spellCheck={false}
              value={c.target}
              onChange={(event) => {
                answer({ chosen: answers.chosen.map((o) => (o.bucket === c.bucket ? { ...o, target: event.target.value } : o)) });
              }}
            />
          </label>
        ))}
      </div>
    </div>
  );
}

/** The fourth step: how the objects are restored. */
function HowStep({ answers, answer }: StepProps) {
  return (
    <div className="form-grid">
      <fieldset className="field-full">
        <legend className="form-label">Mode</legend>
        <label className="check d-block">
          <input
            className="form-check-input"
            type="radio"
            name="mode"
            checked={answers.mode === 'current'}
            onChange={() => {
              answer({ mode: 'current' });
            }}
          />{' '}
          Into buckets in use: the newest version of each key at the backup's point in time, written as a new version
        </label>
        <label className="check d-block">
          <input
            className="form-check-input"
            type="radio"
            name="mode"
            checked={answers.mode === 'faithful'}
            onChange={() => {
              answer({ mode: 'faithful' });
            }}
          />{' '}
          As it was, after a disaster: into new or empty buckets, every version and delete marker with its ID, time and
          lock
        </label>
      </fieldset>
      {answers.mode === 'current' ? (
        <label className="field">
          <span>A key that is there</span>
          <select
            className="form-select"
            name="conflict"
            value={answers.conflict}
            onChange={(event) => {
              answer({ conflict: event.target.value as Answers['conflict'] });
            }}
          >
            <option value="skip">Is left as it is</option>
            <option value="new-version">Is given a new version</option>
            <option value="fail">Stops the restore</option>
          </select>
        </label>
      ) : null}
      <label className="field">
        <span>Object Lock</span>
        <select
          className="form-select"
          name="object_lock"
          value={answers.objectLock}
          onChange={(event) => {
            answer({ objectLock: event.target.value as Answers['objectLock'] });
          }}
        >
          <option value="keep">Kept as it was</option>
          <option value="drop">Dropped: no retention or legal hold (audited)</option>
        </select>
      </label>
      <p className="form-hint field-full">A restore never deletes, never writes a delete marker and never touches a locked version.</p>
    </div>
  );
}

/** What a dry run said. */
function DryRunReport({ report }: { report: RestoreDryRun }) {
  return (
    <div className="mt-3" role="region" aria-label="Dry run">
      <p>
        <strong>The restore would write:</strong> {restoreAmounts(report)}.
      </p>
      {report.selections === undefined || report.selections.length === 0 ? null : (
        <table className="table align-middle grid">
          <thead>
            <tr>
              <th scope="col">Bucket</th>
              <th scope="col">Into</th>
              <th scope="col">Versions</th>
              <th scope="col">Size</th>
              <th scope="col">Left out</th>
            </tr>
          </thead>
          <tbody>
            {report.selections.map((s) => (
              <tr key={`${s.bucket}>${s.target}`}>
                <td data-label="Bucket">{s.bucket}</td>
                <td data-label="Into">
                  {s.target}
                  {s.creates_target ? ' (created)' : ''}
                </td>
                <td data-label="Versions">
                  {countOf(s.versions)}
                  {s.delete_markers > 0 ? `, ${countOf(s.delete_markers)} delete markers` : ''}
                </td>
                <td data-label="Size">{sizeOf(s.bytes)}</td>
                <td data-label="Left out">
                  {[
                    s.conflicts > 0 ? `${countOf(s.conflicts)} already there` : '',
                    s.skipped > 0 ? `${countOf(s.skipped)} skipped` : '',
                    s.denied > 0 ? `${countOf(s.denied)} you may not restore` : '',
                  ]
                    .filter((t) => t !== '')
                    .join(', ') || 'Nothing'}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {report.changes.length === 0 ? null : (
        <table className="table align-middle grid">
          <thead>
            <tr>
              <th scope="col">Section</th>
              <th scope="col">Entity</th>
              <th scope="col">Would be</th>
            </tr>
          </thead>
          <tbody>
            {report.changes.map((c) => (
              <tr key={`${c.section}/${c.entity}`}>
                <td data-label="Section">{c.section}</td>
                <td data-label="Entity">{c.entity}</td>
                <td data-label="Would be">
                  {wordsOf(ACTIONS, c.action)}
                  {c.reason === undefined || c.reason === '' ? '' : `: ${wordsOf(REASONS, c.reason)}`}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

/** A restore started: where it stands, asked for until it ends, and a way to stop it. */
function RestoreProgress({ restore, onAnother }: { restore: Restore; onAnother: () => void }) {
  const load = useCallback(
    (signal: AbortSignal) => unwrap(api.GET('/restores/{id}', { params: { path: { id: restore.id } }, signal })),
    [restore.id],
  );
  const loaded = useLoad(load);
  const action = useAction();
  const now = loaded.data ?? restore;
  const running = now.state === 'running';
  const { reload } = loaded;
  // Not asked again once the API refuses it to this session.
  usePolling(reload, RESTORE_PROGRESS_MS, running && !refused(loaded.error));
  const state = stateOf(RESTORE_STATES, now.state);
  const cancel = () => {
    void action.run(async () => {
      await unwrap(
        api.POST('/restores/{id}/cancel', { params: { path: { id: now.id } }, headers: { 'Content-Type': 'application/json' } }),
      );
      reload();
    });
  };
  return (
    <section className="card card-body panel" aria-labelledby="restore-progress">
      <h2 id="restore-progress">Restore</h2>
      <p role="status">
        <span className={`badge ${state.badge}`}>{now.cancel_requested && running ? 'Stopping' : state.label}</span>{' '}
        {restoreAmounts(now)}
      </p>
      {now.class === undefined ? null : <p className="text-danger">{classInWords(now.class)}</p>}
      <ProblemNotice error={action.error ?? loaded.error} explain={BACKUPS_ON_AN_OLDER_NODE} />
      <div className="d-flex flex-wrap gap-2">
        {running ? (
          <button type="button" className="btn btn-outline-danger" disabled={action.busy || now.cancel_requested} onClick={cancel}>
            <i className="bi bi-stop-circle" aria-hidden="true" /> Stop the restore
          </button>
        ) : (
          <button type="button" className="btn btn-outline-primary" onClick={onAnother}>
            <i className="bi bi-arrow-counterclockwise" aria-hidden="true" /> Another restore
          </button>
        )}
      </div>
    </section>
  );
}
