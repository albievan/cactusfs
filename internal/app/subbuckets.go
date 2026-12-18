package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// SubBucketService holds the use cases of the sub-buckets of a bucket
// (ADR-0017): named prefixes, each with a policy of its own, which nest
// (ADR-0039) - a sub-bucket is named by its path, "a/b" inside "a".
// Every one passes the single authorizer first, with the actions of
// sub-buckets asked on the bucket, and every change carries its audit record
// into the Raft entry that makes it: a change is never made without its
// record.
type SubBucketService struct {
	store   ports.SubBucketStore
	authz   ports.Authorizer
	auditor *Auditor
	clock   ports.Clock
	logger  *slog.Logger
}

// NewSubBucketService returns a SubBucketService. The auditor builds the
// records of changes; without one every change is refused.
func NewSubBucketService(store ports.SubBucketStore, authz ports.Authorizer, auditor *Auditor, clock ports.Clock, logger *slog.Logger) *SubBucketService {
	return &SubBucketService{store: store, authz: authz, auditor: auditor, clock: clock, logger: logger}
}

// summaries returns the sub-buckets without their policies, never nil: a
// listing shows names and ages, and a policy only to whoever may read it
// (Get, with s3:GetSubBucketPolicy).
func summaries(subs []bucket.SubBucket) []bucket.SubBucket {
	out := make([]bucket.SubBucket, 0, len(subs))
	for _, sub := range subs {
		sub.Policy = nil
		out = append(out, sub)
	}
	return out
}

// withScope returns ctx with a request scope, unless it has one: every
// decision of one call is then made against one reading of the bucket's
// policy, and of each sub-bucket it is about, and not one reading a
// decision.
func withScope(ctx context.Context) context.Context {
	if _, ok := ctx.Value(requestScopeKey{}).(*requestScope); ok {
		return ctx
	}
	return WithRequestScope(ctx)
}

// record builds the audit record of a change that was allowed. The
// sub-bucket is named in the details, as the request was asked on the
// bucket.
func (s *SubBucketService) record(principal iam.Principal, action iam.Action, bucketName string, details map[string]string) (audit.Record, error) {
	if s.auditor == nil {
		return audit.Record{}, fmt.Errorf("%w: no audit trail to record the change in", domain.ErrUnavailable)
	}
	return s.auditor.Record(principal, action, iam.Resource{Bucket: bucketName}, audit.Succeeded, details), nil
}

// ListedSubBuckets is how many sub-buckets List answers: the first of the
// bucket, as many as a bucket could have before entry schema 11. A bucket
// may have any number now (ADR-0043); ListPage reaches them all.
const ListedSubBuckets = bucket.MaxSubBuckets

// SubBucketPage is one page of the sub-buckets of a bucket, in name order,
// without their policies.
type SubBucketPage struct {
	// SubBuckets are those of the page; never nil.
	SubBuckets []bucket.SubBucket
	// Next is what to give ListPage as startAfter for the page that
	// follows, and "" when none does. It is always the name of a
	// sub-bucket of this page: a continuation never names one the caller
	// was not shown.
	Next string
}

// List returns the first ListedSubBuckets sub-buckets of the first level of
// a bucket that the caller is shown, as ListPage does from the start; never
// a nested one (ADR-0039). ListPage reaches the others. It is what the
// deprecated listing of the admin API answers (ADR-0043).
func (s *SubBucketService) List(ctx context.Context, principal iam.Principal, bucketName string) ([]bucket.SubBucket, error) {
	page, err := s.listPage(ctx, principal, bucketName, "", "", "", ListedSubBuckets)
	if err != nil {
		return nil, fmt.Errorf("subbucket.List: %w", err)
	}
	return page.SubBuckets, nil
}

