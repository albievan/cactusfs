package adminapi

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// Upload limits (ADR-0046, PLAN AM.6): the deployment's default and a
// user's own. Who may read or change the default, and whether the
// deployment is at metadata level 13, is the use case's to decide
// (UploadSettingsService); whether an upload is within its limit is
// ObjectService's. These carry bytes between the contract and them.

// uploadSettings is the use case of the settings of uploads, or the answer
// of a node that was not given it.
func (o *operations) uploadSettings() (*app.UploadSettingsService, error) {
	if o.h.cfg.UploadSettings == nil {
		return nil, notYet("upload settings")
	}
	return o.h.cfg.UploadSettings, nil
}

// GetUploadSettings implements api.StrictServerInterface.
func (o *operations) GetUploadSettings(ctx context.Context, _ api.GetUploadSettingsRequestObject) (api.GetUploadSettingsResponseObject, error) {
	settings, err := o.uploadSettings()
	if err != nil {
		return nil, err
	}
	current, err := settings.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetUploadSettings200JSONResponse{DefaultMaxUploadBytes: current.DefaultMaxBytes}, nil
}

// PutUploadSettings implements api.StrictServerInterface. It answers the
// settings as they are kept.
func (o *operations) PutUploadSettings(ctx context.Context, request api.PutUploadSettingsRequestObject) (api.PutUploadSettingsResponseObject, error) {
	settings, err := o.uploadSettings()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	kept, err := settings.Put(ctx, who(ctx), object.UploadSettings{DefaultMaxBytes: request.Body.DefaultMaxUploadBytes})
	if err != nil {
		return nil, err
	}
	return api.PutUploadSettings200JSONResponse{DefaultMaxUploadBytes: kept.DefaultMaxBytes}, nil
}

// uploadLimitOf is the size of the largest object principal may upload, as
// the answers of signing in and of GET /session tell it to the console,
// which checks a file against it before sending - the API stays
// authoritative. It is nil when it cannot be told now: the answer is given
// without it, as an older node gives it, rather than refused.
func (o *operations) uploadLimitOf(ctx context.Context, principal iam.Principal) *int64 {
	if o.h.cfg.Objects == nil {
		return nil
	}
	limit, err := o.h.cfg.Objects.UploadLimit(ctx, principal)
	if err != nil {
		o.h.cfg.Logger.WarnContext(ctx, "the upload limit of the caller could not be read",
			slog.String("request_id", infoOf(ctx).id), slog.Any("error", err))
		return nil
	}
	return &limit
}
