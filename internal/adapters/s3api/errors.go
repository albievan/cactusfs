package s3api

import (
	"errors"
	"net/http"

	"github.com/albievan/cactusfs/internal/domain"
)

// apiError is an S3 error response: an HTTP status, an error code from the S3
// API reference and a message that is safe to show to a client.
type apiError struct {
	status  int
	code    string
	message string
}

func errInternal() apiError {
	return apiError{http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again."}
}

// errCustomerKeyInTheClear refuses a customer key that did not arrive over TLS.
func errCustomerKeyInTheClear() apiError {
	return apiError{http.StatusBadRequest, "InvalidRequest", "Requests specifying Server Side Encryption with Customer provided keys must be made over a secure connection."}
}

// errEncryptionAlgorithm refuses a customer algorithm other than AES256.
func errEncryptionAlgorithm() apiError {
	return apiError{http.StatusBadRequest, "InvalidEncryptionAlgorithmError", "The encryption request that you specified is not valid. The valid value is AES256."}
}

func errNotImplemented() apiError {
	return apiError{http.StatusNotImplemented, "NotImplemented", "A header or query you provided implies functionality that is not implemented."}
}

func errMethodNotAllowed() apiError {
	return apiError{http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource."}
}

// mapping pairs an error with its response. The first entry whose error
// matches wins, so more specific errors come first.
type mapping struct {
	err error
	api apiError
}

func errorMappings() []mapping {
	return []mapping{
		// Authentication.
		{errAuthMissing, apiError{http.StatusForbidden, "AccessDenied", "Access Denied."}},
		{errAuthUnsupported, apiError{http.StatusBadRequest, "InvalidRequest", "Only AWS Signature Version 4 with the Authorization header is supported."}},
		{errAuthMissingContent, apiError{http.StatusBadRequest, "InvalidRequest", "Missing required header for this request: x-amz-content-sha256."}},
		{errAuthExpired, apiError{http.StatusForbidden, "AccessDenied", "Request has expired."}},
		{errAuthQuery, apiError{http.StatusBadRequest, "AuthorizationQueryParametersError", "The query-string authentication parameters that you provided are not valid."}},
		{errAuthMalformed, apiError{http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header that you provided is not valid."}},
		{errAuthSkew, apiError{http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large."}},
		{errAuthSignature, apiError{http.StatusForbidden, "SignatureDoesNotMatch", "The request signature that the server calculated does not match the signature that you provided."}},
		{domain.ErrCredentialNotFound, apiError{http.StatusForbidden, "InvalidAccessKeyId", "The access key ID that you provided does not exist in our records."}},
		{domain.ErrAccessDenied, apiError{http.StatusForbidden, "AccessDenied", "Access Denied."}},
		// A console session is no credential of this API, so no request
		// here is ever made by a locked one (ADR-0027). Should a use case
		// say so all the same, it is a refusal like any other.
		{domain.ErrSessionLocked, apiError{http.StatusForbidden, "AccessDenied", "Access Denied."}},

		// Payload.
		{errUnsupportedPayload, errNotImplemented()},
		{errUnsignedBody, apiError{http.StatusBadRequest, "InvalidRequest", "The body of this request must be covered by its signature: send x-amz-content-sha256, Content-MD5 or x-amz-checksum-sha256."}},
		{errUnsupportedChecksum, apiError{http.StatusBadRequest, "InvalidRequest", "The checksum algorithm you specified is not supported."}},
		{errChunkFraming, apiError{http.StatusBadRequest, "IncompleteBody", "The request body is not valid aws-chunked content."}},
		{errSHA256Mismatch, apiError{http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed."}},
		{errInvalidDigest, apiError{http.StatusBadRequest, "InvalidDigest", "The Content-MD5 or checksum value that you specified is not valid."}},
		{domain.ErrBadDigest, apiError{http.StatusBadRequest, "BadDigest", "The Content-MD5 or checksum value that you specified did not match what the server received."}},
		// Never made for this API; answered as what it is (PLAN BK.1).
		{domain.ErrBodyNotWhole, apiError{http.StatusBadRequest, "IncompleteBody", "The body is not the size of the file."}},
		{domain.ErrIncompleteBody, apiError{http.StatusBadRequest, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header."}},
		{domain.ErrEntityTooLarge, apiError{http.StatusBadRequest, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed object size."}},

		// Buckets and objects.
		// A quota is a limit, not a denial, and is told by its code - the
		// one Ceph's gateway uses, AWS S3 having no bucket quota. It is a
		// 403 so that an SDK tells its caller at once and does not try
		// again, as it would after a 507 (ADR-0024).
		{domain.ErrQuotaExceeded, apiError{http.StatusForbidden, "QuotaExceeded", "The bucket quota has been reached."}},
		{domain.ErrObjectLocked, apiError{http.StatusForbidden, "AccessDenied", "Access Denied because object protected by object lock."}},
		{domain.ErrLockNotConfigured, apiError{http.StatusBadRequest, "InvalidRequest", "Bucket is missing Object Lock Configuration."}},
		// Before the argument error it is one of: S3 answers a replication
		// configuration of a bucket that keeps no versions so (ADR-0026).
		{domain.ErrVersioningRequired, apiError{http.StatusBadRequest, "InvalidRequest", "Versioning must be 'Enabled' on the bucket to apply a replication configuration."}},
		{domain.ErrCustomerKeyRequired, apiError{http.StatusBadRequest, "InvalidRequest", "The object was stored using a form of Server Side Encryption. The correct parameters must be provided to retrieve the object."}},
		{domain.ErrCustomerKeyUnexpected, apiError{http.StatusBadRequest, "InvalidRequest", "The encryption parameters are not applicable to this object."}},
		{domain.ErrCustomerKeyMismatch, apiError{http.StatusForbidden, "AccessDenied", "Access Denied."}},
		{domain.ErrPreconditionFailed, apiError{http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the preconditions that you specified did not hold."}},
		{domain.ErrUploadNotFound, apiError{http.StatusNotFound, "NoSuchUpload", "The specified multipart upload does not exist. The upload ID might be invalid, or the multipart upload might have been aborted or completed."}},
		{domain.ErrPartNotFound, apiError{http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found. The part might not have been uploaded, or the specified entity tag or checksum might not have matched the part's."}},
		{domain.ErrPartOrder, apiError{http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order. The parts list must be specified in order by part number."}},
		{domain.ErrPartTooSmall, apiError{http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size. Each part must be at least 5 MB in size, except the last part."}},
		{domain.ErrVersionNotFound, apiError{http.StatusNotFound, "NoSuchVersion", "The version ID specified in the request does not match an existing version."}},
		{domain.ErrMethodNotAllowed, apiError{http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource."}},
		{domain.ErrInvalidBucketState, apiError{http.StatusConflict, "InvalidBucketState", "The request is not valid for the current state of the bucket."}},
		{domain.ErrInvalidBucketName, apiError{http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid."}},
		{domain.ErrBucketNotFound, apiError{http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist."}},
		{domain.ErrBucketAlreadyExists, apiError{http.StatusConflict, "BucketAlreadyOwnedByYou", "Your previous request to create the named bucket succeeded and you already own it."}},
		{domain.ErrBucketNotEmpty, apiError{http.StatusConflict, "BucketNotEmpty", "The bucket that you tried to delete is not empty."}},
		// Before the key error it is one of.
		{domain.ErrObjectKeyTooLong, apiError{http.StatusBadRequest, "KeyTooLongError", "Your key is too long."}},
		{domain.ErrInvalidObjectKey, apiError{http.StatusBadRequest, "InvalidArgument", "The object key is not valid."}},
		{domain.ErrObjectNotFound, apiError{http.StatusNotFound, "NoSuchKey", "The specified key does not exist."}},
		{domain.ErrInvalidRange, apiError{http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable."}},
		// Before the argument error it is one of.
		{domain.ErrInvalidTag, apiError{http.StatusBadRequest, "InvalidTag", "The tag provided was not a valid tag. This error can occur if the tag did not pass input validation."}},
		{domain.ErrInvalidArgument, apiError{http.StatusBadRequest, "InvalidArgument", "Invalid argument."}},
		{domain.ErrConflict, apiError{http.StatusConflict, "OperationAborted", "A conflicting operation is currently in progress against this resource. Please try again."}},

		// A write whose outcome is not known may have been committed: it
		// must not look safe to repeat, so it is an InternalError - also
		// when the chain says, besides, that something was unavailable.
		{domain.ErrOutcomeUnknown, errInternal()},

		// Availability.
		// The request throttle (ADR-0059), before ErrShuttingDown: a
		// request that waited while the node stops is told to slow down
		// too, and a retry on another node is safe - it never started.
		{domain.ErrThrottled, apiError{http.StatusServiceUnavailable, "SlowDown", "Please reduce your request rate."}},
		{domain.ErrInsufficientDrives, apiError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service is unable to handle request."}},
		{domain.ErrNotLeader, apiError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service is unable to handle request."}},
		{domain.ErrShuttingDown, apiError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service is unable to handle request."}},
		// A node or the metadata leader cannot be reached: nothing is wrong
		// with the data, and the request can be repeated.
		{domain.ErrUnavailable, apiError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service is unable to handle request."}},
		{domain.ErrDriveOffline, apiError{http.StatusServiceUnavailable, "ServiceUnavailable", "Service is unable to handle request."}},
	}
}

// toAPIError maps an error to its S3 response. Anything without a mapping —
// integrity failures, unavailable keys, storage errors — is an InternalError:
// the client is told nothing about the inside of the system, and the caller
// logs the cause.
func toAPIError(err error) apiError {
	var api apiError
	if errors.As(err, &api) {
		return api
	}
	for _, m := range errorMappings() {
		if errors.Is(err, m.err) {
			return m.api
		}
	}
	return errInternal()
}

// Error implements error, so that handlers can return a ready-made response.
func (e apiError) Error() string {
	return e.code + ": " + e.message
}
