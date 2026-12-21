package raftmeta

import (
	"context"
	"encoding/json"
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 17 (ADR-0053): a user's own sharing limits, and the defaults
// of sharing stored once.
//
// What schema 17 changes:
//
//   - iam.user.put may carry a user whose record has max_share_bytes or
//     max_shares_per_day. A member of schema 16 would drop the fields
//     silently and its replica would part from the others, so such an
//     entry is of schema 17 (versionOf), and one that claims an older
//     schema stops the state machine (decodeEntry). A user without them is
//     written as before, at the schema it was, and encodes byte for byte as
//     before: the fields are omitted when they are 0, and iam.User.Version
//     appends nothing for them. What a user may have (iam.ValidateShareLimits)
//     is judged where the entry is applied.
//   - share.create judges the day's count of the sender by their own limit
//     (share.Settings.ForUser) when the stored user is the one the share
//     names (its CreatedAt is the share's SenderUserCreatedAt); the global
//     one otherwise. Below 17 no user has a limit, so a share is judged as
//     schema 16 judged it, on every member and on every replay.
//   - share.settings.put may say if_none: the settings are kept only while
//     none are stored, decided where the entry is applied, and its record
//     is appended only when they are kept. The share sweeper stores the
//     defaults of now so (PLAN AY.3): the state's reading of no settings,
//     share.Schema16Settings, stays frozen, for a purge is judged by it.
//
// The first entry of schema 17 a state applies marks the state as schema 17:
// the release of schema 16 refuses to open it. No record of an older schema
// holds anything 17 reads differently, so nothing is rewritten.

// stateSchema17 is the state of ADR-0053: one that may hold users with
// sharing limits of their own.
const stateSchema17 = 17

// sharingLimits is what needs level 17, in the words of a
// ports.BelowLevelError.
const sharingLimits = "users have sharing limits of their own"

// sharingDefaults is what else needs level 17, in the same words.
const sharingDefaults = "the defaults of sharing are stored"

// hasShareLimits reports whether a user record carries a sharing limit of
// its own.
func hasShareLimits(u *userRecord) bool {
	return u != nil && (u.MaxShareBytes != 0 || u.MaxSharesPerDay != 0)
}

// ofSchema17 reports whether an entry says what only schema 17 can: a user
// with sharing limits of their own, or settings of sharing kept only while
// none are stored.
func ofSchema17(e entry) bool {
	return e.IAM != nil && hasShareLimits(e.IAM.User) || e.EmailShare != nil && e.EmailShare.IfNone
}

// checkShareLimits refuses, where a user is applied, sharing limits no user
// can have (iam.ValidateShareLimits). It is part of the replicated format.
func checkShareLimits(u userRecord) error {
	return iam.ValidateShareLimits(u.MaxShareBytes, u.MaxSharesPerDay)
}

// senderSettings returns the settings of sharing as they hold for the sender
// of s: their own limits (share.Settings.ForUser) when the stored user of
// the name is the one s names - made at s.SenderUserCreatedAt - and the
// settings otherwise.
func senderSettings(tx *bbolt.Tx, settings share.Settings, s share.Share) (share.Settings, error) {
	var sender userRecord
	found, err := getJSON(tx, usersBucket(), s.SenderUser, &sender)
	if err != nil {
		return share.Settings{}, err
	}
	if !found || !sender.CreatedAt.Equal(s.SenderUserCreatedAt) {
		return settings, nil
	}
	return settings.ForUser(sender.MaxShareBytes, sender.MaxSharesPerDay), nil
}

// applySharingDefaults is share.settings.put with if_none: the settings are
// kept, and the record appended, only while none are stored; the answer
// says whether they were.
func applySharingDefaults(tx *bbolt.Tx, cmd shareCmd) (applyResult, error) {
	if err := shareBuckets(tx); err != nil {
		return applyResult{}, err
	}
	settings := cmd.Settings.toDomain()
	if err := settings.Validate(); err != nil {
		return applyResult{err: err}, nil
	}
	holder := tx.Bucket(sharingSettingsBucket())
	if holder.Get(sharingSettingsKey()) != nil {
		return applyResult{emailShare: &shareAnswer{}}, nil
	}
	data, err := json.Marshal(sharingSettingsToRecord(settings))
	if err != nil {
		return applyResult{}, err
	}
	if err := holder.Put(sharingSettingsKey(), data); err != nil {
		return applyResult{}, err
	}
	return audited(tx, cmd.Audit)(applyResult{emailShare: &shareAnswer{Kept: true}}, nil)
}

// belowLevel17 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 17; what
// needs the level is said in words.
func (s *Store) belowLevel17(what string) error {
	level, err := s.level()
	if err != nil {
		return err
	}
	if level < entrySchema17 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level17, What: what}
	}
	return nil
}

// userBelowLevel17 refuses a user with sharing limits of their own below
// level 17; a user without them is not asked about the level.
func (s *Store) userBelowLevel17(u iam.User) error {
	if u.MaxShareBytes == 0 && u.MaxSharesPerDay == 0 {
		return nil
	}
	return s.belowLevel17(sharingLimits)
}

// SharingSettingsStored implements ports.SharingSettingsStore.
func (s *Store) SharingSettingsStored(ctx context.Context) (bool, error) {
	var stored bool
	err := s.viewShares(ctx, "SharingSettingsStored", func(tx *bbolt.Tx) error {
		holder := tx.Bucket(sharingSettingsBucket())
		stored = holder != nil && holder.Get(sharingSettingsKey()) != nil
		return nil
	})
	return stored, err
}

// StoreSharingDefaults implements ports.SharingSettingsStore.
func (s *Store) StoreSharingDefaults(ctx context.Context, settings share.Settings, record audit.Record) (bool, error) {
	if err := s.belowLevel17(sharingDefaults); err != nil {
		return false, fmt.Errorf("raftmeta.StoreSharingDefaults: %w", err)
	}
	if err := settings.Validate(); err != nil {
		return false, fmt.Errorf("raftmeta.StoreSharingDefaults: %w", err)
	}
	stored := sharingSettingsToRecord(settings)
	answer, err := s.proposeShare(ctx, cmdPutSharingSettings, shareCmd{Settings: &stored, IfNone: true}, record)
	if err != nil {
		return false, fmt.Errorf("raftmeta.StoreSharingDefaults: %w", err)
	}
	return answer.Kept, nil
}
