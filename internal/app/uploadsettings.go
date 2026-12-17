package app

import (
	"context"
	"fmt"
	"strconv"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// UploadSettingsService reads and changes the deployment's settings of
// uploads (ADR-0046): the default upload limit - the size of the largest
// object a user without a limit of their own may upload. The settings are
// replicated with the rest of the metadata, and every node holds an upload
// to the same limit. Every call passes the single authorizer first, on the
// administrative resource "upload-settings"; a change carries its audit
// record into the Raft entry that makes it.
type UploadSettingsService struct {
	store   ports.UploadSettingsStore
	authz   ports.Authorizer
	auditor *Auditor
}

// NewUploadSettingsService returns an UploadSettingsService. The auditor
// builds the records of changes; without one every change is refused.
func NewUploadSettingsService(store ports.UploadSettingsStore, authz ports.Authorizer, auditor *Auditor) *UploadSettingsService {
	return &UploadSettingsService{store: store, authz: authz, auditor: auditor}
}

// uploadSettingsResource is what the settings are asked on.
func uploadSettingsResource() iam.Resource { return iam.Resource{Admin: "upload-settings"} }

// Get returns the settings: object.DefaultUploadSettings while none were
// set. The caller must hold admin:GetUploadSettings. Below metadata level 13
// the error wraps domain.ErrUnavailable: no default can be set there, and
// reading one would suggest it could.
func (s *UploadSettingsService) Get(ctx context.Context, p iam.Principal) (object.UploadSettings, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetUploadSettings, Resource: uploadSettingsResource()}); err != nil {
		return object.UploadSettings{}, fmt.Errorf("uploadsettings.Get: %w", err)
	}
	settings, err := s.store.GetUploadSettings(ctx)
	if err != nil {
		return object.UploadSettings{}, fmt.Errorf("uploadsettings.Get: %w", err)
	}
	return settings, nil
}

// Put keeps the settings and returns them. The caller must hold
// admin:PutUploadSettings, asked before the settings are looked at, so that
// whoever may not change them learns nothing. Settings that do not validate
// wrap domain.ErrInvalidArgument and nothing is changed. A lower default
// refuses later uploads over it and removes nothing. Below metadata level 13
// the error wraps domain.ErrUnavailable. The change is audited in the entry
// that makes it, with the default it was given in bytes.
func (s *UploadSettingsService) Put(ctx context.Context, p iam.Principal, settings object.UploadSettings) (object.UploadSettings, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionPutUploadSettings, Resource: uploadSettingsResource()}); err != nil {
		return object.UploadSettings{}, fmt.Errorf("uploadsettings.Put: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return object.UploadSettings{}, fmt.Errorf("uploadsettings.Put: %w", err)
	}
	if s.auditor == nil {
		return object.UploadSettings{}, fmt.Errorf("uploadsettings.Put: %w: no audit trail to record the change in", domain.ErrUnavailable)
	}
	record := s.auditor.Record(p, iam.ActionPutUploadSettings, uploadSettingsResource(), audit.Succeeded,
		map[string]string{"default_max_upload_bytes": strconv.FormatInt(settings.DefaultMaxBytes, 10)})
	if err := s.store.PutUploadSettings(ctx, settings, record); err != nil {
		return object.UploadSettings{}, fmt.Errorf("uploadsettings.Put: %w", err)
	}
	return settings, nil
}