// ListPage returns a page of at most limit sub-buckets of one level of a
// bucket - 1 to ports.MaxSubBucketPage; 0 is the most - in name order,
// after the path startAfter and of last segments that begin with
// namePrefix, without their policies. The level is the first when parent is
// "", and otherwise the sub-buckets directly inside the sub-bucket whose
// path is parent (ADR-0039); a sub-bucket's Name is its whole path.
//
// A caller who holds s3:ListSubBuckets on the bucket, or may list the keys
// of the level - the bucket's, or for a parent those under its prefix - is
// given every one: a sub-bucket follows its bucket and a nested one its
// parent (ADR-0038, ADR-0039). Any other caller is given those whose keys
// they may list - each decided as a listing of the bucket with the
// sub-bucket's prefix is (ObjectService.List), from the bucket's policy and
// the policies of the chain of sub-buckets it is in - and a sub-bucket they
// may not list is left out, not refused: it is invisible, and no
// continuation names it (ADR-0017).
//
// A caller to whom nothing of the level is visible - who may neither list
// the sub-buckets, nor the keys of the level, nor the keys of any
// sub-bucket of it - is refused s3:ListSubBuckets, and the refusal is
// audited; such a caller is not told whether the bucket, or the parent, is
// there either. For the first level that is decided of the whole level, not
// of the page: a page with nothing to show for one who sees sub-buckets
// elsewhere on it is an empty page. A continuation is given only when a
// sub-bucket the caller is shown follows, or when the time of the call
// (MaxSearchTime) ran out after the page was found. When it runs out before
// anything is found, whoever may not list the level is refused, as whoever
// sees nothing is - fail-closed and audited - and whoever may is told
// domain.ErrUnavailable. The error wraps domain.ErrBucketNotFound, or
// domain.ErrSubBucketNotFound for a parent the bucket does not have, told
// only to whoever may list the level, or - for a limit out of range or a
// parent that cannot hold sub-buckets - domain.ErrInvalidArgument.
func (s *SubBucketService) ListPage(ctx context.Context, principal iam.Principal, bucketName, parent, startAfter, namePrefix string, limit int) (SubBucketPage, error) {
	switch {
	case limit == 0:
		limit = ports.MaxSubBucketPage
	case limit < 0 || limit > ports.MaxSubBucketPage:
		return SubBucketPage{}, fmt.Errorf("subbucket.ListPage: %w: a page holds 1 to %d sub-buckets", domain.ErrInvalidArgument, ports.MaxSubBucketPage)
	}
	if parent != "" {
		// A parent that cannot hold sub-buckets at any level says nothing
		// of the bucket: refused before anything is asked. Below metadata
		// level 14 the store holds it to 14 segments (ADR-0047).
		if err := bucket.ValidateSubBucketParentPath(parent); err != nil {
			return SubBucketPage{}, fmt.Errorf("subbucket.ListPage: %w", err)
		}
	}
	page, err := s.listPage(ctx, principal, bucketName, parent, startAfter, namePrefix, limit)
	if err != nil {
		return SubBucketPage{}, fmt.Errorf("subbucket.ListPage: %w", err)
	}
	return page, nil
}

// levelListing is the listing a level of sub-buckets follows: of the
// bucket, or of the keys of the parent.
func levelListing(principal iam.Principal, bucketName, parent string) iam.Request {
	listing := listRequest(principal, bucketName)
	if parent != "" {
		listing.ListPrefix = parent + "/"
	}
	return listing
}

