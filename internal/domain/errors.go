// Package domain is the root of the CactusFS domain model. It holds the typed
// sentinel errors shared by every aggregate. Inbound adapters, and only they,
// map these errors to S3 XML error codes or problem+json responses.
//
// Nothing under internal/domain imports anything outside the standard library.
package domain

import (
	"errors"
	"fmt"
)

// Lifecycle errors.
var (
	// ErrShuttingDown reports that the node has begun a graceful shutdown and
	// no longer accepts new work.
	ErrShuttingDown = errors.New("node is shutting down")
	// ErrNotLeader reports that this node cannot commit metadata changes
	// because it is not the Raft leader.
	ErrNotLeader = errors.New("node is not the metadata leader")
	// ErrOutcomeUnknown reports that a metadata change may or may not have
	// been committed: it reached the Raft log but its result was not
	// observed, so it can still take effect, for example after a restart.
	// Nothing that the change refers to may be cleaned up on this error.
	ErrOutcomeUnknown = errors.New("outcome of the metadata change is unknown")
	// ErrNoTopology reports that the deployment's drives have not been
	// assigned to erasure sets yet.
	ErrNoTopology = errors.New("deployment has no drive topology")
	// ErrConflict reports that a change was based on a state that has since
	// changed.
	ErrConflict = errors.New("state has changed")
	// ErrNotBootstrapped reports that the deployment has no root credentials
	// yet.
	ErrNotBootstrapped = errors.New("deployment is not bootstrapped")
	// ErrAlreadyBootstrapped reports an attempt to bootstrap a deployment a
	// second time.
	ErrAlreadyBootstrapped = errors.New("deployment is already bootstrapped")
)

// Request errors.
var (
	// ErrInvalidArgument reports a request parameter that is malformed or out
	// of range.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrInvalidTag reports tags that cannot be kept: too many, too long,
	// given twice, or of characters a tag may not have. It is an
	// ErrInvalidArgument.
	ErrInvalidTag = fmt.Errorf("%w: invalid tag", ErrInvalidArgument)
	// ErrTagRule reports tags that a rule of the bucket does not allow: a
	// required tag is missing, or a tag is not one the bucket takes. It is
	// an ErrInvalidTag.
	ErrTagRule = fmt.Errorf("%w: against the bucket's tag rules", ErrInvalidTag)
	// ErrInvalidPolicy reports a policy document that cannot be kept where
	// it was sent: malformed, too large, or - for the policy of a
	// sub-bucket - not confined to the sub-bucket (ADR-0017). It is an
	// ErrInvalidArgument, and crosses a node boundary as one.
	ErrInvalidPolicy = fmt.Errorf("%w: invalid policy", ErrInvalidArgument)
	// ErrVersioningRequired reports a change that only a bucket which keeps
	// versions can take - a replication configuration (ADR-0026) - asked of
	// one that does not. It is an ErrInvalidArgument, and crosses a node
	// boundary as one; the S3 API tells it apart, as AWS does, with
	// InvalidRequest.
	ErrVersioningRequired = fmt.Errorf("%w: the bucket must keep versions", ErrInvalidArgument)
	// ErrAccessDenied reports that the authorizer refused the request.
	ErrAccessDenied = errors.New("access denied")
	// ErrCredentialNotFound reports an access key ID that does not exist or
	// is no longer valid - or a console session that has ended, where the
	// caller is to be told that and not that a password was wrong.
	ErrCredentialNotFound = errors.New("credential not found")
	// ErrBadDigest reports that the payload did not match a digest the client
	// declared for it.
	ErrBadDigest = errors.New("payload does not match the declared digest")
	// ErrIncompleteBody reports that the payload ended before the declared
	// length.
	ErrIncompleteBody = errors.New("payload is shorter than declared")
	// ErrBodyNotWhole reports a payload whose declared length is not the
	// size of the file the client said it meant to send - shorter, as from a
	// browser that sent the request without the file's bytes and a
	// Content-Length true to what it did send, or longer. Either way the file
	// did not arrive as itself, and nothing of it is stored. It is told apart
	// from ErrIncompleteBody, whose payload ended before its own declared
	// length, but answered alike; it is made and answered on the node that
	// received the request.
	ErrBodyNotWhole = errors.New("the body is not the size of the file")
	// ErrEntityTooLarge reports a payload larger than the maximum object size.
	ErrEntityTooLarge = errors.New("payload exceeds the maximum object size")
)

