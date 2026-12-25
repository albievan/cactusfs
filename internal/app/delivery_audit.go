package app

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// How often a target's failures are recorded in the audit trail (ADR-0057
// item 3 and item 5).
const (
	// FailureAuditEvery is the least time between two records of
	// notification:Failed or notification:Stalled of one target.
	FailureAuditEvery = time.Minute
	// AuditTargetFailureAuditEvery is that time for a target that is sent
	// the audit trail: each record is sent to it, so a failing target
	// writes at most six an hour, however often it fails.
	AuditTargetFailureAuditEvery = 10 * time.Minute
)

// failureAudit writes, through the Auditor, the records of a target whose
// delivery fails (ADR-0057 item 3): notification:Failed when a run of
// failures begins, notification:Stalled when the target is shown stalled -
// each at most once every FailureAuditEvery a target, once every
// AuditTargetFailureAuditEvery for a target that is sent the audit trail or
// for the export of the trail itself; what that holds back is counted, and
// the next record says how many ("suppressed"). A target that recovers
// writes nothing: its next notification:Delivered has attempts above one.
//
// It is kept in memory by the node that leads; a new leader begins again.
// A nil failureAudit, or one without an Auditor, writes nothing.
type failureAudit struct {
	auditor *Auditor
	clock   ports.Clock
	node    string

	mu   sync.Mutex
	runs map[string]*failureRun
}

// failureRun is what is known of one target's failures: whether a run of
// them is going on and was said stalled, when its last record was written,
// and how many records were held back since.
type failureRun struct {
	failing, stalled bool
	writtenAt        time.Time
	suppressed       int
}

func newFailureAudit(auditor *Auditor, clock ports.Clock, node string) *failureAudit {
	return &failureAudit{auditor: auditor, clock: clock, node: node, runs: map[string]*failureRun{}}
}

// exportKey is the key of the export of the audit trail to the target named,
// beside the key of its notifications, which is its name.
func exportKey(name string) string { return "audit\x00" + name }

// failed is told of a notification to target that failed and is tried
// again; stalled says that the target is now shown stalled.
func (f *failureAudit) failed(ctx context.Context, target delivery.Target, class delivery.Class, stalled bool) {
	every := FailureAuditEvery
	if target.Audit {
		every = AuditTargetFailureAuditEvery
	}
	f.note(ctx, target.Name, target, class, stalled, every, "")
}

// exportFailed is told of a record of the audit trail that target did not
// take; its records are bounded by AuditTargetFailureAuditEvery.
func (f *failureAudit) exportFailed(ctx context.Context, target delivery.Target, class delivery.Class, stalled bool) {
	f.note(ctx, exportKey(target.Name), target, class, stalled, AuditTargetFailureAuditEvery, "audit")
}

// recovered says that the run of failures of key ended.
func (f *failureAudit) recovered(key string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if run := f.runs[key]; run != nil {
		run.failing, run.stalled = false, false
	}
}

// note decides whether a record is due, and writes it.
func (f *failureAudit) note(ctx context.Context, key string, target delivery.Target, class delivery.Class, stalled bool, every time.Duration, stream string) {
	if f == nil || f.auditor == nil {
		return
	}
	now := f.clock.Now()
	f.mu.Lock()
	run := f.runs[key]
	if run == nil {
		run = &failureRun{}
		f.runs[key] = run
	}
	// What is due is said once it is written: one held back is due again
	// at the next failure, with the count of those held back.
	var action string
	switch {
	case !run.failing:
		action = delivery.ActionNotificationFailed
	case stalled && !run.stalled:
		action = delivery.ActionNotificationStalled
	default:
		f.mu.Unlock()
		return
	}
	if !run.writtenAt.IsZero() && now.Sub(run.writtenAt) < every {
		run.suppressed++
		f.mu.Unlock()
		return
	}
	if action == delivery.ActionNotificationFailed {
		run.failing = true
	} else {
		run.stalled = true
	}
	suppressed := run.suppressed
	run.writtenAt, run.suppressed = now, 0
	f.mu.Unlock()

	details := delivery.EndpointDetails(target)
	details["target"] = target.Name
	details["class"] = string(class)
	if f.node != "" {
		details["node"] = f.node
	}
	if suppressed > 0 {
		details["suppressed"] = strconv.Itoa(suppressed)
	}
	if stream != "" {
		details["stream"] = stream
	}
	record := f.auditor.System(action, iam.Resource{Admin: "target/" + target.Name}.String(), details)
	record.Outcome = audit.Failed
	f.auditor.Succeeded(ctx, record)
}
