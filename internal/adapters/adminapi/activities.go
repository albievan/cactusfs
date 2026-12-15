package adminapi

import (
	"context"
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
)

// StartDeletion implements api.StrictServerInterface.
func (o *operations) StartDeletion(ctx context.Context, request api.StartDeletionRequestObject) (api.StartDeletionResponseObject, error) {
	if o.h.cfg.Activities == nil {
		return nil, notYet("activities")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: the request has no body", domain.ErrInvalidArgument)
	}
	in := app.DeletionInput{Bucket: request.Bucket, All: optional(request.Body.All), Prefix: optional(request.Body.Prefix)}
	if request.Body.Keys != nil {
		in.Keys = *request.Body.Keys
	}
	a, err := o.h.cfg.Activities.StartDeletion(ctx, who(ctx), in)
	if err != nil {
		return nil, err
	}
	location := "/api/v1/activities/" + a.ID
	return api.StartDeletion202JSONResponse{
		Body:    activityOf(a),
		Headers: api.StartDeletion202ResponseHeaders{Location: &location},
	}, nil
}

// ListActivities implements api.StrictServerInterface.
func (o *operations) ListActivities(ctx context.Context, request api.ListActivitiesRequestObject) (api.ListActivitiesResponseObject, error) {
	if o.h.cfg.Activities == nil {
		return nil, notYet("activities")
	}
	filter := app.ActivitiesAll
	if request.Params.State != nil {
		filter = app.ActivityFilter(*request.Params.State)
	}
	list, err := o.h.cfg.Activities.List(ctx, who(ctx), filter)
	if err != nil {
		return nil, err
	}
	out := api.ListActivities200JSONResponse{
		Nodes: make([]api.NodeLoad, 0, len(list.Nodes)), Activities: make([]api.Activity, 0, len(list.Activities)),
		Unreachable: append([]string{}, list.Unreachable...),
	}
	for _, load := range list.Nodes {
		out.Nodes = append(out.Nodes, api.NodeLoad{
			Node: load.Node, Uploads: load.Uploads, Downloads: load.Downloads, Budget: load.Budget, Max: load.Max,
			Threads: load.Threads, Connections: load.Connections,
		})
	}
	for _, a := range list.Activities {
		out.Activities = append(out.Activities, activityOf(a))
	}
	return out, nil
}

// GetActivity implements api.StrictServerInterface.
func (o *operations) GetActivity(ctx context.Context, request api.GetActivityRequestObject) (api.GetActivityResponseObject, error) {
	if o.h.cfg.Activities == nil {
		return nil, notYet("activities")
	}
	a, err := o.h.cfg.Activities.Get(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.GetActivity200JSONResponse(activityOf(a)), nil
}

// CancelActivity implements api.StrictServerInterface.
func (o *operations) CancelActivity(ctx context.Context, request api.CancelActivityRequestObject) (api.CancelActivityResponseObject, error) {
	if o.h.cfg.Activities == nil {
		return nil, notYet("activities")
	}
	a, err := o.h.cfg.Activities.Cancel(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.CancelActivity202JSONResponse(activityOf(a)), nil
}

// activityOf is an activity as the API shows it.
func activityOf(v app.ActivityView) api.Activity {
	a := v.Activity
	out := api.Activity{
		Id: a.ID, Node: a.Node, Kind: string(a.Kind), Bucket: a.Bucket, State: api.ActivityState(a.State),
		Initiator: api.ActivityInitiator{Via: string(a.Initiator.Via)},
		CreatedAt: a.CreatedAt, Total: a.Total, Listed: a.Listed, Deleted: a.Deleted, Failed: a.Failed, Skipped: a.Skipped,
		Refusals: make([]api.ActivityRefusal, 0, len(a.Refusals)), Threads: a.Threads, Connections: a.Connections,
		MayCancel: v.MayCancel && !a.State.Final(), Bytes: a.Bytes, BytesTotal: a.BytesTotal,
	}
	if a.Durable {
		durable := true
		out.Durable = &durable
	}
	if a.Kind == activity.KindTransformRun || a.Copied != 0 || a.Already != 0 {
		// What a run of name transformations copied, and found copied
		// (ADR-0044); other kinds copy nothing.
		copied, already := max(a.Copied, 0), max(a.Already, 0)
		out.Copied, out.Already = &copied, &already
	}
	for _, r := range a.Refusals {
		out.Refusals = append(out.Refusals, api.ActivityRefusal{Reason: r.Reason, Count: r.Count})
	}
	text := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	out.Prefix, out.StopReason, out.CancelledBy = text(a.Prefix), text(a.StopReason), text(a.CancelledBy)
	out.Initiator.User, out.Initiator.AccessKeyId = text(a.Initiator.User), text(a.Initiator.AccessKeyID)
	out.Initiator.Service = text(a.Initiator.Service)
	out.StartedAt, out.EndedAt = at(a.StartedAt), at(a.EndedAt)
	return out
}
