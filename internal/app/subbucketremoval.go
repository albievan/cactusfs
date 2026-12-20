package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// The removal of sub-buckets with the sub-buckets inside them (Albie,
// 2026-12-20, PLAN Goal AW): "delete selected or all sub-buckets, not just
// the objects". A sub-bucket is removed only once it is empty (ADR-0039) -
// the console first deletes what is in it, as a deletion of the server -
// so a removal walks each tree from its deepest sub-buckets up, and removes
// each one as Delete does: authorized, audited, and only when the bucket
// holds nothing under it. Nothing stored is deleted here, and a bucket that
// keeps versions keeps them: a sub-bucket that holds a version or a delete
// marker stays.

// MaxSubBucketRemovals bounds how many sub-buckets one call tries to remove;
// a call that reached it says so (SubBucketRemoval.Truncated), and is made
// again for the rest.
const MaxSubBucketRemovals = 1000

// removalTime bounds how long one call walks and removes: well within the
// time the admin listener gives a request, so that its answer says what was
// done. A call that ran out of it says so, as one that reached
// MaxSubBucketRemovals does.
const removalTime = 10 * time.Second

// RemovalOutcome is what became of a sub-bucket asked to be removed.
type RemovalOutcome string

// The outcomes of a removal.
const (
	// RemovalRemoved is a sub-bucket removed, with every one inside it; or
	// one that was not there any more.
	RemovalRemoved RemovalOutcome = "removed"
	// RemovalKept is a sub-bucket that stays, for its Reason.
	RemovalKept RemovalOutcome = "kept"
	// RemovalNotFound is a sub-bucket the bucket does not have.
	RemovalNotFound RemovalOutcome = "not_found"
)

// RemovalReason is why a sub-bucket stays.
type RemovalReason string

// The reasons a sub-bucket stays.
const (
	// RemovalNotEmpty is a sub-bucket under which the bucket holds an
	// object, an older version, a delete marker or an upload in progress.
	RemovalNotEmpty RemovalReason = "not_empty"
	// RemovalInnerKept is a sub-bucket with one inside it that stays.
	RemovalInnerKept RemovalReason = "inner_kept"
	// RemovalOwnPolicy is a sub-bucket with a policy of its own, which only
	// whoever holds s3:DeleteSubBucket may remove (ADR-0038).
	RemovalOwnPolicy RemovalReason = "own_policy"
	// RemovalAccessDenied is a sub-bucket the caller may not remove.
	RemovalAccessDenied RemovalReason = "access_denied"
	// RemovalNotReached is a sub-bucket the call did not come to: it
	// reached MaxSubBucketRemovals, or its time, first.
	RemovalNotReached RemovalReason = "not_reached"
	// RemovalUnavailable is a sub-bucket whose tree could not be walked
	// now: the call stopped there, with what it had done.
	RemovalUnavailable RemovalReason = "unavailable"
)

// RemovalResult is what became of one sub-bucket that was asked for, or -
// of a removal of all - of one of the first level.
type RemovalResult struct {
	// Path is the sub-bucket's path.
	Path string
	// Outcome is what became of it.
	Outcome RemovalOutcome
	// Reason is why it stays, for RemovalKept.
	Reason RemovalReason
	// Removed is how many sub-buckets of its tree were removed, itself
	// included.
	Removed int
}

// SubBucketRemoval is what a removal did.
type SubBucketRemoval struct {
	// Results are those of the sub-buckets asked for, in their order; of
	// a removal of all, those of the first level the call came to, unless
	// the caller may not list the sub-buckets of the bucket - then only
	// the counts say what was done.
	Results []RemovalResult
	// Removed and Kept count the sub-buckets removed and the trees that
	// stay, nested ones included in Removed.
	Removed, Kept int
	// Truncated says that the call stopped before it was done - it reached
	// MaxSubBucketRemovals or its time, or a tree could not be walked now:
	// made again, it goes on.
	Truncated bool
}

