# ADR-0036: Email, and resetting a password by it

- **Status:** accepted (2026-12-09, PLAN Goal W). Albie approved metadata schema 7 for it.
- **Deciders:** Albie (the goal, schema 7, "build our own"), Claude (the design).

## Context

Albie: "add an email setup … then build in a password reset function that will email the
user the link to reset the password. add an email address for the user so that the user
can request a password reset." CactusFS sent no email. A console user who forgot their
password needed an administrator. Email is a new outbound channel, a new unauthenticated
entry point and a new secret (the relay's password), in a product whose rules are
"every inbound request is authenticated" and "no secret unencrypted" (`CLAUDE.md` §3).
Albie chose to build the mail support ourselves rather than add a dependency; it is
written from RFC 5321 (SMTP), RFC 3207 (STARTTLS) and RFC 4616 (PLAIN) on Go's
`net/smtp`, and no other project's code was read.

## Decision

1. **A user may have an email address** (`User.Email`, at most 254 bytes, one `@`, no
   spaces or control characters, compared without regard to case). It is shown to
   whoever may read the user, set on create or update, and in the audit trail only as
   "set" or "removed".
2. **The deployment has at most one set of mail settings**, replicated through Raft:
   relay host and port, TLS mode, user name, the relay's password, the From address, the
   console's address and optionally a CA. They are read with `admin:GetMailSettings` and
   changed with `admin:PutMailSettings` (`GET/PUT/DELETE /mail/settings`, `POST
   /mail/settings/test`, five test messages a minute a node). The relay's password is
   sealed through the KMS - its own data key, bound by AAD to what it is - and is never
   returned, logged or audited; the API says only `password_set`.
3. **Transport.** `starttls` (STARTTLS is required, never opportunistic) or `implicit`
   TLS, 1.2 or newer, the relay's certificate always verified against the system's
   roots or the CA given. `none` is accepted only for a relay named by a loopback
   address. Connections go through `egress` - the deployment's `egress-allow`, never a
   cloud's metadata service - with a 10 s dial and a 30 s bound on the whole send.
4. **Links point at the console address in the settings**, `https` (or `http` on
   loopback alone), never at anything taken from a request: a request cannot make a link
   point at another host. The token is in the fragment (`#/reset-password?token=…`), so
   no server sees it in a request line, and the console takes it out of the address as it
   reads it.
5. **Asking for a link** (`POST /password-reset`, no credentials) names a user name or an
   address and is answered `202` at once, before anything is looked up; a worker on the
   node then finds the users it names (at most five sharing an address), skips one who is
   disabled, has no password or no address, or holds `cluster-admin` - through a role, a
   group or as a policy of their own (Albie, 2026-12-10) - and mails each a token. A link
   of a user who holds `cluster-admin` when it is redeemed is refused as any link that is
   no good is. "Holds `cluster-admin`" is read strictly (2026-12-10, PLAN Goal AA): also
   whoever may grant rights - change any user, group, role or policy, make a key for
   another user, or change themselves, a group they are in, a role or a policy they hold -
   as the authorizer decides. The check at redemption is made before the redeem entry,
   not in it: a user made cluster-admin in that moment can still redeem. Nothing in the answer
   or its timing says whether there was such a user. Limits, per node: five requests (and
   five confirmations) from one source address in 15 minutes, answered `429`; three links
   to one user in an hour, more dropped silently; 64 requests waiting, more dropped and
   logged.
6. **A token** is 32 random bytes, hex. Only its SHA-256 is kept, through Raft, for 30
   minutes. Redeeming it (`POST /password-reset/confirm`, no credentials) sets the new
   password (12 to 1024 characters, Argon2id), deletes every token of the user, and ends
   every session of the user - in one Raft entry. A token unknown, used, expired, or of a
   user disabled, deleted or without a password is refused the same way
   (`InvalidResetToken`, 400). Changing or deleting a user drops their tokens.
7. **Audited:** every request served (`auth:RequestResetLink`, succeeded per link or
   failed with a reason), every redemption (`auth:RedeemResetLink`), every refused token
   (as an authentication failure), and every change and test of the settings. Never a
   token, a password or the address a test went to.
8. **Schema 7.** The entries `mail.settings.put`, `mail.settings.delete`,
   `iam.reset.issue`, `iam.reset.redeem` and a user with an email are of entry schema 7;
   the state gains the buckets `mail` and `passwordresets`. While a member of an older
   release remains, they are refused with 503 (`propose` checks the cluster's level), so
   a rolling upgrade never writes what an older node cannot apply. A golden file holds
   the encoding.

## Consequences

- Whoever controls a user's mailbox can take over their console password. That is the
  point of the feature, and the reason it is off until an administrator sets up email,
  available only to users with an address, and audited. API keys are not touched by a
  reset; revoking them is `POST /users/{name}/revoke` (Goal Y).
- Three operations are public, beside sign-in: `GET /password-reset` (says only whether
  email is set up), `POST /password-reset` and `POST /password-reset/confirm`. They are
  the stricter reading's exception and are listed in `TestWhatIsPublic`.
- The limits are per node: a client spreading requests over N nodes gets N times them.
  They count the address the node sees: behind a load balancer or proxy that is the
  balancer's, so one client asking five times in 15 minutes holds reset back for all
  behind it on that node. A deployment behind one should let the console's network
  reach the nodes directly, or accept it. An IPv6 client is counted by its /64.
  The per-user cap bounds the mail any one user receives at three an hour a node.
- Messages are plain text, 7-bit, with no HTML and no tracking; the console and the
  message say the link works once for 30 minutes.
