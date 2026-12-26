# ADR-0040: Activities - bulk deletions run on the server, under a governor

- **Status:** accepted (2026-12-13, PLAN Goal AG). Item 5 amended by ADR-0041: at metadata level 10 a bulk deletion is stored through Raft and resumes when its node stops.
- **Deciders:** Albie (the goal), Claude (the design).

## Context

Albie: "if the user does a bulk delete spin up as many threads to allow faster execution
but must not slowdown the operation of the platform e.g. user delete 50000 files ... QoS is
always upload then download of objects. all operations must be run in the background and
even if the user exit the web frontend it must still run the operation the user started.
build a page to show all activities and which user/api key initiated the operation, add a
kill switch for the operation, the activity/operation must also show how many threads and
connections are assigned to the operation."

Until then "Delete selected" and "Delete all" ran in the browser: one `DELETE` per object,
eight at a time, and closing the tab stopped them. Nothing on the server knew a bulk
deletion was going on, nothing weighed it against uploads, and nobody but the tab could
stop it.

## Decision

1. **A bulk deletion is an activity of the server.** `POST /api/v1/buckets/{bucket}/deletions`
   takes the keys (1 to 1000) or `all` with a prefix and answers 202 at once. The gateway
   that took it runs it in the background; the browser may close and the session end.
2. **It runs as its initiator.** Every object is deleted by `ObjectService.Delete` with the
   initiator's principal, so the single authorizer judges each one and a key never exceeds
   its owner. Before anything is made, the caller must be allowed to delete the first key,
   or to list the bucket under the prefix. The initiator is found again every 5 s and
   before every page of a walk: a revoked or expired key, a disabled, removed or recreated
   user, or sessions ended by a change of password or a revocation stop the activity
   (`failed`, with the reason). Policy changes take effect within those 5 s.
3. **A governor shares the node out: uploads, then downloads, then the background.** Puts,
   parts and copies count as uploads; reads count as downloads until their body is closed;
   work of the node's own services is not counted. Foreground work is never slowed. The
   background budget is `max - 4 x uploads - 2 x downloads`, never below 1 and never above
   `max` (`--background-workers`, `CACTUSFS_BACKGROUND_WORKERS`; 0 is four for each
   processor, bounded to 4..256). It is split evenly over the running activities, at least
   one worker each; workers are added when the budget grows and leave between two deletes
   when it shrinks.
4. **Threads and connections are counted exactly.** "Threads" are an activity's live worker
   goroutines; "connections" its deletes in flight - each a commit through Raft and the
   removal of its shards. The node's totals are metrics (`cactusfs_background_*`,
   `cactusfs_foreground_inflight`).
5. **Held in memory, seen from every node.** An activity lives in the memory of the node
   that runs it: no Raft entry and no on-disk format change. `GET /activities`,
   `GET /activities/{id}` and `POST /activities/{id}/cancel` ask every node through two new
   NodeService RPCs (`Activities`, `CancelActivity`), as Settings does; a node that cannot
   be asked is named as not answering. Finished activities are kept for 24 h, at most 200
   a node. A node that stops ends its activities as `interrupted`; one that crashes loses
   them, and the console says to run the deletion again, which is safe.
6. **The kill switch.** A cancel stops what has not begun, lets every delete in flight
   finish (so none is left with an outcome nobody knows), and ends the activity
   `cancelled`. The initiator may see and stop their own activity without an admin action
   (ownership in `iam.Decide`, as the preview of one's own object, ADR-0028) unless a Deny
   says otherwise; anybody else needs `admin:GetActivity` / `admin:CancelActivity` on
   `activity/<id>`. The auditor sees every activity and stops none; the cluster-admin both.
7. **Bounded, and never a key name.** At most 16 run on a node (more wait, queued), 8 per
   initiator and 256 per node under way (429 beyond). Refusals are counted by fixed reasons
   ("access denied", "the object is locked" ...), never with a key or an error's text.
   The one exception is the prefix of a "delete all", which the activity names (it is what
   it deletes, and may be a whole key): it is shown to whoever may see the activity.
   Start, kill and end are audit records; each delete raises its own event from its
   applied entry, so no new event type is needed.
8. **The console follows, it does not delete.** Its deletions engine starts the activity,
   asks every second how it stands, and can stop it; signing out or closing the tab leaves
   it running, and a console opened again follows the user's own console deletions. The
   page Settings › Platform › Activities lists every activity the caller may see, with who
   started it (user and "console", the API key's ID, or the root key), its node, progress,
   threads and connections, and each node's load, with a Kill button where the server says
   the caller may use it.

9. **Uploads and the node's own work are activities too** (Albie's "all operations"). Every
   put and part in flight is one of its caller, with its bytes received of its size and a
   kill switch (`Tracker.BeginUpload`); its context is the request's without the
   request's end, so an upload whose bytes have all arrived is committed when the client
   has gone, and one whose client leaves sooner fails on the body it cannot read. A
   finished upload is forgotten at once unless it failed or was stopped. Every pass of
   the scrubber, the healer, the lifecycle worker, the garbage collector and replication
   resync is one started by the node (`Tracker.BeginService`, `Via: service`): before each
   object it calls `Governor.Yield`, which returns at once while the node serves nothing
   and otherwise waits up to 0.2 s, in proportion to what uploads and downloads take of
   the budget - its deadline set when it is called and only ever brought forward - and a
   pass waits at most half its time, so the node's own work gives way to them and still
   goes on at half its speed or more (the collector yields once an object, not once a
   shard). Its kill switch ends the pass: scrub, lifecycle and GC come again at their
   interval; a heal queues its object in hand again and the next begins another pass; a
   resync walks on at its next round. Only administrators see and stop them. The kill of
   an upload ends a read waiting for its client through the adapter's abort (the
   connection's read deadline, on the S3 API and the admin API). The console hands each
   upload to the browser's Background Fetch, through its service worker (`/sw.js`), where
   the browser has it: the browser goes on sending it after the tab is closed; elsewhere
   the page sends it, as before. Finished deletions and the rest have
   budgets of their own (200 and 100); an upload refused or failed for its client's
   reasons is not kept.

## Consequences

- A deletion of 50 000 objects goes as fast as the node can spare and no faster, and no
  longer depends on a browser tab.
- An upload's bytes are in its client until they are sent. Chromium browsers carry a
  console upload on after the tab is closed (Background Fetch); in a browser without it,
  what a closed tab had not sent never reaches the server, and that upload is not stored.
  Everything the server holds is finished by the server.
- An activity does not survive a restart. Making it survive needs a new Raft entry schema,
  an irreversible change for Albie to decide.
- The node's own work slows down under load by design: a scrub pass takes longer while
  the node is busy, and a garbage collection with it.

## Alternatives considered

- **Raft-replicated activities** that another node resumes: needs a schema change and
  checkpointing of walks; refused for now (see the consequences).
- **Keep the browser-driven deletions** with a larger window: does not meet "runs when the
  user exits", and puts no bound on what the server spends.
- **Throttle downloads to favour uploads:** read as weights on background work only; the
  foreground is never slowed.

## Amended by ADR-0059 (accepted 2026-12-26)

Amended by ADR-0059 (accepted as built 2026-12-26, PLAN Goal BR): an administrator's throttle may
refuse or hold back foreground requests (uploads and downloads included) before they
start. The governor itself is unchanged: it never slows foreground work, and the node's
own services and activities are not throttled (ADR-0059 item 23, open question 176).
