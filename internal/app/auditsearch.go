package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// auditSearchChunk is how many records a filtered reading reads at a time.
const auditSearchChunk = 1000

// AuditSearch is a page of a filtered reading of the audit trail.
type AuditSearch struct {
	// Records are those the filter chose, in the order asked for: at most
	// the limit, and one more when more follow.
	Records []audit.Record
	// ScannedTo is the sequence of the last record looked at, in the order
	// asked for, when the reading stopped at audit.MaxScan records with
	// fewer than the limit chosen and more were left to look at; 0 when
	// every record there is was looked at, or the page is full.
	ScannedTo uint64
	// Latest is the sequence of the newest record there is, 0 for an empty
	// trail: newest first only.
	Latest uint64
}

// AuditSearch reads the audit trail through a filter (PLAN BO.9): oldest
// first from after, or newest first (desc) below before - the newest when
// before is 0. It looks at no more than audit.MaxScan records, verifying
// the hash chain of every record it looked at as AuditLog does, and returns
// up to limit+1 records the filter chose: one more than limit tells that
// more follow. When it stopped at the bound first, ScannedTo says how far it
// came, to be read on from. The caller needs admin:GetAuditLog. The error
// wraps domain.ErrInvalidArgument for a filter that cannot be or a limit
// outside 1 to ports.MaxAuditPage-1, and domain.ErrIntegrity when the trail
// has been tampered with.
func (s *IAMService) AuditSearch(ctx context.Context, p iam.Principal, filter audit.Filter, desc bool, from uint64, limit int) (AuditSearch, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetAuditLog, "audit", "", nil); err != nil {
		return AuditSearch{}, fmt.Errorf("iam.AuditSearch: %w", err)
	}
	if err := filter.Validate(); err != nil {
		return AuditSearch{}, fmt.Errorf("iam.AuditSearch: %w", err)
	}
	if limit <= 0 || limit >= ports.MaxAuditPage {
		return AuditSearch{}, fmt.Errorf("iam.AuditSearch: %w: limit must be 1 to %d", domain.ErrInvalidArgument, ports.MaxAuditPage-1)
	}
	var (
		out AuditSearch
		err error
	)
	if desc {
		out, err = s.searchNewest(ctx, filter, from, limit)
	} else {
		out, err = s.searchOldest(ctx, filter, from, limit)
	}
	if err != nil {
		return AuditSearch{}, fmt.Errorf("iam.AuditSearch: %w", err)
	}
	return out, nil
}

// searchOldest reads forward from after.
func (s *IAMService) searchOldest(ctx context.Context, filter audit.Filter, after uint64, limit int) (AuditSearch, error) {
	out := AuditSearch{Records: []audit.Record{}}
	cursor, scanned := after, 0
	for scanned < audit.MaxScan {
		records, err := ReadAudit(ctx, s.trail, cursor, min(auditSearchChunk, audit.MaxScan-scanned))
		if err != nil {
			return AuditSearch{}, err
		}
		if len(records) == 0 {
			return out, nil // every record there is was looked at
		}
		for _, r := range records {
			scanned++
			cursor = r.Sequence
			if filter.Matches(r) {
				if out.Records = append(out.Records, r); len(out.Records) > limit {
					return out, nil
				}
			}
		}
	}
	// The bound, and maybe more: one more record tells whether there is.
	more, err := s.trail.ListAudit(ctx, cursor, 1)
	if err != nil {
		return AuditSearch{}, err
	}
	if len(more) > 0 {
		out.ScannedTo = cursor
	}
	return out, nil
}

// searchNewest reads backward from below before, or from the newest.
func (s *IAMService) searchNewest(ctx context.Context, filter audit.Filter, before uint64, limit int) (AuditSearch, error) {
	out := AuditSearch{Records: []audit.Record{}}
	latest, err := s.trail.LatestAuditSequence(ctx)
	if err != nil {
		return AuditSearch{}, err
	}
	out.Latest = latest
	top := latest
	if before != 0 && before-1 < top {
		top = before - 1
	}
	scanned := 0
	for top > 0 && scanned < audit.MaxScan {
		window := uint64(min(auditSearchChunk, audit.MaxScan-scanned))
		after := uint64(0)
		if top > window {
			after = top - window
		}
		records, err := ReadAudit(ctx, s.trail, after, countOf(top-after))
		if err != nil {
			return AuditSearch{}, err
		}
		records = slices.DeleteFunc(records, func(r audit.Record) bool { return r.Sequence > top })
		if len(records) == 0 {
			return out, nil
		}
		slices.Reverse(records)
		for _, r := range records {
			scanned++
			top = r.Sequence - 1
			if filter.Matches(r) {
				if out.Records = append(out.Records, r); len(out.Records) > limit {
					return out, nil
				}
			}
		}
	}
	if top > 0 {
		// Stopped at the bound with older records left: read on below the
		// last one looked at.
		out.ScannedTo = top + 1
	}
	return out, nil
}
