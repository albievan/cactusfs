# ADR-0051: Sending a file by email with a one-time link and a one-time password (entry schema 16)

- **Status:** accepted (2026-12-20, PLAN AT.16; proposed 2026-12-19, PLAN AT.0).
  **Albie decided four points on 2026-12-19** (open questions 105, 106, 116, 119):
  - **Q105:** the capability link is accepted (item 6).
  - **Q106:** the AE-2 writer is built on stdlib primitives (item 3).
  - **Q116:** two emails (item 8).
  - **Q119:** the trusted-proxies setting is built (item 12).
  **Albie answered open questions 107 to 113 on 2026-12-21** (ADR-0053): whoever may read
  a version may send it (item 2); `bucket-admin` also reads every share (item 11);
  records are kept 120 days (item 11); OIDC users wait for a step-up (item 2); Deflate
  stays (item 3); the largest file and the files a day are settable per user, the
  settings the default (item 10).

  **He answered four more on 2026-12-21 (PLAN Goal AX):** Q114 (a broken transfer may be
  retried - the default kept), Q115 (deleting the source voids the share, item 7), Q117
  (the sender's address in the recipient's messages, item 8), Q118 (the PNG approved).
  Open questions 107 to 113 keep the defaults below until he answers them.

  Implemented by PLAN AT.1 to AT.15:
  - AT.2: `internal/domain/share`; AT.3: `s3:ShareByEmail`, the `admin:` actions of
    shares and the share principal with `share:Receive` in `iam.Decide` (item 6).
  - AT.4: the three messages in `internal/domain/mail`, the mark's PNG.
  - AT.5: `ports.EmailShares`, `ports.SharingSettingsStore`, `ports.ArchiveSealer`, the
    fake `porttest.MemEmailShares`, `Schema16Contract` and `BelowLevel16Contract`.
  - AT.6: `internal/adapters/aeszip`.
  - AT.7: entry schema 16 (`internal/adapters/raftmeta/schema16.go`, item 9).
  - AT.1, AT.8 to AT.11: the contract, `app.EmailShareService`, `app.ReceiveService`,
    `app.ShareSweeper`, `app.SharingSettingsService`, the handlers, the wiring and
    telemetry; AT.10a: `--trusted-proxies`, `--client-ip-header`.
  - AT.12 to AT.14: the console's Email button and dialog, the recipient's page
    (`#/receive`), Settings › Sharing and the section Email shares.
  - AT.15: four nodes (`TestSendingAFileByEmail`) and the rolling upgrades from schema 15
    and from 0.12.0, schema 14 (`TestRollingUpgradeFromSchema15ToSchema16`,
    `TestRollingUpgradeFromSchema14ToSchema16`).

  What was decided while they were built is written in below.
