package delivery

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// The actions of the audit trail that tell of notifications (ADR-0057).
const (
	// ActionNotificationDelivered is a notification a target took.
	ActionNotificationDelivered = "notification:Delivered"
	// ActionNotificationRefused is a notification a target refused for
	// itself (a class that Passes): it is passed and not sent again.
	ActionNotificationRefused = "notification:Refused"
	// ActionNotificationFailed is the start of a run of failures to deliver
	// to a target.
	ActionNotificationFailed = "notification:Failed"
	// ActionNotificationStalled is a target that has failed for long
	// enough to hold its notifications back.
	ActionNotificationStalled = "notification:Stalled"
)

// The modes of the auditing of notifications (CACTUSFS_NOTIFICATION_AUDIT),
// as a report carries them so that every member applies it alike.
const (
	// ReportEach records every notification reported.
	ReportEach = "each"
	// ReportFailures records only those that were not delivered.
	ReportFailures = "failures"
)

// AckReport is what the node that leads reports of the rows of one target it
// acknowledges (ADR-0057): who delivered them, in which mode of auditing, and
// what became of each. The state machine makes one audit record of each item
// (NotificationRecord), in the transaction that moves the target's cursor.
//
// It never holds an endpoint, a path, a subject, a credential or the words of
// an error: of an item it tells the class and the class of the status.
type AckReport struct {
	// Node is the ID of the node that delivered.
	Node string
	// Mode is ReportEach or ReportFailures.
	Mode string
	// Items are what became of each row reported, in the order of their
	// places.
	Items []ReportItem
}

// ReportItem is what became of one row of the outbox.
type ReportItem struct {
	// Seq is the place of the row.
	Seq Seq
	// Attempts is how many times it was sent; 0 for one passed unsent
	// (ClassSSEC).
	Attempts int
	// Class is the class of the last failure, ClassNone when it was taken.
	Class Class
	// Status is what the target answered: StatusAck, Status2xx, Status4xx,
	// Status5xx, or "" for no answer that can be told.
	Status string
}

// Validate reports whether the report can be applied: the ID of a node, a
// mode there is, at most MaxAckResults items whose places increase strictly,
// and of each a number of attempts that is not below none, a class that can
// be shown (ShownClass) and a status there is. The error wraps
// domain.ErrInvalidArgument.
//
// It will be part of the replicated format from entry schema 18 (PLAN BO.3).
// A class is judged by its shape and not against the classes this release
// knows, so that a member of an older release applies the report of a newer
// leader alike.
func (r AckReport) Validate() error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: delivery report: %s", domain.ErrInvalidArgument, fmt.Sprintf(format, args...))
	}
	if cluster.ValidateNodeID(r.Node) != nil {
		return invalid("the ID of the node that delivered is 1 to 63 lower-case letters, digits and inner hyphens")
	}
	if r.Mode != ReportEach && r.Mode != ReportFailures {
		return invalid("the mode is %s or %s", ReportEach, ReportFailures)
	}
	if len(r.Items) > MaxAckResults {
		return invalid("more than %d items", MaxAckResults)
	}
	for i, item := range r.Items {
		switch {
		case item.Seq.IsZero():
			return invalid("item %d names no row", i)
		case i > 0 && !item.Seq.After(r.Items[i-1].Seq):
			return invalid("item %d is not after the one before it", i)
		case item.Attempts < 0:
			return invalid("item %d has a number of attempts below none", i)
		case ShownClass(string(item.Class)) != item.Class:
			return invalid("item %d has no class that can be shown", i)
		case !validStatus(item.Status):
			return invalid("item %d has a status that is none of %s, %s, %s, %s and nothing", i, StatusAck, Status2xx, Status4xx, Status5xx)
		}
	}
	return nil
}

// validStatus reports whether s is a word a report gives for an answer.
func validStatus(s string) bool {
	switch s {
	case "", StatusAck, Status2xx, Status4xx, Status5xx:
		return true
	}
	return false
}

// EndpointDetails returns what an audit record says of where a target is:
// its kind, the origin of its endpoint (Target.Origin) and whether the
// endpoint has a path. Never the path, which may be a credential, the subject
// of a NATS server, or anything of a secret.
func EndpointDetails(t Target) map[string]string {
	return map[string]string{
		"kind":              boundDetail(string(t.Kind)),
		"endpoint":          boundDetail(t.Origin()),
		"endpoint_path_set": strconv.FormatBool(t.PathSet()),
	}
}

// NotificationRecord returns the audit record of one notification a report
// tells of (ADR-0057): notification:Delivered for one the target took,
// notification:Refused for one it refused for itself, notification:Failed
// for any other class. row is the row of the outbox the item names, or nil
// when it is no longer there: the record then says so ("row": "dropped") and
// names neither bucket nor key. at is the time of the entry that applies
// the report, the leader's, so that every member makes the same record.
//
// Every value is bounded to what audit.Record.Validate takes, and the record
// holds nothing of the target but its name and EndpointDetails.
func NotificationRecord(target Target, row *Item, item ReportItem, node string, at time.Time) audit.Record {
	action, outcome := ActionNotificationFailed, audit.Failed
	switch {
	case item.Class == ClassNone:
		action, outcome = ActionNotificationDelivered, audit.Succeeded
	case item.Class.Passes():
		action = ActionNotificationRefused
	}
	details := EndpointDetails(target)
	set := func(key, value string) {
		if value != "" {
			details[key] = boundDetail(value)
		}
	}
	set("event_id", item.Seq.String())
	if row != nil {
		set("event", string(row.Event))
		set("bucket", row.Bucket)
		set("key", row.Key)
		if row.Version.Null || !row.Version.ID.IsZero() {
			set("version", row.Version.String())
		}
	} else {
		set("row", "dropped")
	}
	set("target", target.Name)
	set("attempts", strconv.Itoa(item.Attempts))
	set("class", string(item.Class))
	set("status", item.Status)
	set("node", node)
	return audit.Record{
		Time: at.UTC(), Actor: "system", Action: action,
		Resource: boundDetail(iam.Resource{Admin: "target/" + target.Name}.String()),
		Outcome:  outcome, Details: details,
	}
}

// boundDetail returns s as a value of an audit record can hold it: valid
// UTF-8, and at most audit.MaxFieldLength bytes - a longer one is cut at a
// character and ends with "...sha256:" and the hash of all of it, so that two
// that differ past the cut stay apart. It decides by bytes, so that every
// member bounds alike.
func boundDetail(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= audit.MaxFieldLength {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	suffix := "...sha256:" + hex.EncodeToString(sum[:])
	cut := audit.MaxFieldLength - len(suffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}
