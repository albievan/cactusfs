package raftmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
)

// The bulk deletions that survive their node (PLAN AG.11, ADR-0041, entry
// schema 10). A deletion started while every member applies schema 10 is a
// record of the state, changed by five commands, each decided here by the
// rules of the domain on the time the leader stamped: the same on every
// member.
//
//	activities    <id> -> deletionRecord (JSON)
//	activitykeys  <id> -> the keys of a delete-keys (JSON), until it ends
//
// The buckets are made by the first activity.create applied, and the state
// is marked as schema 10 by every entry of schema 10: from then on the
// release of schema 8 refuses it rather than misread it. Schema 9 is
// reserved (PLAN Goal AC, Albie 2026-12-14) and never written.

func activitiesBucket() []byte   { return []byte("activities") }
func activityKeysBucket() []byte { return []byte("activitykeys") }

// stateSchema10 is the state of ADR-0041: one that may hold activities.
const stateSchema10 = 10

// The commands of schema 10.
const (
	cmdCreateActivity   = "activity.create"
	cmdClaimActivity    = "activity.claim"
	cmdProgressActivity = "activity.progress"
	cmdCancelActivity   = "activity.cancel"
	cmdEndActivity      = "activity.end"
)

// activityCmd is the payload of every command of schema 10; each uses what
// it needs.
type activityCmd struct {
	ID string `json:"id"`
	// Record and Keys are those of a create.
	Record *deletionRecord `json:"record,omitempty"`
	Keys   []string        `json:"keys,omitempty"`
	// Node and Epoch name the holder of a claim, a progress or an end;
	// FromEpoch is the epoch a claimer saw.
	Node      string `json:"node,omitempty"`
	Epoch     uint64 `json:"epoch,omitempty"`
	FromEpoch uint64 `json:"from_epoch,omitempty"`
	// By names who asked a cancel; Final and Reason how an end ends.
	By       string          `json:"by,omitempty"`
	Final    string          `json:"final,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	Progress *progressRecord `json:"progress,omitempty"`
}

// deletionRecord is a stored deletion, as it is stored. V is its format.
type deletionRecord struct {
	V           int             `json:"v"`
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	Bucket      string          `json:"bucket"`
	Prefix      string          `json:"prefix,omitempty"`
	User        string          `json:"user,omitempty"`
	UserCreated time.Time       `json:"user_created,omitzero"`
	AccessKeyID string          `json:"access_key_id,omitempty"`
	Via         string          `json:"via"`
	State       string          `json:"state"`
	Created     time.Time       `json:"created"`
	Started     time.Time       `json:"started,omitzero"`
	Ended       time.Time       `json:"ended,omitzero"`
	Total       int64           `json:"total"`
	Listed      int64           `json:"listed"`
	Deleted     int64           `json:"deleted"`
	Failed      int64           `json:"failed"`
	Skipped     int64           `json:"skipped"`
	Refusals    []refusalRecord `json:"refusals,omitempty"`
	StopReason  string          `json:"stop_reason,omitempty"`
	CancelledBy string          `json:"cancelled_by,omitempty"`
	Owner       string          `json:"owner"`
	Epoch       uint64          `json:"epoch"`
	LeaseUntil  time.Time       `json:"lease_until"`
	CursorNext  int             `json:"cursor_next,omitempty"`
	CursorAfter string          `json:"cursor_after,omitempty"`
	Cancel      bool            `json:"cancel,omitempty"`
	KeyBytes    int             `json:"key_bytes,omitempty"`
	SourceIP    string          `json:"source_ip,omitempty"`
	Secure      bool            `json:"secure,omitempty"`
}

type refusalRecord struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// progressRecord is the progress of a checkpoint or an end.
type progressRecord struct {
	CursorNext  int             `json:"cursor_next,omitempty"`
	CursorAfter string          `json:"cursor_after,omitempty"`
	Listed      int64           `json:"listed"`
	Deleted     int64           `json:"deleted"`
	Failed      int64           `json:"failed"`
	Total       int64           `json:"total"`
	Refusals    []refusalRecord `json:"refusals,omitempty"`
}

// deletionRecordVersion is the format of deletionRecord.
const deletionRecordVersion = 1

func refusalsToRecord(in []activity.Refusal) []refusalRecord {
	out := make([]refusalRecord, 0, len(in))
	for _, r := range in {
		out = append(out, refusalRecord{Reason: r.Reason, Count: r.Count})
	}
	return out
}

func refusalsFromRecord(in []refusalRecord) []activity.Refusal {
	out := make([]activity.Refusal, 0, len(in))
	for _, r := range in {
		out = append(out, activity.Refusal{Reason: r.Reason, Count: r.Count})
	}
	return out
}

func deletionToRecord(r activity.Record) *deletionRecord {
	return &deletionRecord{
		V: deletionRecordVersion, ID: r.ID, Kind: string(r.Kind), Bucket: r.Bucket, Prefix: r.Prefix,
		User: r.Initiator.User, UserCreated: r.Initiator.UserCreatedAt.UTC(), AccessKeyID: r.Initiator.AccessKeyID, Via: string(r.Initiator.Via),
		State: string(r.State), Created: r.CreatedAt.UTC(), Started: r.StartedAt.UTC(), Ended: r.EndedAt.UTC(),
		Total: r.Total, Listed: r.Listed, Deleted: r.Deleted, Failed: r.Failed, Skipped: r.Skipped, Refusals: refusalsToRecord(r.Refusals),
		StopReason: r.StopReason, CancelledBy: r.CancelledBy, Owner: r.Owner, Epoch: r.Epoch, LeaseUntil: r.LeaseUntil.UTC(),
		CursorNext: r.Cursor.Next, CursorAfter: r.Cursor.After, Cancel: r.CancelRequested, KeyBytes: r.KeyBytes,
		SourceIP: r.Conditions.SourceIP, Secure: r.Conditions.SecureTransport,
	}
}

// decodeDeletion reads a stored record; one of a newer format than this
// binary knows is refused, never misread.
func decodeDeletion(raw []byte) (activity.Record, error) {
	var r deletionRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		return activity.Record{}, fmt.Errorf("activity record: %w", err)
	}
	if r.V > deletionRecordVersion {
		return activity.Record{}, fmt.Errorf("%w: activity record format %d", domain.ErrUnsupportedFormat, r.V)
	}
	return r.toDomain(), nil
}

func (r deletionRecord) toDomain() activity.Record {
	return activity.Record{
		Activity: activity.Activity{
			ID: r.ID, Kind: activity.Kind(r.Kind), Bucket: r.Bucket, Prefix: r.Prefix,
			Initiator: activity.Initiator{User: r.User, UserCreatedAt: r.UserCreated, AccessKeyID: r.AccessKeyID, Via: activity.Via(r.Via)},
			State:     activity.State(r.State), CreatedAt: r.Created, StartedAt: r.Started, EndedAt: r.Ended,
			Total: r.Total, Listed: r.Listed, Deleted: r.Deleted, Failed: r.Failed, Skipped: r.Skipped,
			Refusals: refusalsFromRecord(r.Refusals), StopReason: r.StopReason, CancelledBy: r.CancelledBy, BytesTotal: -1,
		},
		Owner: r.Owner, Epoch: r.Epoch, LeaseUntil: r.LeaseUntil,
		Cursor:          activity.Cursor{Next: r.CursorNext, After: r.CursorAfter},
		CancelRequested: r.Cancel, KeyBytes: r.KeyBytes,
		Conditions: activity.Conditions{SourceIP: r.SourceIP, SecureTransport: r.Secure},
	}
}

func progressToRecord(p activity.Progress) *progressRecord {
	return &progressRecord{
		CursorNext: p.Cursor.Next, CursorAfter: p.Cursor.After, Listed: p.Listed, Deleted: p.Deleted, Failed: p.Failed,
		Total: p.Total, Refusals: refusalsToRecord(p.Refusals),
	}
}

func (p *progressRecord) toDomain() activity.Progress {
	if p == nil {
		return activity.Progress{Total: -1}
	}
	return activity.Progress{
		Cursor: activity.Cursor{Next: p.CursorNext, After: p.CursorAfter}, Listed: p.Listed, Deleted: p.Deleted, Failed: p.Failed,
		Total: p.Total, Refusals: refusalsFromRecord(p.Refusals),
	}
}

// activityRuleError turns a refusal of the domain's rules into the error the
// port documents.
func activityRuleError(err error) error {
	switch {
	case errors.Is(err, activity.ErrNotOwner), errors.Is(err, activity.ErrEnded):
		return fmt.Errorf("%w: %w", domain.ErrConflict, err)
	case errors.Is(err, activity.ErrTooMany):
		return fmt.Errorf("%w: %w", domain.ErrTooManyRequests, err)
	case errors.Is(err, activity.ErrInvalid), errors.Is(err, activity.ErrIllegalTransition):
		return fmt.Errorf("%w: %w", domain.ErrInvalidArgument, err)
	}
	return err
}

// storedActivities reads every record of the state.
func storedActivities(tx *bbolt.Tx) ([]activity.Record, error) {
	b := tx.Bucket(activitiesBucket())
	if b == nil {
		return nil, nil
	}
	var out []activity.Record
	err := b.ForEach(func(_, v []byte) error {
		r, err := decodeDeletion(v)
		if err != nil {
			return err
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// putActivity stores a record, and forgets the keys of one that has ended.
func putActivity(tx *bbolt.Tx, r activity.Record) error {
	b, err := tx.CreateBucketIfNotExists(activitiesBucket())
	if err != nil {
		return err
	}
	data, err := json.Marshal(deletionToRecord(r))
	if err != nil {
		return err
	}
	if err := b.Put([]byte(r.ID), data); err != nil {
		return err
	}
	if r.State.Final() {
		if keys := tx.Bucket(activityKeysBucket()); keys != nil {
			return keys.Delete([]byte(r.ID))
		}
	}
	return nil
}

// pruneActivities forgets what the rules say to, at the time of the entry.
func pruneActivities(tx *bbolt.Tx, at time.Time) error {
	stored, err := storedActivities(tx)
	if err != nil {
		return err
	}
	b := tx.Bucket(activitiesBucket())
	keys := tx.Bucket(activityKeysBucket())
	for _, id := range activity.Prune(stored, at) {
		if err := b.Delete([]byte(id)); err != nil {
			return err
		}
		if keys != nil {
			if err := keys.Delete([]byte(id)); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyActivity applies a command of schema 10. A refusal of the rules is an
// answer, and changes nothing.
func applyActivity(tx *bbolt.Tx, e entry, now applied) (applyResult, error) {
	cmd := *e.Activity
	if now.at.IsZero() {
		return applyResult{err: fmt.Errorf("%w: an entry of activities carries the leader's time", domain.ErrInvalidArgument)}, nil
	}
	refused := func(err error) (applyResult, error) { return applyResult{err: activityRuleError(err)}, nil }
	var next activity.Record
	switch e.Type {
	case cmdCreateActivity:
		if cmd.Record == nil {
			return refused(activity.ErrInvalid)
		}
		stored, err := storedActivities(tx)
		if err != nil {
			return applyResult{}, err
		}
		r := cmd.Record.toDomain()
		if len(cmd.Keys) > activity.MaxKeysPerRequest {
			return refused(activity.ErrInvalid)
		}
		// What the keys weigh is the state's to count, not the proposer's
		// to say.
		r.KeyBytes = 0
		for _, k := range cmd.Keys {
			r.KeyBytes += len(k)
		}
		if next, err = activity.Create(stored, r, now.at); err != nil {
			return refused(err)
		}
		if len(cmd.Keys) > 0 {
			keys, err := tx.CreateBucketIfNotExists(activityKeysBucket())
			if err != nil {
				return applyResult{}, err
			}
			data, err := json.Marshal(cmd.Keys)
			if err != nil {
				return applyResult{}, err
			}
			if err := keys.Put([]byte(next.ID), data); err != nil {
				return applyResult{}, err
			}
		}
	default:
		b := tx.Bucket(activitiesBucket())
		var raw []byte
		if b != nil {
			raw = b.Get([]byte(cmd.ID))
		}
		if raw == nil {
			return applyResult{err: fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)}, nil
		}
		r, err := decodeDeletion(raw)
		if err != nil {
			return applyResult{}, err
		}
		switch e.Type {
		case cmdClaimActivity:
			next, err = activity.Claim(r, cmd.Node, cmd.FromEpoch, now.at)
		case cmdProgressActivity:
			next, err = activity.Checkpoint(r, cmd.Node, cmd.Epoch, cmd.Progress.toDomain(), now.at)
		case cmdCancelActivity:
			next = activity.RequestCancel(r, cmd.By, now.at)
		case cmdEndActivity:
			next, err = activity.End(r, cmd.Node, cmd.Epoch, activity.State(cmd.Final), cmd.Reason, cmd.Progress.toDomain(), now.at)
		}
		if err != nil {
			return refused(err)
		}
	}
	// What a command leaves keeps to the bounds of a record, whatever its
	// proposer sent.
	if err := next.Validate(); err != nil {
		return refused(err)
	}
	if err := putActivity(tx, next); err != nil {
		return applyResult{}, err
	}
	if e.Type == cmdCreateActivity || next.State.Final() {
		if err := pruneActivities(tx, now.at); err != nil {
			return applyResult{}, err
		}
	}
	data, err := json.Marshal(deletionToRecord(next))
	if err != nil {
		return applyResult{}, err
	}
	return applyResult{activity: data}, nil
}

// proposeActivity proposes a command of schema 10 and returns the record it
// left.
func (s *Store) proposeActivity(ctx context.Context, kind string, cmd activityCmd) (activity.Record, error) {
	result, err := s.propose(ctx, entry{Type: kind, Activity: &cmd})
	if err != nil {
		return activity.Record{}, err
	}
	var r deletionRecord
	if err := json.Unmarshal(result.activity, &r); err != nil {
		return activity.Record{}, fmt.Errorf("%w: the record of the activity: %w", domain.ErrOutcomeUnknown, err)
	}
	return r.toDomain(), nil
}

// ActivitiesStored implements ports.ActivityStore: deletions are stored once
// every member applies schema 10.
func (s *Store) ActivitiesStored(context.Context) (bool, error) {
	level, err := s.MetadataLevel()
	if err != nil {
		return false, err
	}
	return level >= entrySchema10, nil
}

// CreateActivity implements ports.ActivityStore.
func (s *Store) CreateActivity(ctx context.Context, r activity.Record, keys []string) (activity.Record, error) {
	if err := r.Validate(); err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.CreateActivity: %w", activityRuleError(err))
	}
	created, err := s.proposeActivity(ctx, cmdCreateActivity, activityCmd{ID: r.ID, Record: deletionToRecord(r), Keys: keys})
	if err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.CreateActivity: %w", err)
	}
	return created, nil
}

// ClaimActivity implements ports.ActivityStore.
func (s *Store) ClaimActivity(ctx context.Context, id, node string, fromEpoch uint64) (activity.Record, error) {
	r, err := s.proposeActivity(ctx, cmdClaimActivity, activityCmd{ID: id, Node: node, FromEpoch: fromEpoch})
	if err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.ClaimActivity: %w", err)
	}
	return r, nil
}

// CheckpointActivity implements ports.ActivityStore.
func (s *Store) CheckpointActivity(ctx context.Context, id, node string, epoch uint64, p activity.Progress) (activity.Record, error) {
	r, err := s.proposeActivity(ctx, cmdProgressActivity, activityCmd{ID: id, Node: node, Epoch: epoch, Progress: progressToRecord(p)})
	if err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.CheckpointActivity: %w", err)
	}
	return r, nil
}

// CancelActivity implements ports.ActivityStore.
func (s *Store) CancelActivity(ctx context.Context, id, by string) (activity.Record, error) {
	r, err := s.proposeActivity(ctx, cmdCancelActivity, activityCmd{ID: id, By: by})
	if err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.CancelActivity: %w", err)
	}
	return r, nil
}

// EndActivity implements ports.ActivityStore.
func (s *Store) EndActivity(
	ctx context.Context, id, node string, epoch uint64, final activity.State, reason string, p activity.Progress,
) (activity.Record, error) {
	r, err := s.proposeActivity(ctx, cmdEndActivity, activityCmd{
		ID: id, Node: node, Epoch: epoch, Final: string(final), Reason: reason, Progress: progressToRecord(p),
	})
	if err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.EndActivity: %w", err)
	}
	return r, nil
}

// GetActivity implements ports.ActivityStore.
func (s *Store) GetActivity(ctx context.Context, id string) (activity.Record, error) {
	var out activity.Record
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		b := tx.Bucket(activitiesBucket())
		var raw []byte
		if b != nil {
			raw = b.Get([]byte(id))
		}
		if raw == nil {
			return fmt.Errorf("%w: no such activity", domain.ErrEntityNotFound)
		}
		r, err := decodeDeletion(raw)
		out = r
		return err
	})
	if err != nil {
		return activity.Record{}, fmt.Errorf("raftmeta.GetActivity: %w", err)
	}
	return out, nil
}

// ListActivities implements ports.ActivityStore.
func (s *Store) ListActivities(ctx context.Context) ([]activity.Record, error) {
	var out []activity.Record
	err := s.view(ctx, func(tx *bbolt.Tx) (err error) {
		out, err = storedActivities(tx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.ListActivities: %w", err)
	}
	slices.SortFunc(out, func(x, y activity.Record) int { return x.CreatedAt.Compare(y.CreatedAt) })
	return out, nil
}

// ActivityKeys implements ports.ActivityStore.
func (s *Store) ActivityKeys(ctx context.Context, id string) ([]string, error) {
	var keys []string
	err := s.view(ctx, func(tx *bbolt.Tx) error {
		b := tx.Bucket(activityKeysBucket())
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return nil
		}
		return json.Unmarshal(raw, &keys)
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.ActivityKeys: %w", err)
	}
	return keys, nil
}
