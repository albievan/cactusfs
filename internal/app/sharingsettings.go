package app

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// SharingSettingsService reads and changes Settings › Sharing (ADR-0051
// item 10, the pattern of ADR-0046): whether files can be sent by email,
// how long a link works, the largest object, shares a user a day and how
// long the record of an ended share is kept. The settings are replicated;
// every call passes the single authorizer first, on the administrative
// resource "sharing-settings", and a change carries its audit record into
// the Raft entry that makes it.
type SharingSettingsService struct {
	store   ports.SharingSettingsStore
	authz   ports.Authorizer
	auditor *Auditor
}

// NewSharingSettingsService returns a SharingSettingsService. Without an
// auditor every change is refused.
func NewSharingSettingsService(store ports.SharingSettingsStore, authz ports.Authorizer, auditor *Auditor) *SharingSettingsService {
	return &SharingSettingsService{store: store, authz: authz, auditor: auditor}
}

// sharingSettingsResource is what the settings are asked on.
func sharingSettingsResource() iam.Resource { return iam.Resource{Admin: "sharing-settings"} }

// Get returns the settings: share.Schema16Settings while none were set -
// until the share sweeper stores share.DefaultSettings, once the cluster is
// at metadata level 17 (ShareSweeper.Sweep). The
// caller must hold admin:GetSharingSettings. Below metadata level 16 the
// error wraps domain.ErrUnavailable.
func (s *SharingSettingsService) Get(ctx context.Context, p iam.Principal) (share.Settings, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetSharingSettings, Resource: sharingSettingsResource()}); err != nil {
		return share.Settings{}, fmt.Errorf("sharingsettings.Get: %w", err)
	}
	settings, err := s.store.GetSharingSettings(ctx)
	if err != nil {
		return share.Settings{}, fmt.Errorf("sharingsettings.Get: %w", err)
	}
	return settings, nil
}

// Put keeps the settings and returns them. The caller must hold
// admin:PutSharingSettings, asked before the settings are looked at.
// Settings out of their bounds wrap domain.ErrInvalidArgument and nothing
// is changed; a link's life applies to the links sent from then on. Below
// metadata level 16 the error wraps domain.ErrUnavailable. The change is
// audited in the entry that makes it, with every value it was given.
func (s *SharingSettingsService) Put(ctx context.Context, p iam.Principal, settings share.Settings) (share.Settings, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionPutSharingSettings, Resource: sharingSettingsResource()}); err != nil {
		return share.Settings{}, fmt.Errorf("sharingsettings.Put: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return share.Settings{}, fmt.Errorf("sharingsettings.Put: %w", err)
	}
	if s.auditor == nil {
		return share.Settings{}, fmt.Errorf("sharingsettings.Put: %w: no audit trail to record the change in", domain.ErrUnavailable)
	}
	record := s.auditor.Record(p, iam.ActionPutSharingSettings, sharingSettingsResource(), audit.Succeeded, sharingSettingsDetails(settings))
	if err := s.store.PutSharingSettings(ctx, settings, record); err != nil {
		return share.Settings{}, fmt.Errorf("sharingsettings.Put: %w", err)
	}
	return settings, nil
}

// sharingSettingsDetails are the details of the audit record of settings
// kept: every value.
func sharingSettingsDetails(settings share.Settings) map[string]string {
	return map[string]string{
		"enabled":               strconv.FormatBool(settings.Enabled),
		"link_ttl_minutes":      strconv.Itoa(int(settings.LinkTTL / time.Minute)),
		"max_object_bytes":      strconv.FormatInt(settings.MaxObjectBytes, 10),
		"max_shares_per_day":    strconv.Itoa(settings.MaxSharesPerDay),
		"record_retention_days": strconv.Itoa(int(settings.RecordRetention / (24 * time.Hour))),
	}
}