// listPage is ListPage with a limit and a parent that were checked.
func (s *SubBucketService) listPage(ctx context.Context, principal iam.Principal, bucketName, parent, startAfter, namePrefix string, limit int) (SubBucketPage, error) {
	ctx = withScope(ctx)
	asked := bucketRequest(principal, iam.ActionListSubBuckets, bucketName)
	// A sub-bucket follows its bucket (PLAN Goal AB, ADR-0038), and a
	// nested one its parent (ADR-0039): who may list the keys of the level
	// sees every sub-bucket of it, as they see every key - decided by the
	// authorizer, so that a Deny of s3:ListSubBuckets holds.
	followed := asked
	whole := levelListing(principal, bucketName, parent)
	followed.Follows = &whole
	everything, err := s.authz.Allowed(ctx, followed)
	if err != nil {
		return SubBucketPage{}, err
	}
	if everything {
		subs, next, err := s.store.ListSubBucketsPage(ctx, bucketName, parent, startAfter, namePrefix, limit)
		if err != nil {
			return SubBucketPage{}, err
		}
		return SubBucketPage{SubBuckets: summaries(subs), Next: next}, nil
	}
	// Who may list the level and still not its sub-buckets is refused them
	// by a Deny, which holds whatever the listing allows: refused through
	// the gate, audited.
	listsLevel, err := s.authz.Allowed(ctx, whole)
	if err != nil {
		return SubBucketPage{}, err
	}
	if listsLevel {
		if err := s.authz.Authorize(ctx, followed); err != nil {
			return SubBucketPage{}, err
		}
	}
	// One more than the page is looked for, so that a continuation is
	// given only when a sub-bucket the caller is shown follows: it never
	// says that hidden ones do.
	visible, ended, err := s.visibleSubBuckets(ctx, principal, bucketName, parent, startAfter, namePrefix, limit+1)
	switch {
	case (errors.Is(err, domain.ErrBucketNotFound) || errors.Is(err, domain.ErrSubBucketNotFound)) && !listsLevel:
		return SubBucketPage{}, s.refuse(ctx, followed, err)
	case errors.Is(err, errSubBucketsOutOfTime) && !listsLevel:
		// Nothing shown in the time of a call: whoever may not list the
		// level is refused, as whoever sees nothing of it is, and the
		// refusal is audited - the failure would say that it is there.
		if refused := s.refuse(ctx, followed, nil); refused != nil {
			return SubBucketPage{}, refused
		}
		return SubBucketPage{}, err
	case err != nil:
		return SubBucketPage{}, err
	}
	next := ""
	switch {
	case len(visible) > limit:
		visible = visible[:limit]
		next = visible[limit-1].Name
	case !ended && len(visible) > 0:
		// The time ran out after these: the caller goes on after them.
		next = visible[len(visible)-1].Name
	}
	if len(visible) == 0 && !listsLevel {
		// Nothing on this page. Whoever sees nothing of the whole level is
		// refused; a page of nothing from the start, of no prefix, says
		// that already.
		seesSome := false
		if startAfter != "" || namePrefix != "" {
			some, _, err := s.visibleSubBuckets(ctx, principal, bucketName, parent, "", "", 1)
			switch {
			case errors.Is(err, domain.ErrBucketNotFound), errors.Is(err, domain.ErrSubBucketNotFound):
				return SubBucketPage{}, s.refuse(ctx, followed, err)
			case errors.Is(err, errSubBucketsOutOfTime):
				// Not found in time is not seen: refused, fail-closed.
			case err != nil:
				return SubBucketPage{}, err
			}
			seesSome = len(some) > 0
		}
		if !seesSome {
			if err := s.refuse(ctx, followed, nil); err != nil {
				return SubBucketPage{}, err
			}
		}
	}
	return SubBucketPage{SubBuckets: summaries(visible), Next: next}, nil
}

// errSubBucketsOutOfTime says that the time of a call ran out before a
// sub-bucket the caller is shown was found.
var errSubBucketsOutOfTime = errors.New("the sub-buckets could not be decided in the time of a call")

