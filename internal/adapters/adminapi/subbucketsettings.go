package adminapi

import (
	"context"
	"strings"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
)

// The settings of sub-buckets (ADR-0039, PLAN AC.2). The contract is
// written; the use case and its wiring are PLAN AC.5 and AC.6, and until
// then a node answers these 501, as for any operation it was not given.

// GetSubBucketSettings implements api.StrictServerInterface.
func (o *operations) GetSubBucketSettings(context.Context, api.GetSubBucketSettingsRequestObject) (api.GetSubBucketSettingsResponseObject, error) {
	return nil, notYet("sub-bucket settings")
}

// PutSubBucketSettings implements api.StrictServerInterface.
func (o *operations) PutSubBucketSettings(context.Context, api.PutSubBucketSettingsRequestObject) (api.PutSubBucketSettingsResponseObject, error) {
	return nil, notYet("sub-bucket settings")
}

// lastSegment is the name of a sub-bucket whose path is path: the segment
// after its last slash, or the whole of a path of one segment (ADR-0039).
func lastSegment(path string) string {
	return path[strings.LastIndexByte(path, '/')+1:]
}
