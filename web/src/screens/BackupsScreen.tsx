import { useEffect, useState } from 'react';

import type { BackupRun } from '../api/client';
import { BackupDestinations, RecoveryKey } from './BackupDestinations';
import { BackupHistory } from './BackupHistory';
import { BackupPlans } from './BackupPlans';
import { RestoreHistory } from './RestoreHistory';
import { RestoreWizard } from './RestoreWizard';

// Settings › Platform › Backups (ADR-0058, PLAN BQ.23-BQ.26): the backups
// and their history, the plans, the destinations, and restores. Every
// decision - what may be seen, changed, started or restored - is the API's;
// the page shows what it answers and asks it for what the user chooses.

/** What leaving the page asks while a recovery key is not confirmed stored. */
const LEAVE_WITH_KEY =
  'The recovery key of the repository just made is shown here once and never again. Leave without storing it?';

/** The parts of the page. */
const TABS = [
  { id: 'history', label: 'Backups', icon: 'bi-clock-history' },
  { id: 'plans', label: 'Plans', icon: 'bi-calendar-week' },
  { id: 'destinations', label: 'Destinations', icon: 'bi-hdd-network' },
  { id: 'restores', label: 'Restore', icon: 'bi-arrow-counterclockwise' },
] as const;
type Tab = (typeof TABS)[number]['id'];

interface BackupsScreenProps {
  /**
   * Whether the session was signed in to with a password, as the API says:
   * only such a session is offered Delete, which asks for the password. The
   * API decides; this chooses what is offered.
   */
  passwordSession?: boolean;
}

/** The Backups page. */
export function BackupsScreen({ passwordSession = false }: BackupsScreenProps) {
  const [tab, setTab] = useState<Tab>('history');
  // Grows when a backup or a restore was started, so that the lists ask again.
  const [started, setStarted] = useState(0);
  const [restored, setRestored] = useState(0);
  // The backup the wizard was opened on, and a fresh wizard for each.
  const [from, setFrom] = useState<{ run?: BackupRun; round: number }>({ round: 0 });
  // The recovery key of a repository just made: kept here, above the parts,
  // so that it is shown on each of them until it is confirmed stored; and
  // leaving the page - the console, or for another place in it - asks first.
  const [recovery, setRecovery] = useState<{ destination: string; key: string } | null>(null);
  const pending = recovery !== null;
  useEffect(() => {
    if (!pending) {
      return undefined;
    }
    const ask = (event: BeforeUnloadEvent) => {
      event.preventDefault();
    };
    // A move within the console - the sidebar, a link, the back button -
    // changes the fragment. The router's listener was added when the console
    // started, before this one, so it has already read the new fragment; but
    // React draws that change only after the event's listeners have run.
    // Kept here, this listener puts the fragment back without a history
    // entry and fires hashchange again, so the router reads this page's
    // fragment before anything is drawn: the page, and the key on it, stay.
    let here = window.location.href;
    const leave = (event: HashChangeEvent) => {
      if (event.newURL === here) {
        return;
      }
      if (window.confirm(LEAVE_WITH_KEY)) {
        here = event.newURL;
        return;
      }
      window.history.replaceState(window.history.state, '', event.oldURL);
      // The router reads the fragment again, and finds this page's.
      window.dispatchEvent(new HashChangeEvent('hashchange', { oldURL: event.newURL, newURL: event.oldURL }));
    };
    window.addEventListener('beforeunload', ask);
    window.addEventListener('hashchange', leave);
    return () => {
      window.removeEventListener('beforeunload', ask);
      window.removeEventListener('hashchange', leave);
    };
  }, [pending]);

  return (
    <>
      <p className="page-trail text-body-secondary">Settings · Platform</p>
      <h1>Backups</h1>
      <p className="text-body-secondary">
        Backups copy buckets and the deployment's configuration to another place, encrypted, so that they can be
        restored when this deployment loses them - to a mistake, ransomware or a disaster.
      </p>
      <div className="d-flex flex-wrap gap-2 mb-3" role="group" aria-label="Parts of the Backups page">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            className={`btn ${tab === t.id ? 'btn-primary' : 'btn-outline-secondary'}`}
            aria-pressed={tab === t.id}
            onClick={() => {
              setTab(t.id);
            }}
          >
            <i className={`bi ${t.icon}`} aria-hidden="true" /> {t.label}
          </button>
        ))}
      </div>
      {recovery === null ? null : (
        <RecoveryKey
          destination={recovery.destination}
          recoveryKey={recovery.key}
          onDone={() => {
            setRecovery(null);
          }}
        />
      )}
      {tab === 'history' ? (
        <BackupHistory
          passwordSession={passwordSession}
          round={started}
          onRestore={(run) => {
            setFrom((now) => ({ run, round: now.round + 1 }));
            setTab('restores');
          }}
        />
      ) : null}
      {tab === 'plans' ? (
        <BackupPlans
          onStarted={() => {
            setStarted((n) => n + 1);
            setTab('history');
          }}
        />
      ) : null}
      {tab === 'destinations' ? (
        <BackupDestinations
          onChanged={() => {
            setStarted((n) => n + 1);
          }}
          onRecoveryKey={(destination, key) => {
            setRecovery({ destination, key });
          }}
        />
      ) : null}
      {tab === 'restores' ? (
        <>
          <RestoreWizard
            key={from.round}
            from={from.run}
            onStarted={() => {
              setRestored((n) => n + 1);
            }}
          />
          <RestoreHistory round={restored} />
        </>
      ) : null}
    </>
  );
}