// Bucket errors.
var (
	// ErrInvalidBucketName reports a bucket name that breaks the naming rules.
	ErrInvalidBucketName = errors.New("invalid bucket name")
	// ErrBucketNotFound reports that the bucket does not exist.
	ErrBucketNotFound = errors.New("bucket not found")
	// ErrBucketAlreadyExists reports that a bucket of that name already
	// exists.
	ErrBucketAlreadyExists = errors.New("bucket already exists")
	// ErrInvalidBucketState means that the state of the bucket does not
	// allow the request.
	ErrInvalidBucketState = errors.New("the state of the bucket does not allow this")
	// ErrBucketNotEmpty reports an attempt to delete a bucket that still
	// holds objects.
	ErrBucketNotEmpty = errors.New("bucket is not empty")
	// ErrSubBucketNotFound reports that the bucket has no sub-bucket of
	// that name.
	ErrSubBucketNotFound = errors.New("sub-bucket not found")
	// ErrTooManySubBuckets reports an attempt to give a bucket more
	// sub-buckets than a bucket can have.
	ErrTooManySubBuckets = errors.New("the bucket has as many sub-buckets as a bucket can have")
	// ErrInvalidResetToken reports a token to reset a password that is not
	// there, was used, has expired or whose user cannot have it (PLAN
	// Goal W): one answer for all, so that none is told apart.
	ErrInvalidResetToken = errors.New("the link to reset the password is not valid: ask for another")
	// ErrSubBucketExists reports a creation of a sub-bucket that is there
	// already, asked not to replace it (PLAN Goal U).
	ErrSubBucketExists = errors.New("the bucket has a sub-bucket of that name already")
	// ErrSubBucketNotEmpty reports an attempt to delete a sub-bucket that
	// still holds an object, a version of one, a delete marker or an
	// upload in progress.
	ErrSubBucketNotEmpty = errors.New("sub-bucket is not empty")
	// ErrSubBucketTooDeep reports a sub-bucket whose path has more levels
	// than the deployment allows (ADR-0039). It is an argument the caller
	// can change, told apart from the others.
	ErrSubBucketTooDeep = errors.New("the sub-bucket would be deeper than the deployment allows")
	// ErrNoSuchParentSubBucket reports a creation of a nested sub-bucket
	// whose parent is not registered (ADR-0039): a sub-bucket is made in
	// one that is there.
	ErrNoSuchParentSubBucket = errors.New("the parent of the sub-bucket is not registered")
	// ErrQuotaExceeded reports a write that would take a bucket past its
	// quota (ADR-0024). Nothing was stored. It is a limit and no denial:
	// whoever may write the bucket is told so.
	ErrQuotaExceeded = errors.New("the bucket quota has been reached")
)

