import { useEffect, useState, type ReactNode } from 'react';

import { useNoticeActions } from '../notices/context';
import { DeletionsContext } from './context';
import { createDeletions } from './engine';

interface DeletionsProviderProps {
  /** How often a deletion is asked about: see DeletionsOptions. The console passes none. */
  pollMs?: number;
  /** The user signed in: their deletions still running on the server are followed again. */
  user?: string;
  children: ReactNode;
}

/**
 * Gives everything beneath it the deletions of the console. It stands where
 * the uploads do - above the screens, so that a deletion goes on when another
 * screen is shown, and inside the signed-in part, so that what has not begun
 * ends with the session.
 *
 * A deletion runs on the server (PLAN Goal AG): a page that is reloaded or
 * closed leaves it running, and the console that opens again follows it.
 */
export function DeletionsProvider({ pollMs, user, children }: DeletionsProviderProps) {
  const { notify } = useNoticeActions();
  // One for as long as the provider is there. `notify` never changes.
  const [engine] = useState(() => createDeletions(notify, { pollMs, user }));

  useEffect(
    () => () => {
      engine.dispose();
    },
    [engine],
  );

  return <DeletionsContext.Provider value={engine}>{children}</DeletionsContext.Provider>;
}
