package adminapi

import (
	"context"
	"fmt"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/domain"
)

// patternCountUnderPrefixes is the count of what is under prefixes of a
// bucket (PLAN BC.2): a POST that changes nothing.
const patternCountUnderPrefixes = "POST " + BasePath + "/buckets/{bucket}/counts"

// CountUnderPrefixes implements api.StrictServerInterface.
func (o *operations) CountUnderPrefixes(ctx context.Context, request api.CountUnderPrefixesRequestObject) (api.CountUnderPrefixesResponseObject, error) {
	counts := o.h.cfg.Counts
	if counts == nil {
		return nil, notYet("counts under prefixes")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	found, err := counts.Count(ctx, who(ctx), request.Bucket, request.Body.Prefixes)
	if err != nil {
		return nil, err
	}
	out := api.CountUnderPrefixes200JSONResponse{Counts: make([]api.PrefixCount, len(found))}
	for i, c := range found {
		out.Counts[i] = api.PrefixCount{Prefix: c.Prefix, Objects: c.Objects, SubBuckets: c.SubBuckets, Complete: c.Complete}
		if c.Refused {
			refused := true
			out.Counts[i].Refused = &refused
		}
	}
	return out, nil
}