// visibleSubBuckets returns, in name order, at most want of the sub-buckets
// of one level - inside parent, or of the first level when it is "" - after
// startAfter and of last segments that begin with namePrefix that the
// caller may list the keys of, and whether it came to the end of them. It reads
// the store a page of ports.MaxSubBucketPage at a time, for as long as it
// takes to find want or to come to the end, and tells the authorizer each
// page it read, so that it decides from that reading (primeSubBuckets):
// never from a page that it is all there is, unless it is.
//
// It begins no new page after MaxSearchTime and answers what it found by
// then, ended false; when that is nothing the error is
// domain.ErrUnavailable wrapping errSubBucketsOutOfTime.
func (s *SubBucketService) visibleSubBuckets(ctx context.Context, principal iam.Principal, bucketName, parent, startAfter, namePrefix string, want int) ([]bucket.SubBucket, bool, error) {
	began := s.clock.Now()
	visible := []bucket.SubBucket{}
	after := startAfter
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		subs, more, err := s.store.ListSubBucketsPage(ctx, bucketName, parent, after, namePrefix, ports.MaxSubBucketPage)
		if err != nil {
			return nil, false, err
		}
		primeSubBuckets(ctx, bucketName, parent, subs, after == "" && namePrefix == "" && more == "")
		for _, sub := range subs {
			listing := listRequest(principal, bucketName)
			listing.ListPrefix = sub.Prefix()
			allowed, err := s.authz.Allowed(ctx, listing)
			switch {
			case errors.Is(err, domain.ErrIntegrity):
				// The stored policy of this sub-bucket is damaged, which the
				// authorizer has logged; a listing of it is refused, and so it
				// is not shown.
				continue
			case err != nil:
				return nil, false, err
			case !allowed:
				continue
			}
			visible = append(visible, sub)
			if len(visible) == want {
				return visible, false, nil
			}
		}
		if more == "" {
			return visible, true, nil
		}
		if s.clock.Now().Sub(began) >= MaxSearchTime {
			if len(visible) == 0 {
				return nil, false, fmt.Errorf("%w: %w (bucket %s)", domain.ErrUnavailable, errSubBucketsOutOfTime, bucketName)
			}
			return visible, false, nil
		}
		after = more
	}
}

// refuse asks the authorizer the question a caller was found to see nothing
// by, so that the refusal is decided, logged and audited where every refusal
// is. Should the answer have changed in the meantime and allow it, what the
// call found is returned instead: notFound when the bucket was not there,
// otherwise an empty list.
func (s *SubBucketService) refuse(ctx context.Context, asked iam.Request, notFound error) error {
	if err := s.authz.Authorize(ctx, asked); err != nil {
		return fmt.Errorf("refused: %w", err)
	}
	return notFound
}

// follow asks the authorizer a request for a sub-bucket that follows a
// request on its bucket (PLAN Goal AB, ADR-0038): allowed when its own
// action is, or - when nothing allows it and no Deny refuses it - when the
// one it follows is. The authorizer decides, records and audits it as it
// does every request.
func (s *SubBucketService) follow(ctx context.Context, asked, follows iam.Request) error {
	asked.Follows = &follows
	return s.authz.Authorize(ctx, asked)
}

// objectRequest is the request of an action on the keys of a sub-bucket.
func objectRequest(principal iam.Principal, action iam.Action, bucketName, name string) iam.Request {
	return iam.Request{Principal: principal, Action: action, Resource: iam.Resource{Bucket: bucketName, Key: name + "/"}}
}

// Get returns a sub-bucket with its policy. The caller must hold
// s3:GetSubBucketPolicy on the bucket. The error wraps
// domain.ErrBucketNotFound or domain.ErrSubBucketNotFound.
func (s *SubBucketService) Get(ctx context.Context, principal iam.Principal, bucketName, name string) (bucket.SubBucket, error) {
	if err := s.follow(ctx, bucketRequest(principal, iam.ActionGetSubBucketPolicy, bucketName),
		bucketRequest(principal, iam.ActionGetBucketPolicy, bucketName)); err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Get: %w", err)
	}
	sub, err := s.store.GetSubBucket(ctx, bucketName, name)
	if err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Get: %w", err)
	}
	return sub, nil
}

// GetPolicy returns the policy document of a sub-bucket as it was put; nil
// when it has none. The caller must hold s3:GetSubBucketPolicy on the
// bucket. The error wraps domain.ErrBucketNotFound or
// domain.ErrSubBucketNotFound.
func (s *SubBucketService) GetPolicy(ctx context.Context, principal iam.Principal, bucketName, name string) ([]byte, error) {
	sub, err := s.Get(ctx, principal, bucketName, name)
	if err != nil {
		return nil, fmt.Errorf("subbucket.GetPolicy: %w", err)
	}
	if len(sub.Policy) == 0 {
		return nil, nil
	}
	return sub.Policy, nil
}

