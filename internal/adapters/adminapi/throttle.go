package adminapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// Request throttling (ADR-0059). What a limit is, which apply to a request
// and whether one may wait is the domain's and the Throttler's; who may read
// or change the settings is ThrottleSettingsService's. These carry the
// document between the contract and them, and admit every request.

// Throttle admits requests by the deployment's throttling settings and
// tells how throttling stands on every node. *app.Throttler implements it.
type Throttle interface {
	// Admit lets a request with the facts it is limited by through, after
	// a wait when the settings allow one, or refuses it with a
	// *throttle.RefusedError. onWait is told how long the request is to
	// wait before it waits.
	Admit(ctx context.Context, f throttle.Facts, onWait func(wait time.Duration)) (time.Duration, error)
	// Status is how throttling stands on every node, asked by p.
	Status(ctx context.Context, p iam.Principal, top bool) (app.ThrottleStatus, error)
}

// exemptRoutes returns the routes of the served contract that are never
// throttled.
func exemptRoutes() map[string]bool {
	return exemptPatterns(contractRoutes(openapi.AdminJSON()))
}

// exemptPatterns returns the routes of the operations that are never
// throttled (throttle.ExemptOperations): the session's and the throttle's
// own, so that an administrator can always undo a bad setting. The routes
// are read from the contract: an operation is named by its operationId,
// never by what its path looks like.
func exemptPatterns(routes map[string]string) map[string]bool {
	exempt := map[string]bool{}
	for pattern, operation := range routes {
		if throttle.Exempt(throttle.APIAdmin, operation) {
			exempt[pattern] = true
		}
	}
	return exempt
}

// admit lets an authenticated request through the throttle, before its
// body is read and before an idempotency key is looked at: a refused
// request reserves nothing. A request that waits has its deadlines moved
// by its wait before it waits, so that the bounds of the listener count
// from its start (ADR-0059 items 18 and 20). It reports whether the
// request may go on; when not, it was answered.
func (h *Handler) admit(w http.ResponseWriter, r *http.Request, info *requestInfo) bool {
	if h.cfg.Throttle == nil || h.exempt[r.Pattern] {
		return true
	}
	bucketName, key, prefix := r.PathValue("bucket"), "", ""
	if bucketName != "" {
		query := r.URL.Query()
		key, prefix = query.Get("key"), query.Get("prefix")
	}
	facts := app.ThrottleRequestFacts(info.principal, info.session.SourceIP, bucketName, key, prefix)
	transfer := http.NewResponseController(w)
	onWait := func(wait time.Duration) {
		if h.cfg.IOTimeout <= 0 {
			return
		}
		until := h.cfg.Clock.Now().Add(wait + h.cfg.IOTimeout)
		_ = transfer.SetReadDeadline(until)
		_ = transfer.SetWriteDeadline(until)
	}
	if _, err := h.cfg.Throttle.Admit(r.Context(), facts, onWait); err != nil {
		h.fail(w, r, err)
		return false
	}
	return true
}

// throttleSettings is the use case of the throttling settings, or the
// answer of a node that was not given it.
func (o *operations) throttleSettings() (*app.ThrottleSettingsService, error) {
	if o.h.cfg.ThrottleSettings == nil {
		return nil, notYet("throttle settings")
	}
	return o.h.cfg.ThrottleSettings, nil
}

// GetThrottleSettings implements api.StrictServerInterface.
func (o *operations) GetThrottleSettings(ctx context.Context, _ api.GetThrottleSettingsRequestObject) (api.GetThrottleSettingsResponseObject, error) {
	settings, err := o.throttleSettings()
	if err != nil {
		return nil, err
	}
	view, err := settings.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetThrottleSettings200JSONResponse(throttleSettingsOut(view)), nil
}

// PutThrottleSettings implements api.StrictServerInterface. It answers the
// document as it is kept, at its new revision.
func (o *operations) PutThrottleSettings(ctx context.Context, request api.PutThrottleSettingsRequestObject) (api.PutThrottleSettingsResponseObject, error) {
	settings, err := o.throttleSettings()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	doc, err := throttleSettingsIn(*request.Body)
	if err != nil {
		return nil, err
	}
	view, err := settings.Put(ctx, who(ctx), doc)
	if err != nil {
		return nil, err
	}
	return api.PutThrottleSettings200JSONResponse(throttleSettingsOut(view)), nil
}

