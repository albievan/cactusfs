# ADR-0059: Request throttling and optional request queues (entry schema 20)

- **Status:** accepted, as built (2026-12-26, PLAN BR.18; proposed 2026-12-24, PLAN
  BR.0; built in BR.1 to BR.17). Release 0.24.0. The items below describe what is built,
  with the review fixes folded in where they belong; "As built" below gathers what
  changed from the proposal. The choices are defaults on the stricter reading until
  Albie answers open questions 167 to 182 of the threat model, listed at the end.
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0006 (IAM, the single authorizer, the audit trail), ADR-0039 and
  ADR-0047 (sub-buckets, paths of at most 959 bytes), ADR-0040 (activities and the
  governor: the node's own work), ADR-0051 item 12 (the client's address behind trusted
  proxies, `ClientAddresses.Of`).
- **Amends:** ADR-0040 (foreground requests may now be refused or held back by an
  administrator's throttle; the governor still never slows them, and the node's own
  services and activities are not throttled).
- **Entry schema 20, after ADR-0058's 19 (PLAN Goal BQ).** One replicated document,
  `throttle.settings.put`. **One-way from the first schema-20 entry written once every
  member is at level 20** - a throttle document, or any upload, completed multipart
  upload or sub-bucket made, by anybody, which from level 20 is written in schema 20
  whether or not throttling is ever set: deploy only at Albie's word, with a copy of the
  metadata taken first. Release 0.24.0.
- **No new Go dependency.** The limiter is our own GCRA (see "Alternatives").

## Context

Albie, 2026-12-24: "Add configurable API request throttling and optional request queues.
Throttle configuration: Allow administrators to set a request rate limit for each of these
scopes: User, S3 client, Connection, Bucket, Subbucket. A limit of 0 means unlimited
requests. A positive value sets the maximum rate in requests per second; for example, 1
means one request per second. Provide global default limits for users and buckets. Apply
a global default when no limit is configured for the applicable scope. Define and document
how limits at different scopes interact when a request is subject to more than one limit.
Queue configuration: Let administrators turn backend request queuing on or off. Queueing
on: The backend queues throttled requests and processes them in FIFO order. Allow queue
settings at the user, S3 client, connection, bucket, and subbucket scopes, with global
defaults where no scoped setting exists. Queueing off: The backend does not queue
requests. The calling API client is responsible for handling throttling responses and
retrying or delaying requests as appropriate. Expose the configuration and relevant queue
status through the API, and provide the necessary admin controls. Specify how the system
handles queue capacity, request timeouts, failures, and throttling responses so behavior
is predictable for both administrators and API clients."

1. Today nothing limits how fast an authenticated caller sends requests. The only
   per-node bounds are the governor's (ADR-0040: background work gives way to uploads and
   downloads, which are never slowed), the activity limits (16 running, 8 an initiator,
   256 a node), the sign-in and password-reset throttles per address, and the body and
   time bounds of each adapter (`adminIOTimeout`, 15 s).
2. One tenant can therefore take a gateway's capacity from the others, and an S3 client
   in a loop can do so without meaning to.
3. A gateway is stateless (CLAUDE.md §2); a cluster has several. A limit that is to mean
   "requests per second" to an administrator must say what it means across them.

## Decision

### Scopes