// Object errors.
var (
	// ErrInvalidObjectKey reports an object key that breaks the key rules.
	ErrInvalidObjectKey = errors.New("invalid object key")
	// ErrObjectKeyTooLong reports an object key longer than a key may be.
	// It is an ErrInvalidObjectKey, which S3 tells apart from the others.
	ErrObjectKeyTooLong = fmt.Errorf("%w: too long", ErrInvalidObjectKey)
	// ErrObjectNotFound reports that the object does not exist.
	ErrObjectNotFound = errors.New("object not found")
	// ErrVersionNotFound means that an object has no version with the ID
	// that was named.
	ErrVersionNotFound = errors.New("version not found")
	// ErrObjectLocked means that a version is kept by Object Lock and may
	// not be removed, or its retention changed, as was asked.
	ErrObjectLocked = errors.New("the object version is locked")
	// ErrLockNotConfigured means that a bucket was not created with Object
	// Lock, or that a version has no retention to report.
	ErrLockNotConfigured = errors.New("object lock is not configured")
	// ErrUploadNotFound means that there is no multipart upload with the
	// ID that was named: it never was, or it was completed or aborted.
	ErrUploadNotFound = errors.New("no such multipart upload")
	// ErrPartNotFound means that a completion lists a part that was not
	// uploaded, or with another entity tag than the stored part has.
	ErrPartNotFound = errors.New("part not found, or its entity tag does not match")
	// ErrPartOrder means that a completion does not list its parts in
	// ascending order of number.
	ErrPartOrder = errors.New("parts are not listed in ascending order")
	// ErrPartTooSmall means that a part other than the last is smaller
	// than the minimum.
	ErrPartTooSmall = errors.New("part is smaller than the minimum")
	// ErrCustomerKeyRequired means that an object encrypted with a key the
	// client holds (SSE-C) was asked for without that key.
	ErrCustomerKeyRequired = errors.New("the object is encrypted with a customer key, which the request must provide")
	// ErrCustomerKeyMismatch means that the customer key of the request is
	// not the one the object was encrypted with.
	ErrCustomerKeyMismatch = errors.New("the customer key is not the one the object was encrypted with")
	// ErrCustomerKeyUnexpected means that a customer key came with a
	// request for an object that is not encrypted with one.
	ErrCustomerKeyUnexpected = errors.New("the object is not encrypted with a customer key")
	// ErrPreconditionFailed means that a version is not what a condition
	// of the request says it must be.
	ErrPreconditionFailed = errors.New("a precondition of the request does not hold")
	// ErrNotModified means that the caller already has the version it
	// asked for, by the conditions it sent. It is an answer, not a fault.
	ErrNotModified = errors.New("not modified")
	// ErrMethodNotAllowed means that what was asked cannot be done with
	// what was named: reading a delete marker.
	ErrMethodNotAllowed = errors.New("method not allowed")
	// ErrInvalidRange reports a byte range that cannot be satisfied.
	ErrInvalidRange = errors.New("requested range is not satisfiable")
	// ErrInvalidID reports a malformed identifier.
	ErrInvalidID = errors.New("invalid identifier")
)

// Errors of the preview of objects (ADR-0028). Neither is a denial: whoever
// is told one may preview, and may download what they cannot preview.
var (
	// ErrNotPreviewable means that an object is not of a kind the console
	// shows: its stored type is none of the kinds a preview has, or its
	// bytes do not carry the signature of the kind its type names, or its
	// size cannot be told from its first bytes.
	ErrNotPreviewable = errors.New("the object cannot be previewed")
	// ErrPreviewTooLarge means that an object is larger than a preview may
	// be, or that it is an image of more pixels than one may have.
	ErrPreviewTooLarge = errors.New("the object is too large to preview")
)

// Errors of checking for releases and of upgrading from the console
// (ADR-0029). None of them is a denial: whoever is told one was allowed to
// ask.
var (
	// ErrUpdatesOff means that the deployment does not look for releases:
	// no update source is configured, which is how it is by default.
	ErrUpdatesOff = errors.New("checking for updates is off")
	// ErrUpgradeNotAllowed means that the version asked for may not be
	// installed from the running one: only a newer patch of the running
	// minor version, or the newest patch of the next, may be.
	ErrUpgradeNotAllowed = errors.New("the upgrade to this version is not allowed")
	// ErrUpgradeUnavailable means that this deployment cannot be upgraded
	// from the console: upgrade-mode is off, or what the mode needs is not
	// there. The console shows what to do instead.
	ErrUpgradeUnavailable = errors.New("upgrading from the console is not available")
	// ErrUpgradeRunning means that an upgrade is already under way.
	ErrUpgradeRunning = errors.New("an upgrade is already running")
	// ErrReleaseNotVerified means that an artifact of a release, or the
	// signed list that names it, did not verify: its signature is not the
	// release workflow's for that version, or the bytes are not the ones
	// the list names. Nothing of it is installed.
	ErrReleaseNotVerified = errors.New("the release did not verify")
)