// RemoveTrees removes the sub-buckets at paths - or with all every
// sub-bucket of the bucket - each with the sub-buckets inside it, the
// deepest first. Each is removed as Delete removes it: the caller must be
// allowed to, and only an empty one goes; a tree whose sub-bucket stays
// keeps every sub-bucket above it. 1 to MaxSubBucketRemovals paths, each of
// a sub-bucket; a path inside another one asked for is part of that one's
// tree.
//
// With all, nothing of the bucket is read before the caller is known to
// may list its sub-buckets - as ListPage decides it - or remove them by
// s3:DeleteSubBucket: any other caller is refused once, audited, and told
// nothing of the bucket. The names of the first level are told only to
// whoever may list them.
//
// A call ends after MaxSubBucketRemovals removals or removalTime, and when
// a tree cannot be walked after something was done; it then says
// Truncated. The error wraps domain.ErrInvalidArgument for what was asked,
// domain.ErrAccessDenied, domain.ErrBucketNotFound, or what kept the call
// from beginning.
func (s *SubBucketService) RemoveTrees(ctx context.Context, principal iam.Principal, bucketName string, paths []string, all bool) (SubBucketRemoval, error) {
	ctx = withScope(ctx)
	roots, err := removalRoots(paths, all)
	if err != nil {
		return SubBucketRemoval{}, fmt.Errorf("subbucket.RemoveTrees: %w", err)
	}
	names := true
	if all {
		if names, err = s.mayRemoveAll(ctx, principal, bucketName); err != nil {
			return SubBucketRemoval{}, fmt.Errorf("subbucket.RemoveTrees: %w", err)
		}
	}
	w := &removalWalk{
		s: s, principal: principal, bucket: bucketName, budget: MaxSubBucketRemovals,
		deadline: s.clock.Now().Add(removalTime),
	}
	out := SubBucketRemoval{Results: []RemovalResult{}}
	each := func(root string) (bool, error) {
		result, err := w.root(ctx, root, !all)
		if err != nil {
			if out.Removed == 0 && out.Kept == 0 && len(out.Results) == 0 {
				return true, err
			}
			// What was done is told; this tree is tried again next time.
			w.s.logger.WarnContext(ctx, "a tree of sub-buckets could not be walked", "bucket", bucketName, "error", err)
			w.truncated = true
			result = RemovalResult{Path: root, Outcome: RemovalKept, Reason: RemovalUnavailable}
		}
		out.Removed += result.Removed
		if result.Outcome == RemovalKept {
			out.Kept++
		}
		if names {
			out.Results = append(out.Results, result)
		}
		// Of all, the first level is not read beyond where the call stops.
		return all && w.truncated, nil
	}
	if all {
		err = s.eachChild(ctx, bucketName, "", each)
	} else {
		for _, root := range roots {
			var stop bool
			if stop, err = each(root); stop || err != nil {
				break
			}
		}
	}
	if err != nil {
		return SubBucketRemoval{}, fmt.Errorf("subbucket.RemoveTrees: %w", err)
	}
	out.Truncated = w.truncated
	return out, nil
}

// mayRemoveAll decides, before anything of the bucket is read, whether the
// caller may remove its sub-buckets at all - by listing them as ListPage
// allows, or by s3:DeleteSubBucket - and whether they are told the names of
// the first level. Whoever may neither is refused through the gate, audited
// once.
func (s *SubBucketService) mayRemoveAll(ctx context.Context, principal iam.Principal, bucketName string) (bool, error) {
	followed := bucketRequest(principal, iam.ActionListSubBuckets, bucketName)
	whole := levelListing(principal, bucketName, "")
	followed.Follows = &whole
	lists, err := s.authz.Allowed(ctx, followed)
	if err != nil || lists {
		return lists, err
	}
	byName, err := s.authz.Allowed(ctx, bucketRequest(principal, iam.ActionDeleteSubBucket, bucketName))
	if err != nil {
		return false, err
	}
	if !byName {
		if err := s.authz.Authorize(ctx, followed); err != nil {
			return false, err
		}
	}
	return false, nil
}

// mayRemove reports, without a record, whether the caller may remove the
// sub-bucket at path as Delete decides it: by s3:DeleteSubBucket on the
// bucket, or by s3:DeleteObject on its keys.
func (s *SubBucketService) mayRemove(ctx context.Context, principal iam.Principal, bucketName, path string) (bool, error) {
	byName, err := s.authz.Allowed(ctx, bucketRequest(principal, iam.ActionDeleteSubBucket, bucketName))
	if err != nil || byName {
		return byName, err
	}
	follows := bucketRequest(principal, iam.ActionDeleteSubBucket, bucketName)
	keys := objectRequest(principal, iam.ActionDeleteObject, bucketName, path)
	follows.Follows = &keys
	return s.authz.Allowed(ctx, follows)
}

// removalRoots returns the trees asked for: paths without those inside
// another of them, in their order, once each.
func removalRoots(paths []string, all bool) ([]string, error) {
	switch {
	case all && len(paths) > 0:
		return nil, fmt.Errorf("%w: either the paths of sub-buckets or all, not both", domain.ErrInvalidArgument)
	case all:
		return nil, nil
	case len(paths) == 0 || len(paths) > MaxSubBucketRemovals:
		return nil, fmt.Errorf("%w: 1 to %d sub-buckets", domain.ErrInvalidArgument, MaxSubBucketRemovals)
	}
	for _, path := range paths {
		if err := bucket.ValidateDeepSubBucketPath(path); err != nil {
			return nil, err
		}
	}
	roots := make([]string, 0, len(paths))
	for _, path := range paths {
		inside := slices.ContainsFunc(paths, func(other string) bool { return strings.HasPrefix(path, other+"/") })
		if !inside && !slices.Contains(roots, path) {
			roots = append(roots, path)
		}
	}
	return roots, nil
}