1. **Five scopes**, each with its own limiter key (`throttle.Scope`, `throttle.Facts`):
   - **user** - the user's name. A user's console sessions and API keys share it. The
     root credentials are the reserved key `*root`; every anonymous request a bucket
     policy admits shares `*anonymous`. Neither can name a user (`iam.ValidateName`).
   - **S3 client** = **access key** - the access key ID a request was signed with on
     the S3 API, or given as the bearer credential on the admin API. Not the User-Agent:
     it is written by the client, spoofable and not unique.
   - **Individually per user and per API key** (Albie, 2026-12-24: "remember to apply
     throttling to api keys as well, it needs to be indevidually for user and api
     keys"): every user and every API key is its own limiter - a limit of either scope,
     scoped entry or default, is not shared between two users or two keys (an entry's
     never; a default's while the node keeps fewer than 40 000 limiters of the scope -
     past that, the users or keys the default limits share one overflow limiter held to
     the default, item 38). A request
     made with a key passes its key's limit **and** its owner's user limit; a console
     session has no key and passes its user's limit only.
   - **connection** = **client address** - on the S3 API the TCP peer, as `aws:SourceIp`
     is decided today; on the admin API `ClientAddresses.Of` (trusted proxies only).
     IPv4 is limited per address (/32), IPv6 per /64. Entries are CIDR prefixes written
     from their first address in canonical form; IPv6 entries are at most /64 (an entry
     of /128 would share a /64 limiter with another entry's addresses). The most specific
     entry holding the address wins; **each address is its own limiter** under it (an
     entry of 10.0.0.0/8 at 5 rps gives every address 5 rps, not the /8 together -
     question 175).
   - **bucket** - the bucket a request names; none for a request naming no bucket.
   - **sub-bucket** - `bucket/path`, the path as `bucket.ValidateDeepSubBucketPath`
     accepts it. Every configured ancestor of the key (or of a listing's prefix) applies,
     found as `bucket.SubBucketChain` finds them, only at depths an entry names, **from
     the compiled settings - never the registry**, so admission reads no metadata.

### The rate model

2. **Rates** are decimal requests per second, 0.001 to 100 000 with three decimals,
   stored as the integer `rate_milli` (1000 = 1 rps, 500 = one request every 2 s). **0 is
   unlimited: no limiter at all.** **Burst** is 1 to 100 000; 0 (or absent) is the
   default max(1, ceil(rate)).
3. **GCRA** (`throttle.Limiter`): an emission interval T = 1/rate, rounded up to the
   nanosecond so it never passes the rate, and a tolerance (burst-1)·T. Over any window
   W a limiter lets at most burst + W/T requests start (property-tested, cancels
   included). A limiter reads no clock and takes no lock: the admission service passes the
   time and holds a stripe lock.

### Defaults and overrides

4. **Global defaults for user and bucket** (Albie), and for access key and address
   (question 167); every default is 0 in a new deployment. **No default for sub-buckets**
   (question 168): a sub-bucket is limited only by an entry.
5. **A scoped entry replaces its scope's default for that key only**; an entry of rate
   0 exempts the key. Entries of other scopes still apply.

### Interaction - every limit must admit

6. **A request must pass every applicable limit; the most restrictive decides.**
   `throttle.Admit` computes each limiter's earliest start, t = the latest of them:
   - t is now: **admitted** - every limiter takes the request;
   - else, if queueing allows it: **queued** - every limiter reserves it at t and it waits
     until t;
   - else **refused** - and **no limiter changes**, so a refused request costs no scope
     anything (property-tested).
   Locks are taken in stripe order, so admissions over overlapping limiters do not
   deadlock and each is atomic.
7. **The scope reported** is the one whose limiter holds the request back longest; a tie
   goes to the first of user, access key, address, bucket, sub-bucket. When the node's
   queue is full the scope is `node`.

### Cluster modes

8. **`divided`** (default): each gateway enforces rate/G and a burst of
   max(1, ceil(burst/G)), G = the gateway nodes not revoked (1 standalone), so the
   configured rate is a **cluster-wide maximum** whatever the load balancer does (the
   interval rounds up; the burst may exceed by up to G-1 across the cluster). Unevenly
   balanced clients see less than the configured rate. **`per_node`**: each gateway
   enforces the limit as configured (question 169). G changes with the topology and is
   taken up within ~1 s. When the topology cannot be read, the G in force stays (a WARN
   is logged once when reading starts to fail, by error kind, and an info line when it
   works again); only a node that has never compiled takes G = 1, so in that first
   window, until the topology is read, it enforces the full configured rate in mode
   `divided`. Exact cluster-wide limiting is refused (see "Alternatives").

### Queues

9. **Switches.** A global switch `queue.enabled` (default **off**) and `queue:
   inherit|on|off` on each default and entry. An entry that inherits takes its scope
   default's mode; a default that inherits takes the switch. **While the global switch is
   off nothing is queued** ("Queueing off: The backend does not queue requests"), whatever
   a scope says; while it is on, `off` on a default or entry opts that limit out.
10. **The holder rule.** A request is queued only when **every limiter holding it back**
    (whose earliest start is after now) allows queueing. Limiters that would admit it now
    do not vote, but still reserve it at t.
11. **Max wait** = the smallest `max_wait_ms` among the holders (each inherits entry ->
    scope default -> global `queue.max_wait_ms`, default 5000, 100 to 60 000). A computed
    wait beyond it is **refused at once - never timed out later**: a client learns in
    microseconds, not after waiting (question 179).
12. **Depth.** Each holder's key may have at most `queue_depth` requests waiting
    (inherited the same way, global `queue.depth` default 100, 1 to 10 000). A request
    counts in the queues of its holders only.
13. **Node capacity** `queue.node_capacity` (default 1000, 10 to 50 000): requests waiting
    on one node in all. Full - a holder's or the node's - is an immediate refusal.
14. **FIFO meaning.** Per limiter key, in reservation order: **no request starts before one
    reserved earlier on the same key** (property-tested). There is no head-of-line
    blocking across keys that share nothing: users wait only behind requests of the keys
    they share (their own user, key and address; the bucket and sub-buckets they write
    to). A request held back by a bucket also holds the later requests of its own user
    behind it, by the same rule.
15. **Cancel and rollback.** A client that disconnects while waiting cancels its ticket:
    it leaves the queues at once, and each reservation that is still the last of its
    limiter is given back, leaving the limiter as if it had never been made; any other
    reservation is not given back. **A cancel never raises the rate** (property-tested).
    A change of a limit makes earlier reservations of that limiter final.
16. **Shutdown.** On SIGTERM, queued requests are answered at once with 503 and
    `Retry-After: 1` on both APIs (S3 `SlowDown`; an admin problem of status 503), before
    the drain; they never started, so a retry on another node is safe.
17. **Changes while queued.** A new document applies to **new admissions** within ~1 s
    (the admission service compiles a document when its revision changes). Waiting
    requests keep the start time they were given. A limiter whose limit changed keeps what
    it let through: requests still owed at the old rate are owed at the new one, **but
    the carry-over is bounded** - the limiter's next free time is left at most the new
    burst's tolerance plus 60 s (the longest max wait) ahead of now. Lowering 1000 rps
    with a full 60 s backlog to 1 rps therefore holds the key back for about a minute,
    not 17 hours. The arithmetic saturates (never more than 2^62 ns ahead), so no change
    of limit or of G, however extreme, wraps a limiter round to "reset".

### Where admission happens

18. **In both inbound adapters, after authentication and before the body is read or the
    request routed.** Only the adapter knows the operation, and authentication names
    the user and key. A queued PUT's body stays in the socket; a client sending
    `Expect: 100-continue` waits for the continue. A refused request's body is drained
    within today's bounds (or the connection closed), as other early refusals are.
19. **SigV4 and presigned URLs** are checked at arrival: the date window and expiry are
    judged before the wait, so a granted wait never makes a valid request expire.
20. **Admin deadlines.** The admin adapter extends the read and write deadlines by the
    granted wait, so `adminIOTimeout` (15 s) counts from the start, not from arrival.
21. **Before authentication (S3).** A non-consuming check of the address's limiter
    (`Peek`): if the address alone would be refused, the signature is not computed. A
    failed authentication charges one token of its address's limiter (past the share of
    addresses, see item 38). The admin API charges nothing for a failed authentication;
    its unauthenticated operations keep their own per-address attempt limits. A CORS
    preflight (`OPTIONS`) is checked with `Peek` and never charged.
22. **Not in use cases.** The use cases stay unaware of rates; authorization stays in the
    single authorizer. Throttling only refuses or delays; it never admits what the
    authorizer would deny. Bucket limits are charged before authorization, so only to
    authenticated requests: an anonymous (unsigned) request is limited by `*anonymous`
    and its address alone, never by a bucket, key or prefix limit, so that
    unauthenticated clients cannot use up a private bucket's limit or fill its queues
    (review of BR.10; question 173).

### Exemptions and break glass

23. **Never throttled:** health, readiness, metrics, the console's assets, Swagger UI and
    the contract, node RPC and Raft, the node's own services and activities (governor;
    question 176), the session endpoints and the throttle endpoints - so **an
    administrator can always undo a bad setting**. As data (`throttle.Exempt`,
    `throttle.ExemptOperations`), by operationId: `signIn`, `getSession`, `signOut`,
    `unlockSession`, `getOpenAPIJSON`, `getOpenAPIYAML`, `getThrottleSettings`,
    `putThrottleSettings`, `explainThrottle`, `getThrottleStatus` (BR.1 uses these
    names). Nor is any admin operation that needs no credential (`security: []`): the
    pipeline admits only authenticated requests, so `signIn`, `getPasswordReset`,
    `requestPasswordReset`, `confirmPasswordReset`, `inspectEmailShare`,
    `claimEmailShare`, `downloadEmailShare` and the contract skip admission; guessing
    there is held by their own per-address attempt limits (failed sign-ins, a reset's
    request and confirmation, a share's inspection and claim; a download needs the
    ticket a claim gives). No S3 operation is exempt; an S3 CORS preflight is refused
    when its address is already held back, but never charged. Incoming site replication
    is throttled as its access key is (question 177).
24. **Root and cluster-admin are not exempt** (question 178); an entry of rate 0 for
    `*root` or a user exempts them explicitly.
25. **The console is throttled** like any client and honours 429 (question 170).
26. **Break glass:** `--throttle-enforce=false` (`CACTUSFS_THROTTLE_ENFORCE`) per node
    enforces nothing on that node; it is logged at start and shown in the status.

### Responses and client guidance

27. **S3: 503 `SlowDown`** with `Retry-After` (seconds, rounded up, at least 1:
    `throttle.RetryAfterSeconds`). aws-sdk-go-v2's standard retryer treats `SlowDown` as
    a throttling error and retries it with back-off; with its attempts raised to 10 it
    recovered in every case tested (`TestThrottlingAcrossTheCluster`), and with the
    default 3 a client may still see `SlowDown` when a limit is tight. The AWS CLI was
    not tried.
28. **Admin API: 429 problem `Throttled`** with `Retry-After` and `scope` (`user`,
    `access_key`, `address`, `bucket`, `sub_bucket`, `node`) - **the scope type only**:
    never a rate, a key, another tenant's name or the limiter's state.
29. Both say how long until the limiters would have let the request through. No
    `RateLimit-*` headers yet (question 171). The domain sentinel is `domain.ErrThrottled`
    (PLAN BR.4).
30. **Client guidance** (README "Throttling", BR.18): honour `Retry-After`; retry GETs;
    retry mutations only with an `Idempotency-Key` (admin) or when idempotent (S3 PUT of
    a whole object is); with queues on, expect added latency up to the max wait.

### Status, metrics, privacy

31. **`GET /throttling/status`** asks every node (`NodeService.ThrottleStatus`, as
    Settings does; a node that does not answer is named): enforcing or not, G,
    queued/capacity, queued per scope, counters (`admitted`, `admitted_after_wait`,
    `refused_queue_off`, `refused_wait`, `refused_full`, `cancelled`), wait p50/p95/max
    over 5 minutes, live limiters. `?top=true` adds the 10 busiest keys per scope -
    personal data (users, addresses), so only for holders of `admin:GetThrottleStatus`.
32. **Metrics** `cactusfs_throttle_*` carry scope, verdict and reason labels only - **no
    key, user, bucket or address label** (cardinality test, BR.12).
33. **Refusals are not audited** (question 172): a flood would flood the trail. Changes of
    the settings are.

### Storage

34. **One document**, `throttle.settings.put`, entry schema 20, bbolt bucket `throttle`:
    `revision`, `enabled`, `mode`, `defaults`, `queue`, `entries` (`throttle.Settings`).
    Validated in the domain (`Settings.Validate`): the bounds above, at most **1000
    entries** and **512 KiB** encoded, distinct keys, keys valid for their scope. A put
    names the revision it was based on (**CAS, 409** when it moved). Entries' keys are
    checked to exist (user, key, bucket, sub-bucket) **at put** only; later the status
    and Explain show `exists: false` and the entry stays (question 182).
35. **Audited** as `admin:PutThrottleSettings` with a bounded diff of what changed.
36. **Level gate:** below metadata level 20 a put is 503, and nothing is enforced.
37. **IAM:** `admin:GetThrottleSettings` and `admin:GetThrottleStatus` (cluster-admin,
    auditor), `admin:PutThrottleSettings` (cluster-admin).

### Memory and performance bounds

38. Limiters live in a striped registry per node. An idle limiter (as a new one would be)
    is evicted exactly every 30 s. At most **200 000** limiters per node, **a fifth per
    scope** (user, access key, address, bucket, sub-bucket), so that addresses - which
    unauthenticated clients choose - never crowd out the limiters of users and keys.
    **Entries always bind.** A user, access key, bucket or sub-bucket an exact entry
    limits keeps a limiter of its own outside the share (one per entry, so `MaxEntries`,
    1000, bounds them; they neither take nor need the share). An address an entry (a
    CIDR) matches keeps its own limiter while the share has room; past it, every address
    of that entry without one shares the **entry's overflow limiter**, held to the
    entry's limit (one per entry, also bounded by `MaxEntries`), for anonymous and
    authenticated requests alike; `Peek` consults it, and a failed authentication from
    the network is charged to it when it would admit one now (fourth review of BR.8), so
    failed signatures from an entry's network stay held to the entry. Exempt entries
    (rate 0) stay exempt. **Defaults bind within the share.** Past its share, the keys a scope's
    default limits share the scope's **overflow limiter**, held to that default - never
    the limit of the key that reaches it last, and never an entry (a ban would become
    every newcomer's limit). Past the share of addresses, **the address default binds
    only anonymous requests**: an authenticated request from an address the default
    limits, without a limiter of its own, skips the address scope and is held by its
    user's and key's limits; `Peek` lets such an address through; a failed
    authentication from it makes no limiter and charges nothing (one from an address an
    entry matches is charged to the entry's overflow, as above). So an anonymous flood from
    fresh addresses (IPv6 /64s of a /48) that fills the share holds back only anonymous
    newcomers, never one with the right credentials. `DefaultSettings` sets no user or
    key default: a deployment with an address default alone leaves authenticated
    newcomers unlimited during such a flood, so the operator guide recommends user and
    key defaults. A warning in the explanation or the status would need a contract
    change and is not made. A flood of distinct keys costs bounded memory and is
    limited, not admitted (reviews of BR.8).
39. **The unlimited path takes no lock and allocates nothing** (`AppendResolved` into a
    reused slice; tested). Targets: unlimited 0 allocations and < 50 ns; five limiters
    < 2 µs (benchmarks, BR.8). Queue memory is bounded by node capacity × one ticket.

## As built (2026-12-26, PLAN BR.18)

What the build added to, or changed from, the proposal - each in its item above, with
the tests that prove it:

- **Per-scope shares** (item 38, review of BR.8): the node's 200 000 limiters are shared
  out a fifth to each scope (user, access key, address, bucket, sub-bucket), so failed
  authentications and anonymous requests from many addresses fill the share of addresses
  only, and users and keys keep limiters of their own -
  `TestFailedAuthenticationsNeverCrowdOutUsersAndKeys`.
- **Entries always bind** (item 38, third review of BR.8): a user, access key, bucket or
  sub-bucket an exact entry limits keeps its own limiter outside the share; an address a
  CIDR entry matches, past the share, shares the entry's overflow limiter at the entry's
  limit, anonymous or authenticated; an entry of rate 0 stays exempt; an address that
  kept its own limiter when the share filled is still held to it -
  `TestEntriesHoldPastEveryShare`, `TestAnOwnAddressLimiterHoldsPastTheShare`.
- **Overflow at the default** (item 38, reviews of BR.8): past its share, the keys a
  scope's default limits share one overflow limiter held to that default - never the
  limit of the key that reached it last, never an entry's; sub-buckets have no default,
  so no overflow - `TestTheOverflowLimiterHasOneLimit`, `TestOverflowLimitIsTheDefault`.
- **Anonymous requests** (item 22, review of BR.10, question 173): an unsigned request a
  bucket policy admits is limited by `*anonymous` and its address only - never by a
  bucket, key or prefix limit - so unauthenticated clients cannot use up a private
  bucket's limit or fill its queues - `TestThrottleRequestFacts`, the anonymous rows of
  `TestThrottledRequestsAreAnsweredSlowDown` (s3api).
- **Authenticated newcomers past the share** (item 38, second review of BR.8): an
  authenticated request from an address the default limits, with no limiter of its own,
  skips the address scope and is held by its user's and key's limits; `Peek` lets such
  an address through - `TestAnAnonymousFloodNeverLocksOutNewcomers`.
- **Failed signatures** (items 21 and 38, fourth review of BR.8, PLAN BR.17): within the
  share a failed authentication is charged to its address's limiter; past it, from an
  address a CIDR entry matches, to the entry's overflow limiter when it would admit one
  now; from an address only the default limits, to nothing - `TestThrottlerBeforeAuthentication`,
  `TestEntriesHoldPastEveryShare`, `TestFailedAuthenticationsNeverCrowdOutUsersAndKeys`.
- **G on a failed topology read** (item 8, review of BR.8): the G in force stays; only a
  node that never compiled takes G = 1 - `TestThrottlerKeepsTheGatewaysWhenTheViewFails`.
- **A bounded audit diff** (item 35): at most 20 keys named per list of the diff, then
  "and k more" - `TestTheAuditOfAChangeIsBounded`.
- **One-way at level 20** (header, "Rolling upgrade"): any upload, completed multipart
  upload or sub-bucket made at level 20 is written in schema 20, not only a throttle
  document - `TestTheEntriesOfSchema20ArePinned` (a put, a completed upload and a
  sub-bucket at level 20 are written in schema 20), `TestRollingUpgradeFromSchema19ToSchema20`.
- **Across a cluster and in the binary** (PLAN BR.13, BR.17): four gateways in mode
  `divided`, break glass on one node, 503 `SlowDown` and 429 `Throttled` with
  `Retry-After`, aws-sdk-go-v2's standard retryer (attempts raised to 10) recovering by itself, FIFO with queues
  on, a change applied within 2 s, the status of every node -
  `TestThrottlingAcrossTheCluster`, `TestTheServedNodeThrottles`,
  `TestThrottleEnforceIsBreakGlass`.
- **The console** (PLAN BR.14 to BR.16): Settings > Platform > Throttling edits the
  document (with its revision; a 409 says it changed), explains a request and shows the
  status of every node; the console's client sends a GET or HEAD, or a change with an
  `Idempotency-Key`, again after 429 `Throttled` - at most 3 times, for waits of at most
  10 s - and the upload engine waits out `Retry-After` - `web/src/api/throttle.test.ts`,
  `web/src/screens/throttling.test.tsx`, `web/src/uploads/engine.test.ts`.

Residuals, each also in the threat model:

- A bucket limit is shared by every tenant writing to the bucket: one tenant can use up
  a bucket's limit for the others.
- An authenticated principal can name made-up buckets to fill the share of buckets;
  then buckets the default limits without a limiter of their own share the bucket
  overflow at the bucket default (a bucket an entry limits keeps its own).
- Past the share of addresses, failed signatures from an address only the default
  limits are not limited per address (CPU only; accepted).
- A deployment with an address default and no user or key default leaves authenticated
  newcomers unlimited while an anonymous flood fills the share of addresses; nothing
  warns of it (the operator guide recommends user and key defaults).
- Behind SNAT or a proxy that is not trusted, many clients share one address limiter;
  the S3 listener has no trusted proxies (question 174).
- In mode `divided`, unevenly balanced clients see less than the configured rate, the
  burst may exceed by up to G-1 across the cluster, a node that has never read the
  topology enforces the full rate until it does, and a node started with
  `--throttle-enforce=false` still counts in G but admits everything, so the
  cluster-wide maximum does not hold through it.
- Past a scope's share (40 000 limiters a node), the users or keys its default limits
  share one overflow limiter held to the default; entries keep their own.

## Consequences

- An administrator can bound any tenant, key, address, bucket or sub-bucket, and a
  configured rate is never exceeded across the cluster in mode `divided`.
- A shared bucket limit is shared by every tenant writing to it: one tenant can use up
  a bucket's limit for the others (residual, threat model).
- With queues on, latency rises by up to the max wait before a request is refused;
  waiting requests hold a connection each (bounded by node capacity).
- Behind SNAT or a proxy that is not trusted, many clients share one address limiter.
- Bucket limits are charged before authorization, to the bucket a request names. An
  authenticated principal can name made-up buckets (about 40 000 per eviction window)
  to fill the share of buckets, after which buckets the default limits without a
  limiter of their own - real ones included - share the bucket overflow, held to the
  bucket default; a bucket an entry limits keeps its own limiter. A limiter only for
  buckets that exist was
  refused: the throttler has no local, cached set of buckets, and a metadata read per
  request is not worth it (residual, threat model; review of BR.8).
- Past the share of addresses, failed signatures from an address without a limiter that
  only the default limits are not limited per address (one from an address an entry
  matches is charged to the entry's overflow limiter): they cost CPU only, generated secrets cannot be guessed, and
  it is no worse than rotating /64s below the share (accepted, threat model).
- A metadata copy is needed before the release, and no rollback once the first
  schema-20 entry is written at level 20 (see "Rolling upgrade").

## Alternatives considered

- **Exact cluster-wide limiting** (a shared counter, or a leader round trip per request).
  Refused: a round trip per request, and a meta outage would stop every request.
- **`golang.org/x/time/rate`.** Refused: the domain imports nothing outside the standard
  library and `internal/domain`, and admission across several limiters must be atomic
  (look at all, then take from all or none), which its token bucket offers only through
  reservations that cannot be rolled back exactly.
- **The User-Agent as the S3 client.** Refused: client-written, spoofable, not unique.
- **Per-TCP-connection scope.** Refused: HTTP/2 multiplexes, and a client opens more
  connections at will; the address is what a connection is from.
- **Queueing in the binding scope's queue only.** Refused: the other limiters would admit
  the request later without having reserved it, and could exceed their rate.
- **Throttling inside use cases.** Refused: the body would already be read, and use cases
  would learn about transports.
- **Node-local flags only.** Refused: Albie asked for admin controls through the API, and
  nodes would disagree.
- **Sharing schema 19 with ADR-0058.** Refused: BQ and BR are released separately; every
  replicated setting so far has had its own command and schema.

## Rolling upgrade 19 -> 20

- `entrySchema20`, `stateSchema20`, `MetadataVersion` 20; `throttle.settings.put` is
  proposed only at level 20; below it the API answers 503 and no node enforces.
- A node of 0.23.0 never sees the entry: the level rule keeps it from being proposed
  while one remains.
- **One-way:** the first schema-20 entry written once the cluster is at level 20 makes
  the state schema 20 - a throttle document, or any upload, completed multipart upload or
  sub-bucket made, which is written in the cluster's schema (`writtenAt`); upgrade only
  at Albie's word with a metadata copy; `TestRollingUpgradeFromSchema19ToSchema20` proves the way up.

## Tests

- Domain (BR.2, BR.3): `Settings.Validate` tables (bounds, keys, CIDR canonical form,
  sub-bucket paths tied to `bucket.ValidateDeepSubBucketPath`, 1000 entries, 512 KiB);
  `Resolve` tables and an oracle (most specific CIDR, /32 and /64 keys, sub-buckets as
  `SubBucketChain`, entry over default, 0 = no limiter); `Divide` never passes the rate;
  GCRA burst then rate; properties: at most burst + W/T over any window, cancels
  included; a refusal changes nothing; FIFO per key; a cancel never raises the rate;
  a change of limit carries a bounded backlog and saturates at the extremes;
  queue rules (switch, holders, max wait, depth, node capacity); `FuzzValidate`,
  `FuzzResolve`, `FuzzAdmit`.
- raftmeta: schema-20 golden, revision CAS, the level gate, equal hashes.
- App: refresh by revision, G from topology, eviction, overflow, cancel on disconnect,
  shutdown drain, status fan-out; benchmarks.
- Adapters: SlowDown and 429 with `Retry-After` and scope only; no body read while
  queued; 100-continue; presigned and anonymous; the exempt table matches operationIds.
- Binary and integration: 1 rps standalone; four nodes in mode divided; queue on FIFO;
  change seen within 2 s; break glass; aws-sdk retry (10 attempts) recovers; s3-compat at baseline;
  the rolling upgrade.

## Open questions (threat model 167 to 182)

167. Defaults beyond user and bucket (default: access key and address too, at 0).
168. A default for sub-buckets (default: none).
169. `divided` or `per_node` by default (default: divided).
170. Throttle console sessions (default: yes).
171. `RateLimit-*` headers (default: no).
172. Audit each refusal (default: no).
173. Charge bucket limits only after authorization (default: no, but only authenticated
     requests are charged to bucket, key and prefix limits; unauthenticated clients are
     limited by `*anonymous` and their address).
174. Trusted proxies on the S3 listener (default: no, a separate decision).
175. Address entries per address or shared per prefix (default: per address).
176. Throttle server-side activities per item (default: no).
177. Exempt incoming site replication (default: no).
178. Root and cluster-admin exempt (default: no).
179. Max wait capped at 60 s and node capacity 1000 (default: yes).
180. Fractional rates down to 0.001 (default: yes).
181. Its own schema 20 and release 0.24.0 (default: yes).
182. Entries outliving deleted users and buckets (default: kept, `exists: false`).
