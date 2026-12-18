package adminapi

import (
	"context"
	"fmt"
	"strings"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// The settings of sub-buckets (ADR-0039, PLAN AC.6): how many levels they
// may nest. Who may read or change them, and whether the deployment is at
// metadata level 12 - or 14 for no limit (ADR-0047) - is the use case's to
// decide (SubBucketSettingsService); these carry the depth between the
// contract and it.

// subBucketSettingsOf is the settings as the contract answers them: no
// limit is unlimited, with max_depth 15 - the deepest a client that does not
// know unlimited can be told (ADR-0047, open question 88).
func subBucketSettingsOf(settings bucket.SubBucketSettings) api.SubBucketSettings {
	if settings.Unlimited() {
		unlimited := true
		return api.SubBucketSettings{MaxDepth: bucket.MaxSubBucketDepth, Unlimited: &unlimited}
	}
	return api.SubBucketSettings{MaxDepth: settings.MaxDepth}
}

// subBucketSettings is the use case of the settings of sub-buckets, or the
// answer of a node that was not given it.
func (o *operations) subBucketSettings() (*app.SubBucketSettingsService, error) {
	if o.h.cfg.SubBucketSettings == nil {
		return nil, notYet("sub-bucket settings")
	}
	return o.h.cfg.SubBucketSettings, nil
}

// GetSubBucketSettings implements api.StrictServerInterface.
func (o *operations) GetSubBucketSettings(ctx context.Context, _ api.GetSubBucketSettingsRequestObject) (api.GetSubBucketSettingsResponseObject, error) {
	settings, err := o.subBucketSettings()
	if err != nil {
		return nil, err
	}
	current, err := settings.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetSubBucketSettings200JSONResponse(subBucketSettingsOf(current)), nil
}

// PutSubBucketSettings implements api.StrictServerInterface. It answers the
// settings as they are kept.
func (o *operations) PutSubBucketSettings(ctx context.Context, request api.PutSubBucketSettingsRequestObject) (api.PutSubBucketSettingsResponseObject, error) {
	settings, err := o.subBucketSettings()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	kept, err := settings.Put(ctx, who(ctx), bucket.SubBucketSettings{MaxDepth: request.Body.MaxDepth})
	if err != nil {
		return nil, err
	}
	return api.PutSubBucketSettings200JSONResponse(subBucketSettingsOf(kept)), nil
}

// lastSegment is the name of a sub-bucket whose path is path: the segment
// after its last slash, or the whole of a path of one segment (ADR-0039).
func lastSegment(path string) string {
	return path[strings.LastIndexByte(path, '/')+1:]
}

// underParent is the full path of a segment of the level under parent, as
// the port takes a continuation (ADR-0039): the segment itself at the first
// level, and "" for none.
func underParent(parent, segment string) string {
	if parent == "" || segment == "" {
		return segment
	}
	return parent + "/" + segment
}