// ExplainThrottle implements api.StrictServerInterface.
func (o *operations) ExplainThrottle(ctx context.Context, request api.ExplainThrottleRequestObject) (api.ExplainThrottleResponseObject, error) {
	settings, err := o.throttleSettings()
	if err != nil {
		return nil, err
	}
	p := request.Params
	facts := throttle.Facts{User: deref(p.User), AccessKey: deref(p.AccessKey), Bucket: deref(p.Bucket), Key: deref(p.Key), ListPrefix: deref(p.Prefix)}
	if p.Address != nil && *p.Address != "" {
		addr, err := netip.ParseAddr(*p.Address)
		if err != nil {
			return nil, fmt.Errorf("%w: address: not an IP address", domain.ErrInvalidArgument)
		}
		facts.Address = addr
	}
	explained, err := settings.Explain(ctx, who(ctx), facts)
	if err != nil {
		return nil, err
	}
	out := api.ExplainThrottle200JSONResponse{
		Enabled: explained.Enabled, Mode: api.ThrottleMode(explained.Mode), Gateways: explained.Gateways,
		Revision: revisionOut(explained.Revision), Limits: make([]api.ThrottleApplied, len(explained.Limits)),
	}
	for i, l := range explained.Limits {
		applied := api.ThrottleApplied{
			Scope: api.ThrottleScope(l.Scope.String()), Key: l.Key, IntervalUs: l.Limit.Interval.Microseconds(), Burst: l.Limit.Burst,
			Queue: l.Limit.Queue, MaxWaitMs: int(app.MaxWaitOf(l.Limit)), QueueDepth: l.Limit.Depth,
		}
		if l.Entry != "" {
			entry, exists := l.Entry, l.Exists
			applied.Entry, applied.Exists = &entry, &exists
		}
		out.Limits[i] = applied
	}
	return out, nil
}

// GetThrottleStatus implements api.StrictServerInterface.
func (o *operations) GetThrottleStatus(ctx context.Context, request api.GetThrottleStatusRequestObject) (api.GetThrottleStatusResponseObject, error) {
	if o.h.cfg.Throttle == nil {
		return nil, notYet("throttle status")
	}
	status, err := o.h.cfg.Throttle.Status(ctx, who(ctx), request.Params.Top != nil && *request.Params.Top)
	if err != nil {
		return nil, err
	}
	out := api.GetThrottleStatus200JSONResponse{Nodes: make([]api.ThrottleNodeStatus, len(status.Nodes)), Unanswered: status.Unanswered}
	if out.Unanswered == nil {
		out.Unanswered = []string{}
	}
	for i, n := range status.Nodes {
		out.Nodes[i] = throttleNodeOut(n)
	}
	return out, nil
}

// throttleNodeOut is a node's status as the contract says it.
func throttleNodeOut(n throttle.NodeStatus) api.ThrottleNodeStatus {
	out := api.ThrottleNodeStatus{
		Node: n.Node, Enforcing: n.Enforcing, Enabled: n.Enabled, Revision: revisionOut(n.Revision), Gateways: n.Gateways,
		Queued: n.Queued, Capacity: n.Capacity, Limiters: n.Limiters,
		QueuedByScope: api.ThrottleScopeCounts{
			User: int64(n.QueuedByScope[throttle.ScopeUser]), AccessKey: int64(n.QueuedByScope[throttle.ScopeAccessKey]),
			Address: int64(n.QueuedByScope[throttle.ScopeAddress]), Bucket: int64(n.QueuedByScope[throttle.ScopeBucket]),
			SubBucket: int64(n.QueuedByScope[throttle.ScopeSubBucket]),
		},
		Counters: api.ThrottleCounters{
			Admitted: n.Counters.Admitted, AdmittedAfterWait: n.Counters.AdmittedAfterWait, RefusedQueueOff: n.Counters.RefusedQueueOff,
			RefusedWait: n.Counters.RefusedWait, RefusedFull: n.Counters.RefusedFull, Cancelled: n.Counters.Cancelled,
		},
	}
	overflow := n.Overflow
	out.Overflow = &overflow
	out.WaitMs.P50, out.WaitMs.P95, out.WaitMs.Max = n.WaitP50.Milliseconds(), n.WaitP95.Milliseconds(), n.WaitMax.Milliseconds()
	if n.Top != nil {
		top := make([]api.ThrottleTopKey, len(n.Top))
		for i, k := range n.Top {
			top[i] = api.ThrottleTopKey{Scope: api.ThrottleScope(k.Scope.String()), Key: k.Key, Requests: k.Requests, Queued: k.Queued}
		}
		out.Top = &top
	}
	return out
}

// revisionOut is a revision as the contract's integer holds it.
func revisionOut(rev uint64) int64 {
	if rev > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(rev)
}

