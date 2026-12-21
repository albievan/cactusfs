import { useId, useState, type FormEvent } from 'react';

import { api, unwrap } from '../api/client';
import { navigate, routeHref } from '../router';
import { FormSection } from '../ui/FormSection';
import { useAction } from '../ui/hooks';
import { NamePicker } from '../ui/NamePicker';
import { ProblemNotice } from '../ui/ProblemNotice';
import { SecretInput } from '../ui/SecretInput';
import { parseSize } from '../ui/size';
import {
  defaultLimitWords,
  explainLimitUnavailable,
  explainShareLimitUnavailable,
  perDayOf,
  ShareLimitFields,
  useSharingDefaults,
  GROUPS_HELP,
  LIMITS_LEAD,
  MaxUploadField,
  NO_SIZE,
  NoGroups,
  ROLES_HELP,
  useDefaultUploadLimit,
} from '../ui/userHelp';

/**
 * The place of the list of users once a user was made: it says so, and
 * marks the user's row (PLAN AP.7).
 */
export function createdHref(name: string): string {
  return routeHref(['users'], { created: name });
}

/**
 * The page that makes a user (PLAN AP.7, `#/users?new`): the form of
 * Account, Access, Sign-in and Limits that the list of users had. Made, it
 * goes back to the list, which says so; Cancel goes back without making
 * anything. What may be made is the API's to say.
 */
export function NewUserScreen() {
  const id = useId();
  const action = useAction();
  const [name, setName] = useState('');
  const [password, setPassword] = useState('');
  const [email, setEmail] = useState('');
  const [roles, setRoles] = useState<string[]>([]);
  const [groups, setGroups] = useState<string[]>([]);
  const [limit, setLimit] = useState(NO_SIZE);
  const defaultLimit = useDefaultUploadLimit();
  // Whether the last create named a limit: only then is a 503 said to be of the level.
  const [namedLimit, setNamedLimit] = useState(false);
  // The user's own limits of sending by email (ADR-0053); empty, the deployment's hold.
  const [shareSize, setShareSize] = useState(NO_SIZE);
  const [sharePerDay, setSharePerDay] = useState('');
  const sharingDefaults = useSharingDefaults();
  const [namedShareLimit, setNamedShareLimit] = useState(false);

  const create = (event: FormEvent) => {
    event.preventDefault();
    // Empty, the deployment's default holds: nothing is sent. Otherwise the
    // bytes typed, or - when they are not a size - the rule, before anything is sent.
    let maxUploadBytes: number | undefined;
    if (limit.text.trim() !== '') {
      try {
        maxUploadBytes = parseSize(limit.text, limit.unit);
      } catch (error) {
        action.fail(error);
        return;
      }
    }
    let maxShareBytes: number | undefined;
    let maxSharesPerDay: number | undefined;
    try {
      if (shareSize.text.trim() !== '') {
        maxShareBytes = parseSize(shareSize.text, shareSize.unit);
      }
      maxSharesPerDay = perDayOf(sharePerDay) || undefined;
    } catch (error) {
      action.fail(error);
      return;
    }
    setNamedLimit(maxUploadBytes !== undefined);
    setNamedShareLimit(maxShareBytes !== undefined || maxSharesPerDay !== undefined);
    void action.run(async () => {
      const made = await unwrap(
        api.POST('/users', {
          body: {
            name,
            roles,
            groups,
            // Without a password the user cannot sign in to the console.
            password: password === '' ? undefined : password,
            email: email.trim() === '' ? undefined : email.trim(),
            max_upload_bytes: maxUploadBytes,
            max_share_bytes: maxShareBytes,
            max_shares_per_day: maxSharesPerDay,
          },
        }),
      );
      navigate(createdHref(made.name));
    });
  };

  return (
    <>
      <p className="page-trail text-body-secondary">
        <a href={routeHref(['users'])}>Users</a>
      </p>
      <h1 id="create-user">Create a user</h1>
      <ProblemNotice
        error={action.error}
        explain={namedShareLimit ? explainShareLimitUnavailable : namedLimit ? explainLimitUnavailable : undefined}
      />

      <section className="card card-body panel" aria-labelledby="create-user">
        <form className="user-form" onSubmit={create}>
          <FormSection title="Account" lead="The name the user signs in with and is known by.">
            <div className="form-section-pair">
              <div className="field">
                <label className="field-label" htmlFor={`${id}-name`}>
                  User name
                </label>
                <input
                  id={`${id}-name`}
                  className="form-control"
                  name="name"
                  required
                  autoCapitalize="none"
                  spellCheck={false}
                  autoComplete="off"
                  aria-describedby={`${id}-name-help`}
                  value={name}
                  onChange={(event) => {
                    setName(event.target.value);
                  }}
                />
                <div id={`${id}-name-help`} className="form-text">
                  Up to 64 letters, digits and + = , . @ _ -, starting with a letter or digit. It cannot be changed later.
                </div>
              </div>
            </div>
          </FormSection>
          <FormSection title="Access" lead="What the user may do, through their roles and the groups they are in.">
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
          <FormSection title="Sign-in" lead="How the user signs in to the console. Both are optional.">
            <div className="form-section-pair">
              <div className="field">
                <label className="field-label" htmlFor={`${id}-password`}>
                  Password
                </label>
                <SecretInput
                  id={`${id}-password`}
                  name="password"
                  value={password}
                  onChange={setPassword}
                  describedBy={`${id}-password-help`}
                />
                <div id={`${id}-password-help`} className="form-text">
                  At least 12 characters. Without one the user cannot sign in to the console; API keys still work.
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
          </FormSection>
          <FormSection title="Limits" lead={LIMITS_LEAD}>
            <div className="form-section-pair">
              <MaxUploadField
                id={`${id}-limit`}
                value={limit}
                onChange={setLimit}
                defaultBytes={defaultLimit}
                help={`Optional. Leave empty for ${defaultLimitWords(defaultLimit)}.`}
              />
            </div>
            <div className="form-section-pair">
              <ShareLimitFields
                id={id}
                size={shareSize}
                onSize={setShareSize}
                perDay={sharePerDay}
                onPerDay={setSharePerDay}
                defaults={sharingDefaults}
              />
            </div>
          </FormSection>
          <div className="form-save">
            <div className="form-actions d-flex flex-wrap gap-2">
              <button type="submit" className="btn btn-primary" disabled={action.busy} title="Create this user">
                <i className="bi bi-plus-lg" aria-hidden="true" /> <span className="btn-text">Create user</span>
              </button>
              <a
                className="btn btn-outline-secondary"
                href={routeHref(['users'])}
                title="Back to the list of users without creating anyone"
              >
                <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Cancel</span>
              </a>
            </div>
          </div>
        </form>
      </section>
    </>
  );
}