// Put registers a sub-bucket of a bucket with the policy given, or - when
// the bucket has one of that name - sets its policy in place of the one it
// had; it keeps the time it was created. An empty policy is a sub-bucket
// without a policy of its own, and one it had is removed. The caller must
// hold s3:PutSubBucket on the bucket.
//
// name is the path of the sub-bucket (ADR-0039): "a/b" is b inside a. The
// policy is confined to the sub-bucket by iam.ParseSubBucketPolicy before
// anything is proposed: one it refuses is an error wrapping
// domain.ErrInvalidPolicy and the parser's *iam.PolicyError, with every
// fault of the document (PolicyFaults), and nothing is changed. A path no
// sub-bucket can have wraps domain.ErrInvalidArgument, and one longer than
// bucket.MaxSubBucketPathBytes domain.ErrSubBucketTooDeep (ADR-0047). Where
// the change is committed, a new nested sub-bucket whose parent is not there
// is refused with domain.ErrNoSuchParentSubBucket and one deeper than the
// deployment's setting with domain.ErrSubBucketTooDeep; below metadata
// level 14 a path of more than bucket.MaxSubBucketDepth segments is
// domain.ErrSubBucketTooDeep, below 12 a path is domain.ErrUnavailable, and
// below 11 the eleventh
// sub-bucket of a bucket domain.ErrTooManySubBuckets. The error wraps
// domain.ErrBucketNotFound when there is no such bucket.
//
// It returns what this call put, with the time the sub-bucket was created
// as it is stored. Should that not be readable right after the change, which
// was made, the failure is logged and the time is this call's; should
// another writer have put another policy since, this call's is returned all
// the same - never another writer's document.
func (s *SubBucketService) Put(ctx context.Context, principal iam.Principal, bucketName, name string, policy []byte) (bucket.SubBucket, error) {
	// Setting or removing the policy of a sub-bucket that may be there
	// changes who may do what: s3:PutSubBucket alone (ADR-0038).
	if err := s.authz.Authorize(ctx, bucketRequest(principal, iam.ActionPutSubBucket, bucketName)); err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Put: %w", err)
	}
	return s.put(ctx, principal, bucketName, name, policy, false)
}

// put is Put once the caller was found to be allowed it; with create, the
// sub-bucket is made only if the bucket has none of that name, decided where
// the change is applied (ADR-0038).
func (s *SubBucketService) put(ctx context.Context, principal iam.Principal, bucketName, name string, policy []byte, create bool) (bucket.SubBucket, error) {
	details := map[string]string{"sub_bucket": name, "policy": "none"}
	// The path is judged alike with a policy and without one; its depth
	// is the state's to judge, against the setting (ADR-0047).
	if err := bucket.ValidateDeepSubBucketPath(name); err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Put: %w", err)
	}
	if len(policy) == 0 {
		policy = nil
	} else {
		parsed, err := iam.ParseSubBucketPolicy(policy, bucketName, name)
		if err != nil {
			return bucket.SubBucket{}, fmt.Errorf("subbucket.Put: %w", err)
		}
		details["policy"] = "set"
		details["statements"] = strconv.Itoa(len(parsed.Policy().Document.Statements))
	}
	record, err := s.record(principal, iam.ActionPutSubBucket, bucketName, details)
	if err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Put: %w", err)
	}
	put := bucket.SubBucket{Name: name, Policy: policy, CreatedAt: s.clock.Now().UTC()}
	if create {
		err = s.store.CreateSubBucket(ctx, bucketName, put, record)
	} else {
		err = s.store.PutSubBucket(ctx, bucketName, put, record)
	}
	if err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Put: %w", err)
	}
	stored, err := s.store.GetSubBucket(ctx, bucketName, name)
	if err != nil {
		s.logger.WarnContext(ctx, "a sub-bucket that was put cannot be read back; its time of creation is taken as now",
			slog.String("bucket", bucketName), slog.String("sub_bucket", name), slog.Any("error", err))
		return put, nil
	}
	if bytes.Equal(stored.Policy, put.Policy) {
		return stored, nil
	}
	put.CreatedAt = stored.CreatedAt
	return put, nil
}