// throttleSettingsOut is the document as the contract says it.
func throttleSettingsOut(view app.ThrottleSettingsView) api.ThrottleSettings {
	s := view.Settings
	out := api.ThrottleSettings{
		Revision: revisionOut(s.Revision), Enabled: s.Enabled, Mode: api.ThrottleMode(s.Mode),
		Defaults: api.ThrottleDefaults{
			User: throttleLimitOut(s.Defaults.User), AccessKey: throttleLimitOut(s.Defaults.AccessKey),
			Address: throttleLimitOut(s.Defaults.Address), Bucket: throttleLimitOut(s.Defaults.Bucket),
		},
		Queue:   api.ThrottleQueueSettings{Enabled: s.Queue.Enabled, MaxWaitMs: s.Queue.MaxWaitMS, Depth: s.Queue.Depth, NodeCapacity: s.Queue.NodeCapacity},
		Entries: make([]api.ThrottleEntry, len(s.Entries)),
	}
	for i, e := range s.Entries {
		l := throttleLimitOut(e.Limit)
		entry := api.ThrottleEntry{
			Scope: api.ThrottleScope(e.Scope.String()), Key: e.Key, RateMilli: l.RateMilli,
			Burst: l.Burst, Queue: l.Queue, MaxWaitMs: l.MaxWaitMs, QueueDepth: l.QueueDepth,
		}
		if i < len(view.Exists) {
			exists := view.Exists[i]
			entry.Exists = &exists
		}
		out.Entries[i] = entry
	}
	return out
}

// throttleLimitOut is a limit as the contract says it: what inherits is
// left out.
func throttleLimitOut(l throttle.Limit) api.ThrottleLimit {
	out := api.ThrottleLimit{RateMilli: int64(l.Rate)}
	if l.Burst != 0 {
		burst := l.Burst
		out.Burst = &burst
	}
	if l.Queue != "" {
		queue := api.ThrottleQueueMode(l.Queue)
		out.Queue = &queue
	}
	if l.MaxWaitMS != 0 {
		wait := l.MaxWaitMS
		out.MaxWaitMs = &wait
	}
	if l.QueueDepth != 0 {
		depth := l.QueueDepth
		out.QueueDepth = &depth
	}
	return out
}

// throttleLimitIn is a limit of the contract.
func throttleLimitIn(l api.ThrottleLimit) throttle.Limit {
	out := throttle.Limit{Rate: throttle.Rate(l.RateMilli), Burst: deref(l.Burst), MaxWaitMS: deref(l.MaxWaitMs), QueueDepth: deref(l.QueueDepth)}
	if l.Queue != nil {
		out.Queue = throttle.QueueMode(*l.Queue)
	}
	return out
}

// throttleSettingsIn is the document of the contract. What it holds is the
// domain's to judge (throttle.Settings.Validate); a scope that is not one
// and a revision below 0 are refused here, as no domain value holds them.
func throttleSettingsIn(in api.ThrottleSettings) (throttle.Settings, error) {
	if in.Revision < 0 {
		return throttle.Settings{}, fmt.Errorf("%w: revision: must be 0 or more", throttle.ErrInvalidSettings)
	}
	out := throttle.Settings{
		Revision: uint64(in.Revision), Enabled: in.Enabled, Mode: throttle.Mode(in.Mode),
		Defaults: throttle.Defaults{
			User: throttleLimitIn(in.Defaults.User), AccessKey: throttleLimitIn(in.Defaults.AccessKey),
			Address: throttleLimitIn(in.Defaults.Address), Bucket: throttleLimitIn(in.Defaults.Bucket),
		},
		Queue:   throttle.QueueSettings{Enabled: in.Queue.Enabled, MaxWaitMS: in.Queue.MaxWaitMs, Depth: in.Queue.Depth, NodeCapacity: in.Queue.NodeCapacity},
		Entries: make([]throttle.Entry, len(in.Entries)),
	}
	if len(in.Entries) > throttle.MaxEntries {
		return throttle.Settings{}, fmt.Errorf("%w: at most %d entries", throttle.ErrInvalidSettings, throttle.MaxEntries)
	}
	for i, e := range in.Entries {
		scope, err := throttle.ParseScope(string(e.Scope))
		if err != nil {
			return throttle.Settings{}, fmt.Errorf("entry %d: %w", i, err)
		}
		out.Entries[i] = throttle.Entry{Scope: scope, Key: e.Key, Limit: throttleLimitIn(api.ThrottleLimit{
			RateMilli: e.RateMilli, Burst: e.Burst, Queue: e.Queue, MaxWaitMs: e.MaxWaitMs, QueueDepth: e.QueueDepth,
		})}
	}
	return out, nil
}

// contractRoutes returns, for every operation of a contract, its route as
// the router matches it - "GET /api/v1/settings/throttling" - and its
// operationId. A contract that cannot be read has no routes.
func contractRoutes(spec []byte) map[string]string {
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		} `json:"paths"`
	}
	routes := map[string]string{}
	if err := json.Unmarshal(spec, &doc); err != nil {
		return routes
	}
	for path, methods := range doc.Paths {
		for method, op := range methods {
			if op.OperationID != "" {
				routes[strings.ToUpper(method)+" "+BasePath+path] = op.OperationID
			}
		}
	}
	return routes
}

// deref is the value p points at, or the zero value when p is nil.
func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