// Data-safety errors.
var (
	// ErrIntegrity reports stored bytes that failed checksum or
	// authentication. Such bytes are never returned to a client.
	ErrIntegrity = errors.New("stored data failed integrity verification")
	// ErrInsufficientDrives reports that too few drives are usable to make
	// a write durable on a write quorum.
	ErrInsufficientDrives = errors.New("not enough drives for a write quorum")
	// ErrShardNotFound reports that a shard is missing from a drive.
	ErrShardNotFound = errors.New("shard not found")
	// ErrKeyUnavailable reports that the KMS cannot unwrap a data key, for
	// example because the wrong master key is configured.
	ErrKeyUnavailable = errors.New("encryption key is unavailable")
	// ErrUnsupportedFormat reports on-disk data or a metadata entry written
	// in a format version this binary does not understand.
	ErrUnsupportedFormat = errors.New("unsupported format version")
)

// Errors of identity and access management.
var (
	// ErrEntityNotFound means that a user, group, role, policy, API key or
	// session does not exist.
	ErrEntityNotFound = errors.New("no such entity")
	// ErrEntityExists means that the name is taken.
	ErrEntityExists = errors.New("entity already exists")
	// ErrEntityInUse means that something still refers to what was to be
	// removed: a role a user holds, a policy a role contains.
	ErrEntityInUse = errors.New("entity is in use")
	// ErrSessionLocked means that a console session has reached its timeout
	// and is kept only because its user is uploading objects (ADR-0027):
	// it may store objects, and nothing else, until the user's password
	// unlocks it. It is no ErrAccessDenied: nothing a policy says is behind
	// it, and whoever is told it must not take it for "not allowed" - or
	// for "not there", or for an empty list.
	ErrSessionLocked = errors.New("the session is locked")
)

// Errors of sending a file by email (PLAN Goal AT, ADR-0051). Each is
// decided in the apply of a replicated entry, so each crosses a node
// boundary.
var (
	// ErrShareGone means that a file sent by email can no longer be
	// downloaded: it was downloaded once already, or its link expired, was
	// voided by wrong passwords or was revoked, or its package was never
	// made. Nothing the recipient sends brings it back.
	ErrShareGone = errors.New("the shared file is no longer available")
	// ErrShareClaimed means that a download of a file sent by email is in
	// progress under another ticket, or that the ticket given does not
	// hold the download (any more). The link stays usable: a download that
	// ends without the last byte lets it be claimed again once its lease
	// lapses.
	ErrShareClaimed = errors.New("a download of the shared file is in progress")
	// ErrCodeSpent means that a security code a sender was mailed cannot be
	// used: it was used already, expired, was voided by wrong attempts, or
	// was issued for another object version.
	ErrCodeSpent = errors.New("the security code is used, expired or void")
)

// Errors of the management API's request handling.
var (
	// ErrIdempotencyKeyReused means that an idempotency key came with a
	// request other than the one it was first used for.
	ErrIdempotencyKeyReused = errors.New("idempotency key was used for a different request")
	// ErrRequestInProgress means that the request an idempotency key
	// belongs to is still being carried out.
	ErrRequestInProgress = errors.New("the request with this idempotency key is still in progress")
	// ErrTooManyAttempts means that the caller must wait before trying
	// again.
	ErrTooManyAttempts = errors.New("too many attempts")
	// ErrCSRFTokenRefused means that a request of a console session that
	// changes something came without the CSRF token of that session, or
	// with another one. It is an ErrAccessDenied: the request is refused.
	// It is told apart from other denials because it is no word on the
	// session - which is there, and may be another than the browser tab
	// thinks - but on the token the tab holds, which it can ask for anew.
	ErrCSRFTokenRefused = fmt.Errorf("%w: the CSRF token is missing or wrong", ErrAccessDenied)
	// ErrOwnedNotStopped means that a change of a user was made - their
	// sessions ended by a new password, a user disabled, a revocation - but
	// what the user owns that outlives their sessions, the name
	// transformations they set (ADR-0044), could not be stopped. It wraps
	// the cause beside it. The change is not to be taken for failed: asking
	// again stops what is left.
	ErrOwnedNotStopped = errors.New("the change is made, but what the user owns is not stopped")
	// ErrTooManyRequests means that the node is already doing as much of
	// this kind of work as it does at one time - for this caller, or for
	// everybody. Nothing is wrong with the request; it can be repeated in
	// a moment.
	ErrTooManyRequests = errors.New("too many requests at once")
	// ErrThrottled means that a request was refused by the request
	// throttle an administrator set (ADR-0059): a limit of its user, its
	// access key, its address, its bucket or a sub-bucket, or the node's
	// queue, would not let it through now. Nothing was done; it can be
	// repeated after the wait the refusal names. S3 answers it 503
	// SlowDown, the admin API 429 Throttled. It is made and answered on the
	// node that admitted the request.
	ErrThrottled = errors.New("throttled: the request rate is above a limit")
	// ErrTooManyBuckets means that the deployment has more buckets than a
	// request that must decide each of them gets through in the time it
	// has. It comes together with ErrUnavailable, and differs from it:
	// repeating the request helps only as far as the node remembers work
	// it has done for the request before; past that, it is a limit.
	ErrTooManyBuckets = errors.New("too many buckets to decide in time")
)

