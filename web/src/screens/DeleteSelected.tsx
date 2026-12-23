import { useEffect, useId, useRef, useState, type FormEvent, type KeyboardEvent } from 'react';

import { unlock } from '../api/client';
import { ConfirmButton } from '../ui/ConfirmButton';
import { refusalOf } from './DeleteAll';

/** What is said when another deletion began while the password was being checked. */
export const SELECTED_BEGAN_MEANWHILE =
  'Another deletion began while the password was being checked: nothing more was begun. Try again once it is over.';

interface DeleteSelectedProps {
  /** What is about to be deleted, as a question: "Delete 2 objects and 1 sub-bucket ...?". */
  question: string;
  /** How many sub-buckets are ticked: with one or more, the password is asked for. */
  subBuckets: number;
  /** How many plain folders are ticked (PLAN BA.1): with one or more, the password is asked for too. */
  folders?: number;
  /** True while the button may not be pressed: nothing ticked, a password being checked, a deletion on its way. */
  disabled: boolean;
  /** True while a deletion is on its way: one that began while the password was checked begins nothing more. */
  busy: boolean;
  /** Begins the deletion of what is ticked, once it is confirmed. */
  onConfirmed: () => void;
  /** Told when the password goes off to be checked, and when its answer came. */
  onChecking?: (checking: boolean) => void;
}

/**
 * "Delete selected". Objects alone are deleted after one confirmation. A
 * ticked sub-bucket is deleted with everything in it, the sub-buckets inside
 * included, so then the password of whoever is signed in is asked for first,
 * as "Delete all" asks for it (Albie, 2026-12-21, open question 120). So is
 * it for a ticked plain folder (PLAN BA.1), which is deleted with every
 * object under it: the stricter reading, as deleting a sub-bucket's objects.
 *
 * The password is judged by the SERVER through `POST /session/unlock`: the
 * check, throttle and audit trail of signing in. Only when it is accepted is
 * the deletion begun; each deletion is then still a request of its own,
 * judged by the authorizer. The password is in the field and nowhere else,
 * and the field is emptied the moment it is sent.
 */
export function DeleteSelected({ question, subBuckets, folders = 0, disabled, busy, onConfirmed, onChecking }: DeleteSelectedProps) {
  // Everything ticked that is deleted with all in it: sub-buckets and folders.
  const whole = subBuckets + folders;
  const [asking, setAsking] = useState(false);
  const [checking, setChecking] = useState(false);
  const [refusal, setRefusal] = useState<string | null>(null);
  const sending = useRef(false);
  const field = useRef<HTMLInputElement>(null);
  const opener = useRef<HTMLButtonElement>(null);
  const titleId = useId();
  // Whether this is still shown when the answer comes: what the user left
  // the screen of before the password was accepted is not begun.
  const shown = useRef(true);
  // Whether a deletion is on its way now, for the answer to the password,
  // which comes after the render that set it.
  const busyNow = useRef(busy);
  useEffect(() => {
    busyNow.current = busy;
  }, [busy]);
  const tellChecking = useRef(onChecking);
  useEffect(() => {
    tellChecking.current = onChecking;
  }, [onChecking]);
  useEffect(() => {
    shown.current = true;
    return () => {
      shown.current = false;
      if (sending.current) {
        tellChecking.current?.(false);
      }
    };
  }, []);
  useEffect(() => {
    if (asking) {
      field.current?.focus();
    }
  }, [asking]);
  // Once no sub-bucket or folder is ticked, the question with the password is put aside.
  useEffect(() => {
    if (whole === 0 && !sending.current) {
      setAsking(false);
      setRefusal(null);
    }
  }, [whole]);

  if (whole === 0) {
    return <ConfirmButton label="Delete selected" question={question} disabled={disabled} onConfirm={onConfirmed} />;
  }

  const close = () => {
    setAsking(false);
    setRefusal(null);
    opener.current?.focus();
  };

  const submit = (event: FormEvent) => {
    event.preventDefault();
    const input = field.current;
    if (input === null || sending.current || input.value === '') {
      return;
    }
    const password = input.value;
    input.value = '';
    // What was ticked when the password was given is what is deleted.
    const confirmed = onConfirmed;
    sending.current = true;
    setChecking(true);
    onChecking?.(true);
    setRefusal(null);
    unlock(password).then(
      () => {
        sending.current = false;
        if (!shown.current) {
          return;
        }
        setChecking(false);
        onChecking?.(false);
        if (busyNow.current) {
          setRefusal(SELECTED_BEGAN_MEANWHILE);
          field.current?.focus();
          return;
        }
        setAsking(false);
        confirmed();
      },
      (error: unknown) => {
        sending.current = false;
        if (!shown.current) {
          return;
        }
        setChecking(false);
        onChecking?.(false);
        setRefusal(refusalOf(error));
        field.current?.focus();
      },
    );
  };

  const onKeyDown = (event: KeyboardEvent<HTMLElement>) => {
    if (event.key === 'Escape' && !checking) {
      event.stopPropagation();
      close();
    }
  };

  return (
    <>
      <button
        ref={opener}
        type="button"
        className="btn btn-outline-danger"
        disabled={disabled || asking}
        onClick={() => {
          setRefusal(null);
          setAsking(true);
        }}
        title={`${question} ${subBuckets > 0 ? 'A sub-bucket' : 'A folder'} is ticked: it asks for your password first.`}
      >
        <i className="bi bi-trash" aria-hidden="true" /> <span className="btn-text">Delete selected</span>
      </button>
      {asking ? (
        <div className="delete-all" role="dialog" aria-labelledby={titleId} onKeyDown={onKeyDown}>
          <h3 id={titleId} className="delete-all-title">
            <i className="bi bi-exclamation-triangle" aria-hidden="true" /> {question}
          </h3>
          <div className="delete-all-what">
            {subBuckets > 0 ? (
              <p>
                <strong>A ticked sub-bucket is deleted with everything in it</strong>, the sub-buckets inside included. If
                the bucket keeps versions, they are kept, and a sub-bucket that still holds something stays. This cannot be
                undone.
              </p>
            ) : null}
            {folders > 0 ? (
              <p>
                <strong>A ticked folder is deleted with everything in it</strong>: every object under it, in the folders
                inside it too. If the bucket keeps versions, they are kept. This cannot be undone.
              </p>
            ) : null}
          </div>
          <form className="delete-all-form" onSubmit={submit}>
            <div className="notice-region" aria-live="assertive">
              {refusal === null ? null : (
                <div className="alert alert-danger notice" role="alert">
                  <p className="notice-title">{refusal}</p>
                </div>
              )}
            </div>
            <label className="field">
              <span>Your password</span>
              <input
                ref={field}
                className="form-control"
                name="password"
                type="password"
                autoComplete="current-password"
                required
              />
            </label>
            <div className="confirm">
              <button
                type="submit"
                className="btn btn-danger"
                disabled={checking || busy}
                title="Check the password on the server, then delete what is ticked"
              >
                <i className="bi bi-trash" aria-hidden="true" /> <span className="btn-text">Delete selected</span>
              </button>
              <button
                type="button"
                className="btn btn-outline-secondary"
                disabled={checking}
                onClick={close}
                title="Leave them as they are"
              >
                <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Cancel</span>
              </button>
            </div>
          </form>
        </div>
      ) : null}
    </>
  );
}
