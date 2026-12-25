package app

import (
	"context"
	"errors"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// The rights a data restore needs of its initiator (review of PLAN
// BQ.16-BQ.19, BLOCKER 2 and MAJOR 2; ADR-0058 item 12). A restore reads
// what a bucket held and writes it into another: the initiator must be
// allowed to read each key where it was and to write it where it goes -
// with its lock and tags, when those are kept - as a copy between the two
// would need. They are asked key by key, so that a key-scoped deny holds
// and a key-scoped allow is enough.

// restoreSourceAsks are what the initiator must be allowed of each source
// bucket of a data restore as a whole: to list it.
func restoreSourceAsks(p iam.Principal, q backup.RestoreRequest) []iam.Request {
	asks := make([]iam.Request, 0, len(q.Selections))
	for _, s := range q.Selections {
		asks = append(asks, bucketRequest(p, iam.ActionListBucket, s.Bucket))
	}
	return asks
}

// restoreKeyAsks are what the initiator must be allowed to restore one
// entry of the catalogue into target: to read its key in the source
// bucket, to write it in the target - a delete marker is a deletion there,
// s3:DeleteObject, as a client's would be - and to set its retention, its
// legal hold and its tags when it has them and they are kept.
func restoreKeyAsks(p iam.Principal, q backup.RestoreRequest, e repo.Entry, target string) []iam.Request {
	write := iam.ActionPutObject
	if e.DeleteMarker {
		write = iam.ActionDeleteObject
	}
	asks := []iam.Request{
		{Principal: p, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: e.Bucket, Key: e.Key}},
		{Principal: p, Action: write, Resource: iam.Resource{Bucket: target, Key: e.Key}},
	}
	if e.DeleteMarker {
		return asks
	}
	if q.ObjectLock != backup.LockDrop {
		if e.LockMode != "" {
			asks = append(asks, iam.Request{Principal: p, Action: iam.ActionPutObjectRetention, Resource: iam.Resource{Bucket: target, Key: e.Key}})
		}
		if e.LegalHold {
			asks = append(asks, iam.Request{Principal: p, Action: iam.ActionPutObjectLegalHold, Resource: iam.Resource{Bucket: target, Key: e.Key}})
		}
	}
	if len(e.Tags) > 0 {
		asks = append(asks, iam.Request{Principal: p, Action: iam.ActionPutObjectTagging, Resource: iam.Resource{Bucket: target, Key: e.Key}})
	}
	return asks
}

// allowedAll reports whether every ask is allowed: false, with no error,
// at the first denied; an error when the authorizer could not say.
func allowedAll(ctx context.Context, authz ports.Authorizer, asks []iam.Request) (bool, error) {
	for _, ask := range asks {
		err := authz.Authorize(ctx, ask)
		switch {
		case err == nil:
		case errors.Is(err, domain.ErrAccessDenied):
			return false, nil
		default:
			return false, err
		}
	}
	return true, nil
}