// Errors that describe the state of the cluster.
var (
	// ErrUnavailable means that something the request needs cannot be
	// reached right now: a node is down, the metadata group has no leader.
	// Nothing is wrong with the data; the request can be repeated.
	ErrUnavailable = errors.New("temporarily unavailable")
	// ErrDriveOffline means that a drive could not be reached. It says
	// nothing about what is stored on it.
	ErrDriveOffline = errors.New("drive is offline")
	// ErrNotSupported means that a node was asked something its release
	// cannot answer: during a rolling upgrade the nodes are not all of one
	// release, and a newer one may ask what an older one has never heard
	// of. It is the judgement of the node that asked, made from how the
	// call was refused; no node reports it of itself, so it has no wire
	// code.
	ErrNotSupported = errors.New("not supported by the release of the node that was asked")
)

// wireCodes names the sentinels that cross a node boundary. The names are
// part of the node RPC contract: never change one, only add.
func wireCodes() []struct {
	code string
	err  error
} {
	return []struct {
		code string
		err  error
	}{
		{"shutting_down", ErrShuttingDown},
		{"not_leader", ErrNotLeader},
		{"outcome_unknown", ErrOutcomeUnknown},
		{"no_topology", ErrNoTopology},
		{"conflict", ErrConflict},
		{"not_bootstrapped", ErrNotBootstrapped},
		{"already_bootstrapped", ErrAlreadyBootstrapped},
		{"invalid_argument", ErrInvalidArgument},
		{"access_denied", ErrAccessDenied},
		{"invalid_bucket_name", ErrInvalidBucketName},
		{"bucket_not_found", ErrBucketNotFound},
		{"bucket_already_exists", ErrBucketAlreadyExists},
		{"bucket_not_empty", ErrBucketNotEmpty},
		{"invalid_object_key", ErrInvalidObjectKey},
		{"object_not_found", ErrObjectNotFound},
		{"invalid_id", ErrInvalidID},
		{"integrity", ErrIntegrity},
		{"insufficient_drives", ErrInsufficientDrives},
		{"shard_not_found", ErrShardNotFound},
		{"unsupported_format", ErrUnsupportedFormat},
		{"unavailable", ErrUnavailable},
		{"drive_offline", ErrDriveOffline},
		{"entity_not_found", ErrEntityNotFound},
		{"entity_exists", ErrEntityExists},
		{"entity_in_use", ErrEntityInUse},
		{"credential_not_found", ErrCredentialNotFound},
		{"version_not_found", ErrVersionNotFound},
		{"method_not_allowed", ErrMethodNotAllowed},
		{"invalid_bucket_state", ErrInvalidBucketState},
		{"object_locked", ErrObjectLocked},
		{"entity_too_large", ErrEntityTooLarge},
		{"customer_key_required", ErrCustomerKeyRequired},
		{"customer_key_mismatch", ErrCustomerKeyMismatch},
		{"customer_key_unexpected", ErrCustomerKeyUnexpected},
		{"precondition_failed", ErrPreconditionFailed},
		{"not_modified", ErrNotModified},
		{"upload_not_found", ErrUploadNotFound},
		{"part_not_found", ErrPartNotFound},
		{"part_order", ErrPartOrder},
		{"part_too_small", ErrPartTooSmall},
		{"lock_not_configured", ErrLockNotConfigured},
		{"sub_bucket_not_found", ErrSubBucketNotFound},
		{"too_many_sub_buckets", ErrTooManySubBuckets},
		{"sub_bucket_exists", ErrSubBucketExists},
		{"invalid_reset_token", ErrInvalidResetToken},
		{"sub_bucket_not_empty", ErrSubBucketNotEmpty},
		{"too_many_requests", ErrTooManyRequests},
		{"too_many_buckets", ErrTooManyBuckets},
		{"quota_exceeded", ErrQuotaExceeded},
		{"not_previewable", ErrNotPreviewable},
		{"preview_too_large", ErrPreviewTooLarge},
		{"updates_off", ErrUpdatesOff},
		{"upgrade_not_allowed", ErrUpgradeNotAllowed},
		{"upgrade_unavailable", ErrUpgradeUnavailable},
		{"upgrade_running", ErrUpgradeRunning},
		{"release_not_verified", ErrReleaseNotVerified},
		{"sub_bucket_too_deep", ErrSubBucketTooDeep},
		{"no_such_parent_sub_bucket", ErrNoSuchParentSubBucket},
		{"share_gone", ErrShareGone},
		{"share_claimed", ErrShareClaimed},
		{"code_spent", ErrCodeSpent},
		// A limit of sending by email (ADR-0051) is judged in the apply of
		// an entry of schema 16 and crosses to the node that proposed it.
		{"too_many_attempts", ErrTooManyAttempts},
	}
}

