import { useCallback, useId, useState, type FormEvent, type ReactNode } from 'react';

import { api, unwrap, type User } from '../api/client';
import { navigate, routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { formatTime } from '../ui/format';
import { FormSection } from '../ui/FormSection';
import { useAction, useLoad, type Action } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import { NamePicker } from '../ui/NamePicker';
import { ProblemNotice } from '../ui/ProblemNotice';
import { SecretInput } from '../ui/SecretInput';
import { ownedNotStopped, RULES_NOT_STOPPED_ON_SAVE } from '../ui/transforms';
import { formatSize } from '../ui/size';
import {
  defaultLimitWords,
  explainLimitUnavailable,
  explainShareLimitUnavailable,
  perDayOf,
  ShareLimitFields,
  useSharingDefaults,
  GROUPS_HELP,
  LIMITS_LEAD,
  limitBytesOf,
  MaxUploadField,
  NO_SIZE,
  NoGroups,
  ROLES_HELP,
  sizeTextOf,
  useDefaultUploadLimit,
} from '../ui/userHelp';
import { changedMeanwhile, ifMatch } from '../ui/version';
import { ApiKeys } from './ApiKeys';
import { UserPolicies } from './UserPolicies';

interface UserScreenProps {
  /** The name of the user. */
  name: string;
}

/** One user: change roles, groups, status and password, delete, and manage API keys. */
export function UserScreen({ name }: UserScreenProps) {
  const load = useCallback(() => unwrap(api.GET('/users/{name}', { params: { path: { name } } })), [name]);
  const user = useLoad(load);
  // The default upload limit, named beside the user's own; read once, not with every fresh form.
  const defaultLimit = useDefaultUploadLimit();
  // A save and a deletion each say why they failed where they were asked for.
  const saving = useAction();
  const removing = useAction();
  // Said by the form, kept here: the form is made anew when the user is
  // read again after it saved. Empty until a save was made.
  const [said, setSaid] = useState('');
  // Whether the last save was made but not finished - the user's name
  // transformations not turned off yet (503 OwnedNotStopped) - so that it is
  // to be sent again. Kept here with what is said: the user read again makes
  // a fresh form, which would have nothing changed to save.
  const [retry, setRetry] = useState(false);

  const remove = () => {
    void removing.run(async () => {
      await unwrap(api.DELETE('/users/{name}', { params: { path: { name } } }));
      navigate(routeHref(['users']));
    });
  };

  return (
    <>
      <h1>User {name}</h1>
      <p>
        <a className="btn btn-outline-secondary btn-sm" href={routeHref(['users'])} title="Back to the list of users">
          <i className="bi bi-arrow-left" aria-hidden="true" /> <span className="btn-text">All users</span>
        </a>{' '}
        <a
          className="btn btn-outline-secondary btn-sm"
          href={routeHref(['access'], { user: name })}
          title={`Ask what the authorizer decides for ${name}, and why`}
        >
          <i className="bi bi-person-check" aria-hidden="true" />{' '}
          <span className="btn-text">What may {name} do?</span>
        </a>
      </p>
      <ProblemNotice error={user.error} />

      <section className="card card-body panel" aria-labelledby="edit-user">
        <h2 id="edit-user">Settings</h2>
        {user.loading ? <Loading /> : null}
        {user.data === undefined ? null : (
          <>
            {/* A fresh form whenever the user is read again at another version. */}
            <UserForm
              key={user.data.version ?? user.data.roles.join('\n')}
              user={user.data}
              defaultLimit={defaultLimit}
              action={saving}
              busy={saving.busy || removing.busy}
              onReload={user.reload}
              said={said}
              retry={retry}
              onSaved={(words, unfinished = false) => {
                setSaid(words);
                if (words !== '') {
                  setRetry(unfinished);
                  // Read again, so that the rest of the screen - the
                  // policies - goes on from the user's new version.
                  user.reload();
                }
              }}
              onDismiss={() => {
                setSaid('');
              }}
            />
            <FormSection
              title="Danger zone"
              lead={`Deleting ${name} also deletes their API keys and ends their sessions. It cannot be undone.`}
              className="form-section-danger"
            >
              <ProblemNotice error={removing.error} />
              <ConfirmButton
                label="Delete user"
                question={`Delete user ${name}?`}
                disabled={saving.busy || removing.busy}
                onConfirm={remove}
              />
            </FormSection>
          </>
        )}
      </section>

      {user.data === undefined ? null : (
        <section className="card card-body panel" aria-labelledby="user-policies">
          <h2 id="user-policies">Policies</h2>
          <UserPolicies key={user.data.version} user={user.data} onChanged={user.reload} />
        </section>
      )}

      <ApiKeys user={name} />
    </>
  );
}

interface UserFormProps {
  user: User;
  /** The deployment's default upload limit, when it could be read. */
  defaultLimit: number | undefined;
  /** The save: why it failed is said above the Save button. */
  action: Action;
  /** True while the user is being saved or deleted. */
  busy: boolean;
  /** Reads the user again. */
  onReload: () => void;
  /** What is said of the last save: empty until one was made. */
  said: string;
  /** True while the last save was made but not finished, and is to be sent again. */
  retry: boolean;
  /**
   * Called with '' when a save begins, and with what is said of it when it
   * was made - `unfinished` when it is to be sent again.
   */
  onSaved: (words: string, unfinished?: boolean) => void;
  /** Takes away what is said of the last save. */
  onDismiss: () => void;
}

/** Whether two lists hold the same names, in any order and however often each is given. */
function sameNames(a: string[], b: string[]): boolean {
  const left = new Set(a);
  const right = new Set(b);
  return left.size === right.size && [...left].every((name) => right.has(name));
}

/**
 * The Limits section of a user (PLAN AN.1): the max upload size field of
 * PLAN AM.7 as its children. Without children it shows nothing: an empty
 * section is not shown to anybody.
 */
function UserLimits({ children }: { children?: ReactNode }) {
  if (children === undefined || children === null) {
    return null;
  }
  return (
    <FormSection title="Limits" lead={LIMITS_LEAD}>
      {children}
    </FormSection>
  );
}

function UserForm({ user, defaultLimit, action, busy, onReload, said, retry, onSaved, onDismiss }: UserFormProps) {
  const id = useId();
  const [saved, setSaved] = useState(user);
  const [roles, setRoles] = useState(user.roles);
  const [groups, setGroups] = useState(user.groups);
  const [disabled, setDisabled] = useState(user.disabled);
  const [password, setPassword] = useState('');
  const [email, setEmail] = useState(user.email ?? '');
  // The user's own upload limit as typed (PLAN AM.7); empty, the default holds.
  const [limitShown, setLimitShown] = useState(() => sizeTextOf(user.max_upload_bytes));
  const [limit, setLimit] = useState(limitShown);
  const savedLimit = saved.max_upload_bytes ?? 0;
  // The bytes asked for, or undefined while what is typed is not a size.
  let wantedLimit: number | undefined;
  try {
    wantedLimit = limitBytesOf(limit, limitShown, savedLimit);
  } catch {
    wantedLimit = undefined;
  }
  const limitChanged = wantedLimit !== savedLimit;
  // The user's own limits of sending by email (ADR-0053); empty, the deployment's hold.
  const sharingDefaults = useSharingDefaults();
  const [shareSizeShown, setShareSizeShown] = useState(() => sizeTextOf(user.max_share_bytes));
  const [shareSize, setShareSize] = useState(shareSizeShown);
  const savedShareBytes = saved.max_share_bytes ?? 0;
  const [sharePerDay, setSharePerDay] = useState(() => (user.max_shares_per_day === undefined ? '' : String(user.max_shares_per_day)));
  const savedPerDay = saved.max_shares_per_day ?? 0;
  let wantedShareBytes: number | undefined;
  let wantedPerDay: number | undefined;
  try {
    wantedShareBytes = limitBytesOf(shareSize, shareSizeShown, savedShareBytes);
  } catch {
    wantedShareBytes = undefined;
  }
  try {
    wantedPerDay = perDayOf(sharePerDay);
  } catch {
    wantedPerDay = undefined;
  }
  const shareLimitChanged = wantedShareBytes !== savedShareBytes || wantedPerDay !== savedPerDay;

  // Whether there is something to save: the same tests that decide what the
  // body carries. Names chosen again in another order are no change.
  const dirty =
    !sameNames(roles, saved.roles) ||
    !sameNames(groups, saved.groups) ||
    disabled !== saved.disabled ||
    password !== '' ||
    email.trim() !== (saved.email ?? '') ||
    limitChanged ||
    shareLimitChanged;
  // A save that was made but not finished is sent again as it is, unchanged.
  const canSave = dirty || retry;

  const save = (event: FormEvent) => {
    event.preventDefault();
    // What is typed is not a size: the rule is said, and nothing is sent.
    let maxUploadBytes: number;
    let maxShareBytes: number;
    let maxSharesPerDay: number;
    try {
      maxUploadBytes = limitBytesOf(limit, limitShown, savedLimit);
      maxShareBytes = limitBytesOf(shareSize, shareSizeShown, savedShareBytes);
      maxSharesPerDay = perDayOf(sharePerDay);
    } catch (error) {
      action.fail(error);
      return;
    }
    onSaved('');
    void action.run(async () => {
      // Made from the user as this form read them (PLAN Goal AA): changed by
      // somebody else since, it is refused, and the user is read again.
      const changed = await unwrap(
        api.PUT('/users/{name}', {
          params: { path: { name: user.name }, header: ifMatch(saved.version) },
          body: {
            roles,
            groups,
            disabled,
            // An empty field leaves the password as it is.
            password: password === '' ? undefined : password,
            // Sent only when changed; an empty field then removes the address.
            email: email.trim() === (saved.email ?? '') ? undefined : email.trim(),
            // Sent only when changed; 0 removes it, and the default holds.
            max_upload_bytes: maxUploadBytes === savedLimit ? undefined : maxUploadBytes,
            // The same of the limits of sending by email (ADR-0053).
            max_share_bytes: maxShareBytes === savedShareBytes ? undefined : maxShareBytes,
            max_shares_per_day: maxSharesPerDay === savedPerDay ? undefined : maxSharesPerDay,
          },
        }),
      ).catch((error: unknown) => {
        if (changedMeanwhile(error)) {
          onReload();
        }
        // Made - a password set, the user disabled - but their name
        // transformations not turned off yet (503 OwnedNotStopped): the
        // change is said as made, and the user is read again.
        if (ownedNotStopped(error)) {
          return undefined;
        }
        throw error;
      });
      if (changed === undefined) {
        setPassword('');
        onSaved(`Saved. ${RULES_NOT_STOPPED_ON_SAVE}`, true);
        return;
      }
      setSaved(changed);
      setEmail(changed.email ?? '');
      setRoles(changed.roles);
      setGroups(changed.groups);
      setDisabled(changed.disabled);
      setPassword('');
      const nowShown = sizeTextOf(changed.max_upload_bytes);
      setLimitShown(nowShown);
      setLimit(nowShown);
      const shareShown = sizeTextOf(changed.max_share_bytes);
      setShareSizeShown(shareShown);
      setShareSize(shareShown);
      setSharePerDay(changed.max_shares_per_day === undefined ? '' : String(changed.max_shares_per_day));
      onSaved('Saved.');
    });
  };

  return (
    <form className="user-form" onSubmit={save}>
      <FormSection title="Access" lead="What this user may do, through their roles and the groups they are in.">
        <div className="form-section-pair form-section-pickers">
          <NamePicker label="Roles" kind="roles" selected={roles} onChange={setRoles} help={ROLES_HELP} />
          <NamePicker
            label="Groups"
            kind="groups"
            selected={groups}
            onChange={setGroups}
            help={GROUPS_HELP}
            none={<NoGroups />}
          />
        </div>
      </FormSection>

      <FormSection title="Sign-in" lead="How this user signs in to the console, and whether they may.">
        <div className="form-section-pair">
          <div className="field">
            <label className="field-label" htmlFor={`${id}-password`}>
              New password
            </label>
            <SecretInput
              id={`${id}-password`}
              name="password"
              value={password}
              onChange={setPassword}
              describedBy={`${id}-password-help`}
            />
            <div id={`${id}-password-help`} className="form-text">
              {saved.has_password
                ? 'Leave empty to keep the current one. At least 12 characters; a new one ends their sessions.'
                : 'They have none yet, so they cannot sign in to the console. At least 12 characters.'}
            </div>
          </div>
          <div className="field">
            <label className="field-label" htmlFor={`${id}-email`}>
              Email
            </label>
            <input
              id={`${id}-email`}
              className="form-control"
              name="email"
              type="email"
              autoComplete="off"
              maxLength={254}
              aria-describedby={`${id}-email-help`}
              value={email}
              onChange={(event) => {
                setEmail(event.target.value);
              }}
            />
            <div id={`${id}-email-help`} className="form-text">
              Where a link to reset the password is sent. Leave empty for none.
            </div>
          </div>
        </div>
        <div className="form-check form-switch form-section-switch">
          <input
            id={`${id}-disabled`}
            className="form-check-input"
            name="disabled"
            type="checkbox"
            role="switch"
            aria-describedby={`${id}-disabled-help`}
            checked={disabled}
            onChange={(event) => {
              setDisabled(event.target.checked);
            }}
          />
          <label className="form-check-label" htmlFor={`${id}-disabled`}>
            Disabled
          </label>
          <div id={`${id}-disabled-help`} className="form-text">
            A disabled user cannot sign in, and their API keys are refused. Saving ends their sessions; their keys are kept
            for when they are enabled again.
          </div>
        </div>
      </FormSection>

      <UserLimits>
        <div className="form-section-pair">
          <MaxUploadField
            id={`${id}-limit`}
            value={limit}
            onChange={setLimit}
            stored={savedLimit > 0 ? { initial: limitShown, bytes: savedLimit } : undefined}
            defaultBytes={defaultLimit}
            help={
              savedLimit > 0
                ? `Their own limit, ${formatSize(savedLimit)}, holds instead of ${defaultLimitWords(defaultLimit)}. Empty, the default holds.`
                : `None of their own: ${defaultLimitWords(defaultLimit)} holds. Leave empty to keep it so.`
            }
          >
            <button
              type="button"
              className="btn btn-outline-secondary"
              disabled={limit.text === ''}
              title="Take away this user's own limit: the deployment's default holds once saved"
              onClick={() => {
                setLimit(NO_SIZE);
              }}
            >
              <i className="bi bi-arrow-counterclockwise" aria-hidden="true" />{' '}
              <span className="btn-text">Use the default</span>
            </button>
          </MaxUploadField>
        </div>
        <div className="form-section-pair">
          <ShareLimitFields
            id={id}
            size={shareSize}
            onSize={setShareSize}
            perDay={sharePerDay}
            onPerDay={setSharePerDay}
            defaults={sharingDefaults}
            stored={savedShareBytes > 0 ? { initial: shareSizeShown, bytes: savedShareBytes } : undefined}
            savedPerDay={savedPerDay}
            resettable
          />
        </div>
      </UserLimits>

      <div className="form-save">
        <ProblemNotice
          error={action.error}
          explain={shareLimitChanged ? explainShareLimitUnavailable : limitChanged ? explainLimitUnavailable : undefined}
        />
        <div className="notice-region" role="status">
          {said === '' ? null : (
            <div className="alert alert-success notice form-saved">
              <i className="bi bi-check-circle-fill" aria-hidden="true" />
              <span className="form-saved-text">{said}</span>
              <button type="button" className="form-saved-close" aria-label="Dismiss" title="Dismiss" onClick={onDismiss}>
                <i className="bi bi-x-lg" aria-hidden="true" />
              </button>
            </div>
          )}
        </div>
        <div className="form-actions d-flex flex-wrap align-items-center gap-2">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={busy || !canSave}
            aria-describedby={`${id}-state`}
            title={canSave ? 'Save the changes' : undefined}
          >
            <i className="bi bi-check-lg" aria-hidden="true" /> <span className="btn-text">Save changes</span>
          </button>
          <span id={`${id}-state`} className="form-text form-save-state">
            {dirty
              ? 'You have unsaved changes.'
              : retry
                ? 'The last save is not finished: save again.'
                : 'No unsaved changes.'}
          </span>
        </div>
      </div>

      <FormSection title="About" lead="Kept by CactusFS; not changed here.">
        <dl className="facts">
          <dt>Console password</dt>
          <dd>{saved.has_password ? 'Set' : 'Not set'}</dd>
          <dt>Created</dt>
          <dd>{formatTime(saved.created_at)}</dd>
        </dl>
      </FormSection>
    </form>
  );
}
