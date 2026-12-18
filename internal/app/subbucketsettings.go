package app

import (
	"context"
	"fmt"
	"strconv"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// SubBucketSettingsService reads and changes the deployment's settings of
// sub-buckets (ADR-0039): how many levels they may nest. The settings are
// replicated with the rest of the metadata and read where a creation is
// applied, so that every node refuses the same sub-bucket that is too deep.
// Every call passes the single authorizer first, on the administrative
// resource "sub-bucket-settings"; a change carries its audit record into the
// Raft entry that makes it.
type SubBucketSettingsService struct {
	store   ports.SubBucketSettingsStore
	authz   ports.Authorizer
	auditor *Auditor
}

// NewSubBucketSettingsService returns a SubBucketSettingsService. The
// auditor builds the records of changes; without one every change is
// refused.
func NewSubBucketSettingsService(store ports.SubBucketSettingsStore, authz ports.Authorizer, auditor *Auditor) *SubBucketSettingsService {
	return &SubBucketSettingsService{store: store, authz: authz, auditor: auditor}
}

// subBucketSettingsResource is what the settings are asked on.
func subBucketSettingsResource() iam.Resource { return iam.Resource{Admin: "sub-bucket-settings"} }

// Get returns the settings: bucket.DefaultSubBucketSettings while none were
// set. The caller must hold admin:GetSubBucketSettings. Below metadata
// level 12 the error wraps domain.ErrUnavailable: sub-buckets do not nest
// there, and a depth of 15 would mislead.
func (s *SubBucketSettingsService) Get(ctx context.Context, p iam.Principal) (bucket.SubBucketSettings, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetSubBucketSettings, Resource: subBucketSettingsResource()}); err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("subbucketsettings.Get: %w", err)
	}
	settings, err := s.store.GetSubBucketSettings(ctx)
	if err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("subbucketsettings.Get: %w", err)
	}
	return settings, nil
}

// Put keeps the settings and returns them. The caller must hold
// admin:PutSubBucketSettings, asked before the settings are looked at, so
// that whoever may not change them learns nothing. Settings that do not
// validate wrap domain.ErrInvalidArgument and nothing is changed: a depth of
// 1 to bucket.MaxSubBucketDepth, or bucket.UnlimitedSubBucketDepth for no
// limit (ADR-0047). Lowering the depth refuses later creations deeper than
// it and removes nothing. Below metadata level 12 the error wraps
// domain.ErrUnavailable, and so it does below 14 for no limit. The change
// is audited in the entry that makes it, with the depth it was given.
func (s *SubBucketSettingsService) Put(ctx context.Context, p iam.Principal, settings bucket.SubBucketSettings) (bucket.SubBucketSettings, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionPutSubBucketSettings, Resource: subBucketSettingsResource()}); err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("subbucketsettings.Put: %w", err)
	}
	if err := settings.ValidateAllowingNoLimit(); err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("subbucketsettings.Put: %w", err)
	}
	if s.auditor == nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("subbucketsettings.Put: %w: no audit trail to record the change in", domain.ErrUnavailable)
	}
	record := s.auditor.Record(p, iam.ActionPutSubBucketSettings, subBucketSettingsResource(), audit.Succeeded,
		map[string]string{"max_depth": strconv.Itoa(settings.MaxDepth)})
	if err := s.store.PutSubBucketSettings(ctx, settings, record); err != nil {
		return bucket.SubBucketSettings{}, fmt.Errorf("subbucketsettings.Put: %w", err)
	}
	return settings, nil
}