- **Deciders:** Albie (the goal, PLAN Goal AT, and the four answers), Claude (the design).
- **Builds on:**
  - ADR-0006 (API keys, the single authorizer).
  - ADR-0014 (the console user).
  - ADR-0027 (a password typed again into a session).
  - ADR-0036 (email).
  - ADR-0040 (an initiator's rights).
  - ADR-0046 (the settings pattern).
  - ADR-0049 (entry schema 15, portable names).

## Context

Albie (2026-12-19): "Add an Email button next to each file or object. When a signed-in
user clicks it, send a security code to their registered email address; then require them
to enter the destination email address, their account password, and that security code,
and verify all three before proceeding. The destination can be any email address,
including one not registered in the system. After verification, compress the file using
the maximum supported compression and email the destination a one-time download link.
Send the recipient a one-time password they must enter to download the file, and use that
same password to decompress it. The email must clearly explain that the recipient should
use the same one-time password both to authorize the download and to decompress the file.
Make the email professional and branded with the platform name, version, and logo. Set
the link's default expiry to 60 minutes; allow admins to change it in system settings, up
to a maximum of 24 hours. Expire the link after one successful download. Add a database
table to record the destination email, the user who sent the file, the file's full path,
when the sender's security code was requested, when the download was completed, and the
recipient's email address and IP address."

The constraints of `CLAUDE.md`:

- **§2:** one authorizer for every request; the write path (encrypt, erasure-code, durable
  on a write quorum, commit through Raft, then acknowledge); no key becomes a path; events
  come from applied entries.
- **§3:** always encrypted; no primitive of our own; no anonymous access unless a bucket
  policy grants it; every step audited; no secret logged; air-gapped.
- **§10:** what must never be done.

The recipient has no account. The stdlib writes no AES ZIP, and no pure-Go 7z writer
exists.

## Decision

1. **The flow.**
   1. A console session asks for a code for one object version. A worker mails it to the
      sender's own address.
   2. The sender sends the destination, their password and the code; all three are judged
      together.
   3. A bounded builder seals the version into a package and stores it.
   4. `share.create` commits it.
   5. Two emails go out: the link, then the one-time password.
   6. The recipient opens the link (inspect), types the password (claim) and downloads.
   7. `share.complete` records when the download completed and from which address.
2. **Sender verification.**
   - **Who:** console sessions only; an API key or a presigned request gets 403.
   - **The right:** the single authorizer judges `s3:GetObjectVersion` and the new
     `s3:ShareByEmail` on the object: the version is pinned when the code is issued and
     read by its ID from then on; pinning the current version (no `version_id`) reads it
     as `s3:GetObject` besides (PLAN AT.8, 2026-12-20). The authorizer is asked before
     anything else is judged, so that a locked session meets it first.
   - **The password:** judged by `SessionService.Confirm` - Argon2id, the per-address
     limiter and the audit; the fifth wrong password ends the session.
   - **The code** (`share.NewCode`, `share.CodeRequest`):
     - 8 decimal digits, drawn without bias; only its Argon2id hash is kept.
     - It works once, for `share.CodeLife` (10 minutes), for the version it was issued for.
     - 5 wrong codes void it, and a 15-minute cooldown follows.
     - At most 3 codes per user per 15 minutes, counted from replicated records.
   - **One answer:** on the sender's own request the password and the code are both
     checked, and every refusal gets the same answer; the audit records which failed. A
     request that is not there, or another user's, gets the same answer after the
     password and the code are hashed against a decoy (made once at start), so the time
     of the answer does not tell them apart; nothing is counted.
   - **OIDC users** cannot share until a step-up ADR (open question 110).
3. **The package: ZIP, Deflate level 9, WinZip AE-2 with AES-256**
   (`internal/adapters/aeszip`).
   - **Archive layout.** The archive is written by `archive/zip.Writer.CreateRaw`. One
     entry, with these header fields:
     - method 99;
     - general-purpose flags 0x1 (encrypted), 0x8 (data descriptor) and 0x800 (UTF-8);
     - version needed 5.1;
     - the AES extra field `0x9901`, holding `{7 bytes: vendor version 2, "AE",
       strength 3, real method 8}`;
     - CRC 0, as AE-2 specifies.
   - **Data layout.** The entry's data is the 16-byte salt, the 2-byte verifier, the
     ciphertext and the 10-byte tag.
   - **Keys.** PBKDF2-HMAC-SHA1 with 1000 iterations, which AE-2 fixes, derives 66 bytes:
     the AES-256 key, the HMAC key, and the verifier.
   - **Order.** Deflate at `flate.BestCompression` comes first, then AES in CTR mode, then
     HMAC-SHA1 over the ciphertext, truncated to 80 bits.
   - **Sizes.** They are known only after the data. The sealer puts them in the header
     before the archive is closed, and `archive/zip` writes the data descriptor and the
     central directory from it: 32 bits, or 64 bits with a zip64 extra field above 4 GiB.
     This is confirmed in Go's `archive/zip/writer.go` (`fileWriter.writeDataDescriptor`,
     `Writer.Close`) and by `TestSizesOver4GiBAreZip64`. Because that path takes the
     MS-DOS time and the 32-bit sizes from `FileHeader` fields deprecated for readers, one
     lint exclusion confines `SA1019` to `aeszip.go`.
   - **The counter.** AE-2's counter is a little-endian integer from 1, which
     `cipher.NewCTR` (big-endian) cannot make. That mode over `crypto/aes`'s
     `cipher.Block` (`ctr.go`, about 25 lines) is the one construction of ours. **Albie
     ruled it a mode, not a primitive (open question 106, 2026-12-19).**
   - **Proof.**
     - PBKDF2-HMAC-SHA1 vectors of RFC 6070 and RFC 3962, and AES-256 of FIPS-197.
     - The keystream as AES of each counter, carries included.
     - A golden archive.
     - A reader written in the tests from the specification, used by a fuzzed round trip
       and the tamper tests.
     - Real 7-Zip and `bsdtar` in a digest-pinned container (`-tags integration`,
       including a body over 4 GiB).
   - **Streaming.** The body is read in 64 KiB blocks. Neither the file nor the package is
     ever whole in memory, and neither is written to local disk.
   - **Passwords.** The sealer takes 8 to 128 bytes of printable ASCII, so that every tool
     turns the password into the same bytes.
   - **The entry's name** is `share.ArchiveEntryName(key)`:
     - the key's last segment when it is portable (`bucket.ValidatePortableName`);
     - otherwise, each run of other characters becomes `_`, leading and trailing dots and
       underscores go, and a Windows device name gets the prefix `file-`;
     - at most 251 bytes, keeping an extension of up to 16 bytes;
     - `file` when nothing is left.

     So no tool can extract it outside its directory. The package's file name is that
     name plus `.zip`. AE-2 does not encrypt names; the name is in the email too.
   - **Compatibility matrix** (PLAN AT.15):
     - **verified:** 7-Zip 25.01 (`7z`, Debian trixie's `7zip`) and libarchive's
       `bsdtar` (Debian trixie's `libarchive-tools`) test, list and extract every sample
       byte for byte - a text, an incompressible file, an empty one and one over 4 GiB
       through zip64 - and refuse a wrong password (`TestRealToolsOpenTheArchive`,
       `-tags integration`, run 2026-12-20);
     - expected, not verified by us: WinZip, WinRAR, PeaZip, Keka and The Unarchiver
       (readers of AE-2);
     - not in Windows Explorer's zip, nor in Info-ZIP `unzip` 6.0;
     - macOS Archive Utility is unverified.

     Checked on 2026-12-19 on the coder's Mac: libarchive 3.7.4 (`/usr/bin/bsdtar`)
     extracts the archives byte for byte (a text, 1 MiB of noise, 4 GiB + 12 345 bytes of
     zeroes through zip64), and refuses a wrong password and a changed byte ("bad
     Authentication code").
4. **Storage: an ownerless extent, no system bucket.**
   - The package is written by `ObjectService`'s write path: a fresh data key wrapped by
     the KMS, AES-256-GCM segments, erasure-coded, fsynced on a write quorum.
   - It is committed by `share.create`, which names the extent and its encryption.
   - `raftmeta.IsDataReferenced` answers true while a share names the extent, so the
     collector, heal and scrub stay correct.
   - A package is not healed by version; for at most 24 hours it tolerates up to parity
     shards lost on read.
   - It is discarded when the share ends.
5. **Secrets** (`internal/domain/share`).
   - **The one-time password** (`share.NewOTP`):
     - 20 symbols of Crockford's base32 in upper case (`0-9A-Z` without `I L O U`), 100
       bits, written `XXXXX-XXXXX-XXXXX-XXXXX`;
     - one byte's top 5 bits give a symbol, so no byte is rejected and there is no bias;
     - it is the package's password exactly as written;
     - the page normalises any case, missing dashes and spaces, and Crockford's `I`, `L`
       to `1` and `O` to `0` (`share.NormaliseOTP`);
     - only its Argon2id hash is kept.
   - **The link's token** is 32 random bytes in hexadecimal. Only its SHA-256 is kept. It
     sits in the URL fragment (`<console_url>/#/receive?token=`), so it never reaches a
     server log, a proxy or a `Referer`.
   - **The download ticket** is 32 bytes, posted as a form body, hash only.
   - Nothing secret is logged, audited or returned after the moment it is made.
6. **The capability (Albie accepted it, open question 105, 2026-12-19).**
   - The token and the one-time password together authenticate a *share principal*
     (`iam.Principal{Share: <id>}`).
   - The single authorizer allows it `share:Receive` on `share/<id>` and nothing else.
   - `share:Receive` is in no catalogue, and a policy naming it is refused.
   - No object is ever reachable anonymously: the recipient reaches only the sealed
     package of one share.
   - Built in PLAN AT.3: the rule sits in `iam.Decide`, before the rules of services,
     nodes and root, so that no principal but the share's own - root included - is
     allowed `share:Receive`, and a share principal is allowed nothing else. Its
     resource, `arn:cactusfs:share:::share/<id>`, is one no policy can name. Until the
     contract names a rule of its own (PLAN AT.1), an explanation tells it as
     `no_user`.
7. **One successful download** (`share.Share` transitions, applied at each entry's time).
   - **Claim.** `share.claim` gives the download to one ticket for `ClaimLease` (2
     minutes). Of two claims in one log the second is refused with
     `domain.ErrShareClaimed`.
   - **Renewal.** The serving node renews every 60 s (`RenewLease`, 3 minutes), and only
     when bytes were read since the last renewal: a download that stalls loses its claim.
     The response is written under the stall deadline of previews. No renewal is taken
     past `MaxPastExpiry` (6 hours) after the link's expiry. The renewal that opens a
     download marks the claim opened: one ticket opens one download.
   - **Completion.** When the last byte is written, `share.complete` ends the link.
   - **A broken transfer** lets the claim lapse, and the link may be claimed again while
     it lives (open question 114; `TestADownloadOutlivesItsNode` kills the serving node).
   - **Expiry.** A claim made before expiry may finish after it. The sweeper expires a sent
     share past its time that no claim holds, and takes a build older than an hour for
     failed.
   - **Wrong passwords.** 5 wrong one-time passwords void the share.
   - **The sender re-checked.** At a claim the sender must still be enabled and allowed;
     otherwise the share is voided (`VoidSenderNotAllowed`).
   - **The source (Albie, 2026-12-21, open question 115).** At a claim, once the one-time
     password and the sender are judged, the version sent and its key must still be
     there: a version removed, a key whose newest version is a delete marker or a bucket
     gone voids the share (`VoidSourceDeleted`, `source-deleted`) and discards its
     package. In a bucket that keeps versions a newer version beside the one sent does
     not. In one that keeps none the version sent is "null", which every write replaces:
     a "null" version committed after the share was sent (`SentAt`, by which its package
     was read) is another file, so a file overwritten, or deleted and stored again, voids
     the share too. Nodes' clocks that differ blur that line by their skew. If the void
     cannot be written, the refused claim is audited on its own. A void reason is free text of entry
     schema 16, so no metadata level is needed; a node of 0.14.0 serving a claim still
     downloads it.
   - **Proof.** `TestPropertyAtMostOneDownload` (2000 random sequences over two nodes)
     shows at most one completion, only by the holding ticket.
8. **The emails (two to the recipient: Albie, open question 116, 2026-12-19).**
   - **Order:** the package is committed (`share.pack`), then the share is marked sent,
     which fixes the expiry the emails state, then the link and then the password are
     mailed. Emails that fail mark the share failed (allowed of a sent share no download
     holds). The Subject is folded, one encoded-word a line.
   - **Three messages:** the code to the sender; the link to the recipient; then the
     one-time password, with no link.
   - **Both recipient messages say** the same sentence (`mail.SamePasswordSentence`): "Use
     this same one-time password twice: to authorize the download, and to open
     (decompress) the ZIP file."
   - **They also say:**
     - the sender's user name;
     - the file's name and size, and the package's;
     - the expiry, as an absolute UTC time and "within N minutes";
     - that the link works for one download;
     - which tools open AES ZIP files (`mail.ToolsSentence`);
     - "CactusFS <version>" in the footer.
   - **The sender's address (Albie, 2026-12-21, open question 117).** Both recipient
     messages name the sender "alice (alice@example.com)": the address recorded with the
     share, validated as a user's address and escaped. The Subject keeps the user name.
   - **The sender's message (Albie, 2026-12-20, PLAN Goal AU; it replaces "no free text of
     the sender's").** The sender may write to the recipient: `message` of `POST
     /email-shares`, plain text of at most 1000 characters (`share.NormaliseMessage`: UTF-8,
     line breaks made line feeds, no other control character but the tab; characters that
     override the direction of text are taken out).
     - Only the link's email shows it, under "Message from <user>:", as a quotation ("> "
       before each line of the text part, a bordered block in the HTML), so that it does not
       read as words of the product's. It is escaped, and never made a link here
       (`TestTheSendersMessage`, `FuzzSendersMessage`).
     - It is held in memory beside the one-time password until it is mailed, and kept
       nowhere: not in the share's record, the log or the audit trail, which says only
       `message_characters`. So entry schema 16 does not change.
     - **Rolling upgrade.** A node of 0.13.0 ignores `message`: until every node runs
       0.14.0, a send it answers mails the file without it. No metadata level gates it; the
       window is the upgrade's, and a deployment of one node has none.
   - **MIME structure.** `multipart/related` holds a `multipart/alternative` of a
     quoted-printable text part and an HTML part, plus the mark as `image/png`, inline,
     `Content-ID: <mark@cactusfs>`. The HTML shows it by `cid:`; no remote URL is named but
     the link (`TestNoRemoteResources`).
   - **Injection.** The boundaries hold `=_`, which neither quoted-printable nor base64
     writes. The Subject is RFC 2047-encoded, and `=?` in a name is broken up. Names are
     validated (UTF-8, no control character, at most 255 bytes) and escaped by
     `html/template`. `FuzzShareMessageHeaders` proves no input adds a header, a part or a
     tag.
   - **Branding.** The mark is `docs/brand/favicon.svg` rendered to a 96 x 96 PNG (shown at
     48 px). The words "cactus"+"FS" and "Secure object storage" are text beside it, in the
     colours of `BrandLockup`.
   - **The PNG.** `make brand-png` renders the PNG with a renderer of the standard library
     (`internal/tools/brandpng`, build tag `tools`) instead of `resvg` in a container. It
     reads the master and paints its own elements; it does not redraw. A 384 px rendering
     differs from macOS QuickLook's rendering of the same SVG by 0.05/255 on average and
     11/255 at most, at antialiased edges. Both copies are committed:
     `docs/brand/cactusfs-mail-mark.png`, and `internal/adapters/mail/brand/mark.png`,
     embedded and held equal by a test (open question 118).
9. **Entry schema 16.**
   - **Commands:** `share.settings.put`, `share.code.issue`, `share.code.fail`,
     `share.create` (which consumes the code in the same entry), `share.pack` (the stored
     package recorded on a share still preparing: the commit of the package, before any
     email names the link), `share.sent` (needs the package), `share.failed`,
     `share.otp.fail`, `share.claim`, `share.claim.renew`, `share.complete`,
     `share.revoke`, `share.void` (a sender who may no longer send), `share.expire` (at
     most 100), `share.purge` (at most 1000 shares, as many code requests and cooldowns).
     All ride one entry field, `email_share`. Each carries its audit record and is judged
     by the domain's transitions at the entry's time; the limits (3 codes in 15 minutes,
     the cooldown, shares a day) are counted from the rows. The code is consumed when the
     sender sends, not after the build, which may outlast the code's ten minutes (PLAN
     AT.7, 2026-12-20).
   - **bbolt buckets** (times are 8 bytes of Unix nanoseconds, big-endian):
     - `emailshares`: id to record;
     - `emailsharetokens`: token hash to id;
     - `emailsharesbysender`: `user\x00created\x00id`;
     - `emailsharecodes`: `code\x00id` to the request, with its rows `user\x00user\x00t\x00id`
       and `time\x00t\x00id`, and `cooldown\x00user`;
     - `emailsharesbytime`: `live\x00deadline\x00id` while a share lives - its deadline is the
       build's while it prepares (`build_by`, stored in the record by `share.create`: an
       hour and the size at 1 MiB/s from the entry's time), the link's expiry once sent -
       and `ended\x00ended\x00id` after; an expiry walks the live rows in deadline order and
       stops at the first past its time. Both deadlines are read from the record, never
       recomputed, so a later release's constants cannot move a row;
     - `emailsharedata`: data ID to share ID while a share that has not ended names its
       package (what `IsDataReferenced` asks);
     - `emailsharesettings`.
   - **Frozen constants.** What the apply judges by is part of the format, pinned by
     `TestTheConstantsOfSchema16AreFrozen`: `BuildTimeout` (1 h), `BuildRate` (1 MiB/s),
     `ClaimLease` (2 min), `RenewLease` (3 min), `MaxPastExpiry` (6 h), `CodeLife` (10 min),
     `CodeWindow` and `CodeCooldown` (15 min), `CodesPerWindow` (3), `MaxCodeFailures` and
     `MaxOTPFailures` (5), and the age at which code requests are purged (24 h). A change
     of any needs a schema 17.
   - **Upgrade.** A golden file pins the schema, and below level 16 every mutation answers
     503. Raising the level is one-way, as every rise has been; the metadata is copied
     first.
10. **Settings › Sharing** (`share.Settings`, the ADR-0046 pattern):
    - on or off (default on);
    - the link's life: 5 to 1440 whole minutes, default 60;
    - the largest object: 1 byte to 64 GiB, default 2 GiB;
    - shares per user a day: 1 to 1000, default 20;
    - record retention: 1 to 3650 whole days, default 90.
11. **The table and its readers.**
    - **Ownership is the authorizer's** (review of 2026-12-20): a share records its sender's
      name and when their user was made (`SenderUserCreatedAt`); the use case names the
      sender on the request (`iam.Request.ShareSender`) only when the caller is that user,
      made at that time, and `iam.Decide` gives the sender their own shares when no policy
      speaks - an API key's own policy and a Deny still hold. A user made again under the
      name owns none of them, and a claim of such a share voids it.
    - **Fields:** sender, sender email, the object's bucket, key and version (the full
      path), destination (the recipient's email), sizes, when the code was requested,
      created, sent, expires, downloaded, the recipient's IP, status and void reason.
    - **Who reads it:** the sender reads their own shares. `admin:ListEmailShares`,
      `admin:GetEmailShare` and `admin:RevokeEmailShare` cover all of them;
      `cluster-admin` holds them, and `auditor` holds List and Get by its wildcards.
    - **Never returned:** hashes, extents and claims.
    - **Retention.** Records are purged a retention after they end. The audit trail keeps
      every step for ever.
12. **Public endpoints and the client's address.**
    - **The endpoints:** `POST /email-shares/receive` (inspect), `.../receive/claim` and
      `.../receive/download`. They are `security: []` in the contract and judged through
      the capability, without a cookie or CSRF; they take `Idempotency-Key` and do
      nothing with it, as every public operation that changes something.
    - **Availability.** `GET /email-shares/availability` tells any signed-in caller - a
      locked session too, as `getSession` - whether files can be sent (sharing on, mail
      configured, level 16), for the console's Email button. It says nothing of any user.
    - **Answers** carry `Cache-Control: no-store`, `Referrer-Policy: no-referrer` and
      `X-Content-Type-Options: nosniff`.
    - **Limits.** 20 attempts per source address (IPv6 by /64) per 15 minutes per node;
      every attempt is audited with the address.
    - **The trusted-proxies setting** (Albie, open question 119, 2026-12-19; PLAN AT.10a):
      - **The flags:** `--trusted-proxies` / `CACTUSFS_TRUSTED_PROXIES` (CIDRs, empty by
        default; `0.0.0.0/0` and `::/0` refused) and `--client-ip-header` /
        `CACTUSFS_CLIENT_IP_HEADER` (`x-forwarded-for`, the default, or
        `cf-connecting-ip`).
      - **When a header is read:** only when the TCP peer of the admin listener is in a
        trusted range.
      - **X-Forwarded-For** is read from the right, skipping trusted hops; the first
        untrusted hop is the client, and an unreadable hop stops at the proxy that wrote
        it. At most 32 hops are read.
      - **CF-Connecting-IP** must appear exactly once.
      - **Scope.** It is a setting of each node (the path to its own listener), applied
        where the admin API takes a request's address (`adminapi.ClientAddresses`), so it
        reaches the audit, the sign-in and password-reset limiters and `aws:SourceIp`
        there.
      - **The S3 listener** keeps the TCP peer: SigV4 and bucket policies judge it there,
        and the plan scopes the setting to the admin listener.
      - **Not yet covered:** `/metrics`' own authentication on the admin listener still
        records the peer (PLAN AT.11).
13. **No events.** No `cactusfs.share.*`: nothing consumes them, the audit trail already
    carries each step and is exported, and recipient emails and addresses stay off NATS
    and webhooks.

## Errors

Three sentinels are added to `internal/domain/errors.go`, with wire names, and an
existing one is given a wire name, as their refusals are made in the apply of an entry
and cross a node boundary:

| Sentinel | Wire name | Management API | S3 API |
|---|---|---|---|
| `ErrShareGone` | `share_gone` | 410 `ShareGone` | 500 (never met) |
| `ErrShareClaimed` | `share_claimed` | 409 `ShareClaimed` | 500 (never met) |
| `ErrCodeSpent` | `code_spent` | 410 `SecurityCodeGone` | 500 (never met) |
| `ErrTooManyAttempts` (existing, made a wire name, PLAN AT.7) | `too_many_attempts` | 429 `TooManyAttempts` (unchanged) | 500 (unchanged) |

`share.ErrNotDue`, an expiry asked too early, stays in the package: the leader's sweeper
proposes and reads it on one node.

## Consequences

- **A disclosure channel** to any address. It is bounded by the right `s3:ShareByEmail`,
  the password and code, the daily limit, the size limit and the audit.
- **Personal data.** Recipient emails and addresses sit in the Raft log and its snapshots
  until purge, and in the audit trail for ever (open questions 108, 109).
- **Packages are not healed** for up to 24 hours.
- **Recipients on Windows** need a tool (7-Zip), and on macOS probably too; the email says
  so.
- **A weak KDF.** AE-2's PBKDF2 has only 1000 iterations; the 100-bit one-time password
  carries the strength. A later "let users choose the password" would make it unsafe.
- **Client addresses** are right behind a proxy only when the operator names it.
- **Lint exclusions.** Two are confined to `aeszip`: SHA-1 (gosec G401/G505) in `ae2.go`
  and the tests' reader, as AE-2 prescribes it; and the deprecated `FileHeader` fields
  (SA1019) in `aeszip.go`, as `CreateRaw` needs them.

## Alternatives considered

- **7z.** Stronger (SHA-256 with 2^19 iterations, LZMA2, encrypted names), but no pure-Go
  writer exists.
- **`yeka/zip` or `alexmullins/zip` in production.** Unmaintained forks of the 2015
  `archive/zip`, carrying the same CTR code.
- **`yeka/zip` as a test-only reader** (planned, Decisions D3). Not added: the tests hold
  their own reader written from the specification, and the integration test runs real
  7-Zip and `bsdtar`. No `go.mod` change.
- **`resvg` in a container for the PNG** (planned, D13). Replaced by a stdlib renderer,
  which needs no image, works offline and is licence-clean.
- **A system bucket.** It would appear in ListBuckets, search, usage, quotas,
  replication, lifecycle, transformations and notifications.
- **One email.** Both secrets would travel together.
- **A public endpoint outside the authorizer.** Against §3.
- **The first started download ends the link.** Stricter, but less forgiving (open
  question 114).
- **ZipCrypto.** Broken.
- **An encrypted PDF, or a presigned S3 URL.** Neither has a recipient password that also
  opens the file.

## Upgrade and test

The rolling test to schema 16, `make test-chaos`, the single-use cluster test (twenty
claims of one link at once across the four nodes, in `TestSendingAFileByEmail`: one
ticket, nineteen 409), a download whose node is killed mid-stream
(`TestADownloadOutlivesItsNode`: the claim lapses with its lease, the link is claimed
again through another node, downloaded once, complete, and then 410) and the archive
opened by 7-Zip (`7z`) and `bsdtar` (PLAN AT.15).
