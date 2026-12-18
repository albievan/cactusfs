package iam

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
)

// A sub-bucket policy is the policy of a sub-bucket: a named prefix of a
// bucket (ADR-0017), at any level of nesting (ADR-0039). It is written in the language of bucket
// policies and confined to the sub-bucket's keys, so that it can grant what
// the bucket's policy is silent about there and nothing more.

// subBucketObjectActions are the actions on objects a sub-bucket policy may
// name: each is asked on a key, and counts only for a key of the sub-bucket.
func subBucketObjectActions() []Action {
	return []Action{
		ActionGetObject, ActionPutObject, ActionDeleteObject,
		ActionGetObjectVersion, ActionDeleteObjectVersion,
		ActionGetObjectRetention, ActionPutObjectRetention,
		ActionGetObjectLegalHold, ActionPutObjectLegalHold,
		ActionGetObjectTagging, ActionPutObjectTagging, ActionDeleteObjectTagging,
		ActionAbortMultipartUpload, ActionListMultipartUploadParts,
	}
}

// subBucketListActions are the listings a sub-bucket policy may allow. Each
// is asked on the bucket, and counts only for a listing whose prefix begins
// with the sub-bucket's name and a slash. A sub-bucket policy cannot deny
// one: a listing of the whole bucket would still show the keys.
func subBucketListActions() []Action {
	return []Action{ActionListBucket, ActionListBucketVersions, ActionListBucketMultipartUploads}
}

// subBucketAction reports whether the action is one a sub-bucket policy may
// name, matched without regard to case as actions are.
func subBucketAction(action string) (Action, bool) {
	for _, known := range append(subBucketObjectActions(), subBucketListActions()...) {
		if strings.EqualFold(action, string(known)) {
			return known, true
		}
	}
	return "", false
}

// SubBucketPolicy is the parsed, confined policy of one sub-bucket. It can be
// had only from ParseSubBucketPolicy; the zero value is the policy of no
// sub-bucket, and counts for no request.
type SubBucketPolicy struct {
	bucket string
	name   string
	policy BucketPolicy
}

// Bucket returns the name of the bucket the sub-bucket is in.
func (p SubBucketPolicy) Bucket() string { return p.bucket }

// Name returns the path of the sub-bucket.
func (p SubBucketPolicy) Name() string { return p.name }

// Policy returns the policy as a bucket policy: its statements and whom
// each is about.
func (p SubBucketPolicy) Policy() BucketPolicy { return p.policy }

// invalidSubBucketPolicy is the reason of a fault only the policy of a
// sub-bucket has.
func invalidSubBucketPolicy(format string, args ...any) error {
	return invalidPolicy("sub-bucket policy: %s", fmt.Sprintf(format, args...))
}

// ParseSubBucketPolicy parses and validates the policy of the sub-bucket sub
// of the bucket bucketName (ADR-0017). It is a bucket policy (see
// ParseBucketPolicy), and more confined than one:
//
//   - every resource is a key of the sub-bucket - it begins
//     "arn:aws:s3:::<bucket>/<sub>/", where sub is the sub-bucket's path
//     (ADR-0039), so that a policy of "a/b" names keys inside "a/b/" - or
//     the bucket itself, for listing;
//   - every action is named, without a wildcard, and is one on objects or a
//     listing (s3:ListBucket, s3:ListBucketVersions,
//     s3:ListBucketMultipartUploads): no action of the bucket, of
//     sub-buckets or of administration, and neither
//     s3:BypassGovernanceRetention nor a replication action, not even in a
//     Deny;
//   - no Allow is about "*": the policy of a sub-bucket allows users it
//     names, and never a caller who has not authenticated;
//   - no Deny names a listing: a listing of the whole bucket would still
//     show the keys, so the denial would promise what it cannot keep.
//
// A document larger than MaxPolicyBytes is refused as well. An error about
// the document wraps domain.ErrInvalidPolicy, which is a
// domain.ErrInvalidArgument; it is a *PolicyError, which reads as the first
// fault of the document and holds every fault found. A name that cannot be
// the bucket's wraps domain.ErrInvalidBucketName, and one that cannot be the
// sub-bucket's domain.ErrInvalidArgument without domain.ErrInvalidPolicy:
// they are errors about the names, not the document, and have no faults.
func ParseSubBucketPolicy(doc []byte, bucketName, sub string) (SubBucketPolicy, error) {
	if err := checkNames(bucketName, sub); err != nil {
		return SubBucketPolicy{}, fmt.Errorf("iam.ParseSubBucketPolicy: %w", err)
	}
	policy, faults := parseSubBucketPolicy(doc, bucketName, sub)
	if err := faults.err(domain.ErrInvalidPolicy, domain.ErrInvalidArgument); err != nil {
		return SubBucketPolicy{}, err
	}
	return policy, nil
}

// parseSubBucketPolicy parses the policy of a sub-bucket whose names are
// valid, collecting its faults, located when it is refused (parseLocated).
// A sub-bucket's policy is never read with the tolerance of a stored bucket
// policy (ParseStoredBucketPolicy): none was ever stored with a closing
// bracket after it.
func parseSubBucketPolicy(doc []byte, bucketName, sub string) (SubBucketPolicy, *faultList) {
	return parseLocated(false, func(faults *faultList) SubBucketPolicy { return parseSubBucketPolicyInto(faults, doc, bucketName, sub) })
}