// Create registers a sub-bucket as Put does, and refuses with
// domain.ErrSubBucketExists - audited as failed - when the bucket has one of
// that name already, rather than replace its policy (PLAN Goal U). It is
// authorized as Put is, before the sub-bucket is looked at, so that who may
// not create one learns nothing of whether it is there. Whether it is there
// is decided where the change is applied (ADR-0038, entry schema 8): of two
// creations of one name at the same moment, one is made and the other is
// refused - never one setting the policy over the other's.
func (s *SubBucketService) Create(ctx context.Context, principal iam.Principal, bucketName, name string, policy []byte) (bucket.SubBucket, error) {
	asked := bucketRequest(principal, iam.ActionPutSubBucket, bucketName)
	var err error
	if len(policy) == 0 {
		// A new sub-bucket without a policy of its own gives nobody
		// anything: its keys are the bucket's, decided as they were. Who
		// may write those keys may make it (ADR-0038).
		err = s.follow(ctx, asked, objectRequest(principal, iam.ActionPutObject, bucketName, name))
	} else {
		err = s.authz.Authorize(ctx, asked)
	}
	if err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Create: %w", err)
	}
	made, err := s.put(ctx, principal, bucketName, name, policy, true)
	if errors.Is(err, domain.ErrSubBucketExists) && s.auditor != nil {
		s.auditor.Succeeded(ctx, s.auditor.Record(principal, iam.ActionPutSubBucket, iam.Resource{Bucket: bucketName}, audit.Failed,
			map[string]string{"sub_bucket": name, "reason": "a sub-bucket of that name is there already"}))
	}
	if err != nil {
		return bucket.SubBucket{}, fmt.Errorf("subbucket.Create: %w", err)
	}
	return made, nil
}

// Delete removes a sub-bucket and its policy; its keys are not deleted with
// it. Only an empty one is removed: one under whose path the bucket holds
// no object, no older version, no delete marker, no upload in progress and
// no sub-bucket (ADR-0039), decided when the change is committed. The caller must hold
// s3:DeleteSubBucket on the bucket. The error wraps
// domain.ErrBucketNotFound, domain.ErrSubBucketNotFound or
// domain.ErrSubBucketNotEmpty.
func (s *SubBucketService) Delete(ctx context.Context, principal iam.Principal, bucketName, name string) error {
	// Only an empty one goes, and its keys are the bucket's: who may
	// delete them may remove it - but only one without a policy of its own,
	// decided where the change is applied: removing a policy can widen
	// access, which only s3:DeleteSubBucket may do (ADR-0038).
	asked := bucketRequest(principal, iam.ActionDeleteSubBucket, bucketName)
	byName, err := s.authz.Allowed(ctx, asked)
	if err != nil {
		return fmt.Errorf("subbucket.Delete: %w", err)
	}
	if byName {
		err = s.authz.Authorize(ctx, asked)
	} else {
		err = s.follow(ctx, asked, objectRequest(principal, iam.ActionDeleteObject, bucketName, name))
	}
	if err != nil {
		return fmt.Errorf("subbucket.Delete: %w", err)
	}
	details := map[string]string{"sub_bucket": name}
	if !byName {
		details["allowed_by"] = string(iam.ActionDeleteObject)
	}
	record, err := s.record(principal, iam.ActionDeleteSubBucket, bucketName, details)
	if err != nil {
		return fmt.Errorf("subbucket.Delete: %w", err)
	}
	if byName {
		err = s.store.DeleteSubBucket(ctx, bucketName, name, record)
	} else {
		err = s.store.DeleteSubBucketWithoutPolicy(ctx, bucketName, name, record)
	}
	if !byName && errors.Is(err, domain.ErrConflict) && s.auditor != nil {
		// Refused for its policy: who tried is recorded, as a refusal of
		// the gate is - it may hold a Deny against them.
		s.auditor.Succeeded(ctx, s.auditor.Record(principal, iam.ActionDeleteSubBucket, iam.Resource{Bucket: bucketName}, audit.Failed,
			map[string]string{"sub_bucket": name, "reason": "it has a policy of its own", "allowed_by": string(iam.ActionDeleteObject)}))
	}
	if err != nil {
		return fmt.Errorf("subbucket.Delete: %w", err)
	}
	return nil
}