// Sentinels returns every sentinel that has a wire name, in the order of
// their names' first release. It is for the tests of the inbound adapters:
// each of the two holds its mapping against this list, so that a sentinel
// that is added is given an answer in both APIs by decision and not by
// default.
func Sentinels() []error {
	entries := wireCodes()
	sentinels := make([]error, len(entries))
	for i, entry := range entries {
		sentinels[i] = entry.err
	}
	return sentinels
}

// LocalSentinels returns every sentinel that has no wire name: one that is
// made and answered on the node that met it, and that no node reports to
// another. With Sentinels it is every sentinel there is - a test of this
// package holds the two lists against the declarations - so that the tests
// of the inbound adapters can ask what a caller is told of each, whichever
// kind it is.
func LocalSentinels() []error {
	return []error{
		ErrBadDigest,
		ErrIncompleteBody,
		ErrBodyNotWhole,
		ErrInvalidRange,
		ErrKeyUnavailable,
		ErrInvalidTag,
		ErrTagRule,
		ErrObjectKeyTooLong,
		ErrInvalidPolicy,
		ErrVersioningRequired,
		ErrIdempotencyKeyReused,
		ErrRequestInProgress,
		ErrNotSupported,
		ErrSessionLocked,
		ErrCSRFTokenRefused,
		ErrOwnedNotStopped,
		ErrThrottled,
	}
}

// Codes returns the wire names of the sentinels err wraps, for sending an
// error to another node. An error that wraps none has no codes.
func Codes(err error) []string {
	var codes []string
	for _, entry := range wireCodes() {
		if errors.Is(err, entry.err) {
			codes = append(codes, entry.code)
		}
	}
	return codes
}

// remoteError is an error that was received from another node.
type remoteError struct {
	sentinels []error
	message   string
}

func (e *remoteError) Error() string   { return e.message }
func (e *remoteError) Unwrap() []error { return e.sentinels }

// FromCodes rebuilds an error received from another node: it reads as
// message and wraps the sentinels the codes name. Codes this binary does not
// know are ignored, so the error is then an unclassified failure.
func FromCodes(codes []string, message string) error {
	e := &remoteError{message: message}
	for _, code := range codes {
		for _, entry := range wireCodes() {
			if entry.code == code {
				e.sentinels = append(e.sentinels, entry.err)
			}
		}
	}
	return e
}