// parseSubBucketPolicyInto parses the policy of a sub-bucket whose names are
// valid, recording its faults in the order ParseSubBucketPolicy has always
// met them, a closing bracket after the document last (strayClose).
func parseSubBucketPolicyInto(faults *faultList, doc []byte, bucketName, sub string) SubBucketPolicy {
	if len(doc) > MaxPolicyBytes {
		faults.add("", invalidSubBucketPolicy("larger than %d bytes", MaxPolicyBytes))
		return SubBucketPolicy{}
	}
	parsed := readBucketPolicy(faults, doc, bucketName)
	if faults.failed() {
		faults.strayClose(doc)
		return SubBucketPolicy{}
	}
	own := Resource{Bucket: bucketName}.String()
	keys := Resource{Bucket: bucketName, Key: sub + "/"}.String()
	for i, s := range parsed.Document.Statements {
		if s.Effect == Allow && slices.Contains(parsed.Principals[i], PrincipalAnyone) {
			faults.add(anyonePointer(faults, pointerOf(statementPointer(i), "Principal")), invalidSubBucketPolicy("statement %d: an Allow names the users it allows, never \"*\"", i))
		}
		for j, name := range s.Actions {
			action, known := subBucketAction(name)
			if !known {
				faults.add(faults.item(pointerOf(statementPointer(i), "Action"), j), invalidSubBucketPolicy("statement %d: %q is not an action on objects or a listing, named without a wildcard", i, name))
				continue
			}
			if s.Effect == Deny && slices.Contains(subBucketListActions(), action) {
				faults.add(faults.item(pointerOf(statementPointer(i), "Action"), j), invalidSubBucketPolicy("statement %d: a sub-bucket policy cannot deny %s", i, action))
			}
		}
		for j, resource := range s.Resources {
			if resource != own && !strings.HasPrefix(resource, keys) {
				faults.add(faults.item(pointerOf(statementPointer(i), "Resource"), j), invalidSubBucketPolicy("statement %d: resource %q is neither a key of the sub-bucket (%s*) nor the bucket", i, resource, keys))
			}
		}
	}
	faults.strayClose(doc)
	if faults.failed() {
		return SubBucketPolicy{}
	}
	return SubBucketPolicy{bucket: bucketName, name: sub, policy: parsed}
}

// anyonePointer returns the pointer of the "*" a Principal at pointer
// names: the Principal when it is "*", its AWS when that is "*", or the
// first "*" of its list.
func anyonePointer(faults *faultList, pointer string) string {
	aws := pointer + "/AWS"
	node := faults.tree.lookup(aws)
	if node == nil || node.kind != kindArray {
		return faults.clamp(aws)
	}
	for i, name := range node.elems {
		if name.kind == kindString && name.text == PrincipalAnyone {
			return aws + "/" + strconv.Itoa(i)
		}
	}
	return aws
}

// maxSubBucketPathBytes is bucket.MaxSubBucketPathBytes, which this package
// cannot import; a test holds the two alike. A path is bounded by its bytes
// (ADR-0047): with no limit of depth a sub-bucket may be deeper than 15
// levels, and its policy is confined like any other.
const maxSubBucketPathBytes = 959

// checkNames refuses names a bucket or a sub-bucket cannot have, as far as
// confining a policy needs: each is then a literal of the ARNs it begins -
// no wildcard, no empty segment - so that "arn:aws:s3:::<bucket>/<sub>/"
// begins the keys of that sub-bucket and of those nested in it, and of no
// other. The sub-bucket's rule is bucket.ValidateDeepSubBucketPath's, the
// widest there can be (ADR-0039, ADR-0047), which this package cannot import
// (the bucket package depends on it, through delivery); a test holds the
// two alike. The bucket's is looser than bucket.ValidateName, which the
// bucket was made by.
func checkNames(bucketName, sub string) error {
	valid := len(bucketName) >= 3 && len(bucketName) <= 63
	for i := 0; valid && i < len(bucketName); i++ {
		c := bucketName[i]
		valid = (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-'
	}
	if !valid {
		return fmt.Errorf("%w: %q", domain.ErrInvalidBucketName, bucketName)
	}
	segments := strings.Split(sub, "/")
	valid = len(sub) <= maxSubBucketPathBytes
	for _, segment := range segments {
		valid = valid && len(segment) >= 1 && len(segment) <= 63
		for i := 0; valid && i < len(segment); i++ {
			c := segment[i]
			letterOrDigit := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
			valid = letterOrDigit || (c == '-' && i > 0 && i < len(segment)-1)
		}
	}
	if !valid {
		return fmt.Errorf("%w: a sub-bucket is a path of at most %d bytes, segments joined by '/', each named with 1 to 63 lower-case letters, digits and hyphens", domain.ErrInvalidArgument, maxSubBucketPathBytes)
	}
	return nil
}

// covers reports whether the policy has a say in the request: it is about a
// key of the sub-bucket and an action on objects, or about a listing of the
// bucket whose prefix begins with the sub-bucket's name and a slash ("sub/",
// not "sub", not "sub-x/"). Nothing else - not the bucket's configuration,
// not another bucket, not a listing of the whole bucket - is the
// sub-bucket's to decide.
func (p SubBucketPolicy) covers(req Request) bool {
	r := req.Resource
	if p.bucket == "" || p.name == "" || r.Node != "" || r.Admin != "" || r.Bucket != p.bucket {
		return false
	}
	prefix := p.name + "/"
	if r.Key != "" {
		return strings.HasPrefix(r.Key, prefix) && slices.Contains(subBucketObjectActions(), req.Action)
	}
	return strings.HasPrefix(req.ListPrefix, prefix) && slices.Contains(subBucketListActions(), req.Action)
}

// judge says what the policy says about the request, and is silent about
// every request it does not cover: then it tells a collector nothing.
func (p SubBucketPolicy) judge(req Request, resource string, ctx Context, c *collector) verdict {
	if !p.covers(req) {
		return silent
	}
	return p.policy.judge(req.Principal, req.Action, resource, ctx, c, SourceSubBucket)
}
