# ADR-0041: Bulk deletions that survive their node (entry schema 10)

- **Status:** accepted (2026-12-14, PLAN AG.11). Amends ADR-0040 (item 5 and its consequences).
  Amended 2026-12-15 (PLAN Goal AJ, ADR-0044): only deletions are ever resumed from the
  activity store - a run of name transformations (`transform-run`) is held in its node's
  memory, as uploads and the node's own passes are (`TestOnlyDeletionsAreResumed`); and
  the rule of a password-change mark - what was made at or before it plus
  `PasswordChangeMargin` (5 s) is ended - now applies to activities (item 5) as it does
  to sessions, and to name transformations set through the console.
- **Deciders:** Albie (the goal and three answers), Claude (the design).

## Context

ADR-0040 held every activity in the memory of the node that runs it: a node that stops
ends its activities as interrupted, and one that crashes forgets them. Albie asked that
activities survive a restart. Asked whether to store them through Raft - a new entry
schema, an irreversible change - he answered "Yes, new schema": bulk deletions are stored,
so that one resumes from where its walk had come after a restart or on another node;
uploads and the node's own passes stay per process, since their state cannot move. Asked
about the numbers, he answered "Deletions 10, AC moves to 11", and about the lease, "60
seconds".

## Decision

1. **What is stored.** A `delete-keys` or `delete-all` started while every member applies
   schema 10 is a record of the replicated state (`activity.Record`): the activity as it is
   shown, its owner node, the epoch of its claim, a lease, a cursor (the next key of a
   `delete-keys`, the last key dealt with of a `delete-all`), whether it was asked to stop,
   and the conditions of the request that started it (source address, TLS). The keys of a
   `delete-keys` (at most 1000) are stored beside it until it ends. Never a secret. Two
   bbolt buckets: `activities` and `activitykeys`. Bounds, across the cluster: 8 under way
   per user, 1024 in all, 64 MiB of keys; 1000 finished kept, 24 h.
2. **Five commands of schema 10**: `activity.create`, `activity.claim`,
   `activity.progress` (a checkpoint, which renews the lease), `activity.cancel`,
   `activity.end`. Each is decided where it is applied, by the domain's rules
   (`activity.Create`, `Claim`, `Checkpoint`, `RequestCancel`, `End`), on the leader's
   time: every member decides alike. Every change after a create names the holder and its
   epoch and is refused when they are no longer the record's. Only the holder proposes a
   claim, a progress or an end of its own name (`Store.Subject`, node RPC's `Propose`).
3. **Who runs it.** Its owner. The owner checkpoints every 5 s, or after 1000 objects. A
   node that restarts takes its own records back at once (`Resume`); once a lease of 60 s
   has run out, any gateway may claim the record (a sweep every ~10 s), the first claim
   winning. An owner without a checkpoint for 30 s begins no new delete (the fence); a
   delete it began ends within 20 s, before anyone may claim. Clocks are assumed within
   10 s of each other.
4. **Where it goes on from.** The cursor and the stored counts cover only the unbroken run
   of finished objects. Keys dealt with after the last checkpoint are dealt with again on a
   resume: a resumed `delete-keys` first looks up each key's newest version in the index
   (`ObjectService.Newest`, judged as the delete of the key is: no read permission is
   needed) and does
   not delete one that is gone or is a delete marker (no second delete marker in a bucket
   that keeps versions); a resumed `delete-all` lists after the cursor, where deleted keys
   are no longer listed, and leaves every object written after the deletion started
   (its `ModifiedAt` after the record's start). The fence is asked right before each delete, after that lookup.
   The fence is counted from when a checkpoint, a claim or a creation was sent, never from
   when its answer came.
5. **As whom.** The initiator rebuilt as they are now (as the refresh of ADR-0040 does) with
   the stored conditions; a root deletion resumes only while the root key is the same. A
   removed user, a revoked key or a replaced root key ends the record `failed`. So does,
   for one started from the console, a mark of ended sessions (a changed password, a
   revocation) when the deletion was started at or before the mark plus
   `PasswordChangeMargin` (5 s), since the two times may come from two gateways' clocks
   (amended 2026-12-15, PLAN Goal AJ).
6. **Kill switch.** `activity.cancel` first - a record no live owner holds ends at once -
   then the node RPC of ADR-0040, best-effort, so that it still takes effect at once. The
   owner also learns of it from its next checkpoint, and a node that claims a record asked
   to stop ends it at once, deleting nothing. Whether a deletion is stored is asked of the
   store, not of a node's report.
7. **Ends.** The end of a run that finished by itself is retried, the lease kept by
   checkpoints meanwhile, until it is taken or refused (up to twice the lease); a claimed
   record with nothing left to do is ended `done`, never run again; ends not reached by a
   run (stopped before a takeover, an initiator who is gone) are audited as runs' ends are.
   A creation whose answer was lost is read back; if it is not found it is asked to stop -
   Raft orders that after a creation still on its way, which then ends without deleting -
   and the failed start is audited. One stored while its node stops is
   answered as started and resumed. The state counts the size of the keys itself, caps
   them at 1000, and keeps every record within its bounds after every command.
8. **Below level 10** nothing changes: deletions are held in memory, as in ADR-0040. No
   data is converted; the first entry of schema 10 makes the state schema 10, which the
   release of schema 8 refuses: there is no way back without the state from before.
   **Schema 9 is reserved** for PLAN Goal AC, which was not finished: every binary refuses
   an entry of it, and Goal AC moves to schema 11.
9. **No new event type**: start, cancel and end are audit records; each delete keeps its
   own event.

## Consequences

- A deletion of 50 000 objects goes on when its node is killed, about a minute later, on
  another node, and at once on its own node when it restarts.
- Up to the objects in flight at a takeover may be deleted twice: a no-op where versions
  are not kept, and avoided by the newest-version check where they are.
- The counts after a resumed `delete-all` leave out what was deleted after the last
  checkpoint and before the takeover: deleted + failed + skipped = listed still holds.
- Evidence: `TestTheEntriesOfSchema10ArePinned`, `TestStoredDeletionsAreAppliedByTheRules`,
  `TestAStateOfSchema10IsOpenedOnlyByABinaryOfSchema10`, `TestRollingUpgradeToSchema10`,
  `TestAStoredDeletionResumesOnAnotherNode`, `TestANodeTakesItsOwnDeletionBack`,
  `TestADeletionResumesAfterItsNodeStops` (4 nodes, a node killed and one restarted), and
  `TestRollingUpgradeFromSchema8ToSchema10` with the binaries of build 403.

## Alternatives considered

- **The leader alone runs stored deletions** (as replication resync): the leader may not be
  a gateway, and a restarted node would wait for it.
- **Schema 9**: Goal AC had reserved it; a later "9" of AC would have been applied by a
  binary of 10 without AC's checks, and the replicas would have diverged.