// eachChild calls fn with the path of each sub-bucket directly inside
// parent - of the first level for "" - read from the store a page at a
// time, until fn says to stop. A parent too long to hold sub-buckets holds
// none.
func (s *SubBucketService) eachChild(ctx context.Context, bucketName, parent string, fn func(path string) (stop bool, err error)) error {
	if len(parent) > bucket.MaxSubBucketParentBytes {
		return nil
	}
	after := ""
	for {
		subs, next, err := s.store.ListSubBucketsPage(ctx, bucketName, parent, after, "", ports.MaxSubBucketPage)
		if err != nil {
			return err
		}
		for _, sub := range subs {
			stop, err := fn(sub.Name)
			if stop || err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		after = next
	}
}

// removalWalk is one call's walk of trees, with what is left of its budget
// and its time.
type removalWalk struct {
	s         *SubBucketService
	principal iam.Principal
	bucket    string
	budget    int
	deadline  time.Time
	truncated bool
}

// spent reports whether the call may begin nothing more: its removals or
// its time are used up.
func (w *removalWalk) spent() bool {
	if w.budget == 0 || !w.s.clock.Now().Before(w.deadline) {
		w.truncated = true
	}
	return w.truncated
}

// root removes one tree asked for, or of the first level: walked when the
// caller may remove its root, and otherwise refused once - as Delete
// refuses it, audited - without a try of each sub-bucket inside it.
func (w *removalWalk) root(ctx context.Context, path string, asked bool) (RemovalResult, error) {
	if w.spent() {
		return RemovalResult{Path: path, Outcome: RemovalKept, Reason: RemovalNotReached}, nil
	}
	may, err := w.s.mayRemove(ctx, w.principal, w.bucket, path)
	if err != nil {
		return RemovalResult{}, err
	}
	if !may {
		return w.remove(ctx, RemovalResult{Path: path, Outcome: RemovalRemoved}, asked)
	}
	return w.tree(ctx, path, asked)
}

// tree removes the sub-buckets inside path, the deepest first, then path
// itself when they all went. asked says that path was named by the caller:
// one that is not there is then RemovalNotFound, and otherwise - gone since
// it was listed - removed.
func (w *removalWalk) tree(ctx context.Context, path string, asked bool) (RemovalResult, error) {
	result := RemovalResult{Path: path, Outcome: RemovalRemoved}
	if w.spent() {
		result.Outcome, result.Reason = RemovalKept, RemovalNotReached
		return result, nil
	}
	kept, notReached := false, false
	err := w.s.eachChild(ctx, w.bucket, path, func(child string) (bool, error) {
		sub, err := w.tree(ctx, child, false)
		if err != nil {
			return true, err
		}
		result.Removed += sub.Removed
		if sub.Outcome == RemovalKept {
			kept = true
			notReached = notReached || sub.Reason == RemovalNotReached
		}
		return w.truncated, nil
	})
	switch {
	case errors.Is(err, domain.ErrSubBucketNotFound):
		if asked {
			// Told as Delete tells it: only once the caller may delete.
			return w.remove(ctx, result, asked)
		}
		return result, nil
	case err != nil:
		return RemovalResult{}, err
	}
	if kept {
		result.Outcome, result.Reason = RemovalKept, RemovalInnerKept
		if notReached {
			result.Reason = RemovalNotReached
		}
		return result, nil
	}
	return w.remove(ctx, result, asked)
}

// remove removes the sub-bucket of result, now that nothing is inside it.
func (w *removalWalk) remove(ctx context.Context, result RemovalResult, asked bool) (RemovalResult, error) {
	if w.spent() {
		result.Outcome, result.Reason = RemovalKept, RemovalNotReached
		return result, nil
	}
	w.budget--
	err := w.s.Delete(ctx, w.principal, w.bucket, result.Path)
	switch {
	case err == nil:
		result.Removed++
	case errors.Is(err, domain.ErrSubBucketNotFound):
		if asked && result.Removed == 0 {
			result.Outcome = RemovalNotFound
		}
	case errors.Is(err, domain.ErrSubBucketNotEmpty):
		result.Outcome, result.Reason = RemovalKept, RemovalNotEmpty
	case errors.Is(err, domain.ErrConflict):
		result.Outcome, result.Reason = RemovalKept, RemovalOwnPolicy
	case errors.Is(err, domain.ErrAccessDenied):
		result.Outcome, result.Reason = RemovalKept, RemovalAccessDenied
	default:
		return RemovalResult{}, err
	}
	return result, nil
}
